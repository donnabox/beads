package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/bdpmd"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/issueops"
)

// Core show reads the target, not a Call of the discovered operation.
// System resources have the same projection and validator semantics as issues.
func (s *Server) bdpCoreShow(w http.ResponseWriter, r *http.Request, intrinsic any) {
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		s.failBDP(w, r, "invalid-parameter", "invalid show query encoding")
		return
	}
	q, err := bdpQuery(r, "show", "revision", "select")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if _, ok := q["revision"]; ok {
		s.failBDP(w, r, "invalid-parameter", "revision: this scope is unversioned")
		return
	}
	var sel bdpCoreSelector
	if raw, ok := q["select"]; ok {
		if err := sel.parse(json.RawMessage(raw)); err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
	}
	var genericType bdpbead.TypeRef
	var rep map[string]any
	if intrinsic != nil {
		rep, err = bdpGeneric(intrinsic)
	} else if ws := s.cfg.GenericReads; ws != nil {
		id := strings.TrimPrefix(r.URL.Path, BDPMountPath+"/")
		// Scan public IDs, then hydrate only the matching row. In particular,
		// never hand the supplied path to the native issue-key resolver.
		var bead bdpbead.Bead
		var readErr error
		if len(s.cfg.domainOps) > 0 {
			bead, readErr = ws.ReadCurrent(r.Context(), s.cfg.domainOps[0].base, id, 256)
		} else {
			bead, readErr = ws.Read(r.Context(), id, "")
		}
		if errors.Is(readErr, bdpbead.ErrMissing) || errors.Is(readErr, bdpbead.ErrInvalidValue) {
			s.failBDP(w, r, "resource-not-found", "GET /"+id)
			return
		}
		if readErr != nil {
			s.bdpWriteProblem(w, r, errors.New("generic resource unavailable"))
			return
		}
		genericType = bead.TypeRef
		rep, err = bdpGenericResource(bead)
	} else {
		id, ok := bdpResourceID(r)
		if !ok {
			s.bdpUnrouted(w, r)
			return
		}
		issue, readErr := s.bdpReadIssue(r, id)
		if readErr != nil {
			s.bdpWriteProblem(w, r, readErr)
			return
		}
		if issue == nil {
			s.failBDP(w, r, "resource-not-found", "GET /"+id)
			return
		}
		rep, err = bdpRepValue(issue)
	}
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	selected := sel.project(rep)

	w.Header().Add("Vary", "Accept")
	format := bdpCollectionFormat(r.Header.Values("Accept"), "application/json", "text/markdown")
	if format == "" {
		s.failBDP(w, r, "not-acceptable", "expected JSON or Markdown")
		return
	}
	var raw []byte
	if format == "text/markdown" && genericType.Type != "" {
		var visible bdpbead.Object
		body, err := json.Marshal(selected["body"])
		if err != nil || json.Unmarshal(body, &visible) != nil {
			s.bdpWriteProblem(w, r, fmt.Errorf("invalid projected body"))
			return
		}
		text, err := s.cfg.GenericReads.Markdown(genericType, visible)
		if err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
		raw = []byte(text)
	} else {
		raw, err = json.Marshal(selected)
		if err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
		if format == "text/markdown" {
			raw, err = bdpmd.Render(raw, bdpmd.Options{})
			if err != nil {
				s.bdpWriteProblem(w, r, err)
				return
			}
		} else {
			raw = append(raw, '\n')
		}
	}
	// The validator covers only the selected bytes. It does not confer a
	// resource revision or allow pinning an unversioned issue.
	tag := fmt.Sprintf(`"%x"`, sha256.Sum256(raw))
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "private, no-cache")
	for _, line := range r.Header.Values("If-None-Match") {
		for _, part := range strings.Split(line, ",") {
			token := strings.TrimSpace(part)
			if token == "*" || strings.TrimPrefix(token, "W/") == tag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	if format == "text/markdown" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Disposition", "attachment; filename=bead.md")
		//nolint:gosec // G705: negotiated Markdown attachment, nosniff, never rendered as HTML.
		_, _ = w.Write(raw)
		return
	}
	writeJSON(w, selected)
}

// Compile the two pointer sets into tries. Each selection walks the
// original array indices once and compacts only after choosing the entries.
type bdpCorePointers struct {
	whole    bool
	children map[string]*bdpCorePointers
}

func (p *bdpCorePointers) add(pointer string) error {
	for i := 0; i < len(pointer); i++ {
		if pointer[i] == '~' && (i+1 == len(pointer) || (pointer[i+1] != '0' && pointer[i+1] != '1')) {
			return bdpInvalid("select", "invalid pointer escape in %q", pointer)
		}
	}
	parts, err := bdpPointer(pointer)
	if err != nil {
		return bdpInvalid("select", "%v", err)
	}
	for _, key := range parts {
		if p.children == nil {
			p.children = make(map[string]*bdpCorePointers)
		}
		if p.children[key] == nil {
			p.children[key] = new(bdpCorePointers)
		}
		p = p.children[key]
	}
	p.whole = true
	return nil
}

type bdpCoreSelector struct {
	include, omit bdpCorePointers
}

func (s *bdpCoreSelector) parse(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	fields, _, err := bdpObjectFields(raw)
	if err != nil || !json.Valid(raw) {
		return bdpInvalid("select", "expected a selector object")
	}
	for name, data := range fields {
		var values []*string
		if json.Unmarshal(data, &values) != nil || values == nil {
			return bdpInvalid("select", "%s requires an array of strings", name)
		}
		var tree *bdpCorePointers
		switch name {
		case "include":
			tree = &s.include
		case "omit":
			tree = &s.omit
		case "expand":
			if len(values) > 0 {
				return bdpInvalid("select", "reference expansion is unavailable")
			}
			continue
		default:
			return bdpInvalid("select", "unknown selector %q", name)
		}
		for _, pointer := range values {
			if pointer == nil {
				return bdpInvalid("select", "null is not a pointer")
			}
			if err := tree.add(*pointer); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s bdpCoreSelector) project(rep map[string]any) map[string]any {
	if !s.include.whole && s.include.children == nil && s.omit.children == nil && !s.omit.whole {
		return rep
	}
	s.include.whole = s.include.whole || s.include.children == nil
	v, _ := bdpCoreSelect(rep, &s.include, &s.omit)
	out, _ := v.(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	out["id"], out["type"] = rep["id"], rep["type"]
	if _, ok := rep["authority"].(string); ok {
		out["authority"] = rep["authority"]
	}
	// A partial descriptor cannot assert the operation's effective limits.
	if rep["type"] == "Operation" || rep["type"] == "package/Operation" {
		if body, ok := out["body"].(map[string]any); ok {
			delete(body, "limitsFor")
			delete(body, "limits")
		}
	}
	return out
}

func bdpCoreSelect(value any, include, omit *bdpCorePointers) (any, bool) {
	if include == nil || (omit != nil && omit.whole) {
		return nil, false
	}
	child := func(key string, v any) (any, bool) {
		inc := include.children[key]
		if include.whole {
			inc = include
		}
		var exc *bdpCorePointers
		if omit != nil {
			exc = omit.children[key]
		}
		return bdpCoreSelect(v, inc, exc)
	}
	switch v := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, item := range v {
			if selected, ok := child(key, item); ok {
				out[key] = selected
			}
		}
		return out, include.whole || len(out) > 0
	case []any:
		out := make([]any, 0, len(v))
		for i, item := range v {
			if selected, ok := child(strconv.Itoa(i), item); ok {
				out = append(out, selected)
			}
		}
		return out, include.whole || len(out) > 0
	default:
		return v, include.whole
	}
}

type bdpCoreSortKey struct {
	Field     []string
	Direction string
}

// A Call returns a single complete array. In particular, an omitted or
// zero limit does not request the first page of Protocol List.
func (s *Server) bdpCoreList(r *http.Request, c *bdpPkgCall) (any, error) {
	var filter bdpFilter
	if c.has("where") {
		var err error
		filter, err = bdpParseFilter("where", c.raw("where"))
		if err != nil {
			return nil, err
		}
	}
	if err := s.bindGenericTypes(filter); err != nil {
		return nil, err
	}
	return s.bdpOrderedResources(r, c, func(rep map[string]any) bool { return s.bdpWorkspaceMatch(filter, rep) })
}

// Query, count and search evaluate the same predicate on whole resources,
// including system resources. Never apply a storage limit before filtering.
func (s *Server) bdpStdlibRead(r *http.Request, c *bdpPkgCall) (any, error) {
	match := bdpResourcePredicate(func(map[string]any) bool { return true })
	if c.has("where") {
		var err error
		match, err = parseResourcePredicate(c.raw("where"), 0)
		if err != nil {
			return nil, err
		}
	}
	if c.op.Path == "stdlib/query" {
		return s.bdpOrderedResources(r, c, match)
	}
	search := c.op.Path == "stdlib/search"
	var text, mode string
	var limit int
	if search {
		if err := c.decode("text", &text); err != nil {
			return nil, err
		}
		if err := c.decode("mode", &mode); err != nil {
			return nil, err
		}
		if mode != "" && mode != "lexical" {
			return nil, bdpFail("search-mode-unsupported", "only lexical search is available")
		}
		if c.has("select") {
			return nil, bdpFail("capability-not-supported", "inline search hits are unavailable")
		}
		if err := c.decode("limit", &limit); err != nil {
			return nil, err
		}
		text = strings.ToLower(strings.TrimSpace(text))
		if text == "" {
			return nil, bdpInvalid("text", "expected nonempty search text")
		}
	}
	type hit struct {
		Resource any `json:"resource"`
		Score    int `json:"score"`
		id       string
	}
	hits := make([]hit, 0)
	count := 0
	err := s.bdpVisitResources(r, func(id string, resource any) error {
		rep, err := bdpGeneric(resource)
		if err != nil {
			return err
		}
		if !match(rep) {
			return nil
		}
		count++
		if search {
			if score := bdpTextScore(rep["body"], text); score > 0 {
				hits = append(hits, hit{Resource: rep["id"], Score: score, id: id})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !search {
		return count, nil
	}
	slices.SortFunc(hits, func(a, b hit) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return strings.Compare(a.id, b.id)
	})
	if limit > 0 && limit < len(hits) {
		hits = hits[:limit]
	}
	return hits, nil
}

// Count case-insensitive occurrences in string values, excluding field names.
func bdpTextScore(value any, text string) int {
	n := 0
	switch v := value.(type) {
	case string:
		return strings.Count(strings.ToLower(v), text)
	case []any:
		for _, item := range v {
			n += bdpTextScore(item, text)
		}
	case map[string]any:
		for _, item := range v {
			n += bdpTextScore(item, text)
		}
	}
	return n
}

func (s *Server) bdpOrderedResources(r *http.Request, c *bdpPkgCall, match bdpResourcePredicate) (any, error) {
	var limit int
	if err := c.decode("limit", &limit); err != nil {
		return nil, err
	}
	var keys []bdpCoreSortKey
	if err := c.decode("sort", &keys); err != nil {
		return nil, err
	}
	for _, key := range keys {
		if len(key.Field) == 0 || !bdpFilterRoots[key.Field[0]] {
			return nil, bdpInvalid("sort", "expected an envelope field path")
		}
	}
	var sel bdpCoreSelector
	if err := sel.parse(c.raw("select")); err != nil {
		return nil, err
	}

	rows := make([]map[string]any, 0)
	// A later product row cannot outrank the first limit product rows in
	// default ID order. System rows still compete with that entire prefix.
	prefix := 0
	if c.op.Path == "core/list" && !c.has("where") && len(keys) == 0 {
		prefix = limit
	}
	err := s.bdpVisitPrefix(r, prefix, func(_ string, resource any) error {
		rep, err := bdpGeneric(resource)
		if err != nil {
			return err
		}
		if match(rep) {
			rows = append(rows, rep)
			if c.op.Path == "core/list" && limit == 0 && len(rows) > bdpcatalog.CoreListMaxLimit {
				return bdpFail("limit-exceeded", "more than %d matching resources", bdpcatalog.CoreListMaxLimit)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	keys = append(keys, bdpCoreSortKey{Field: []string{"id", "id"}})
	slices.SortFunc(rows, func(a, b map[string]any) int {
		for _, key := range keys {
			x, _ := bdpLookup(a, key.Field)
			y, _ := bdpLookup(b, key.Field)
			order, ok := bdpOrder(x, y)
			if !ok {
				// Keep heterogeneous values deterministic across packages.
				order = strings.Compare(fmt.Sprintf("%T", x), fmt.Sprintf("%T", y))
			}
			if order != 0 {
				if key.Direction == "desc" {
					return -order
				}
				return order
			}
		}
		return 0
	})
	if limit > 0 && limit < len(rows) {
		rows = rows[:limit]
	}
	for i, row := range rows {
		rows[i] = sel.project(row)
	}
	return rows, nil
}

// bdpVisitResources gives Core List and Protocol List the same live inventory.
// Each applies its own ordering and limits after including system resources.
func (s *Server) bdpVisitResources(r *http.Request, add func(string, any) error) error {
	return s.bdpVisitPrefix(r, 0, add)
}
func (s *Server) bdpVisitPrefix(r *http.Request, prefix int, add func(string, any) error) error {
	if ws := s.cfg.GenericReads; ws != nil {
		var base bdpbead.TypeRef
		if len(s.cfg.domainOps) > 0 {
			base = s.cfg.domainOps[0].base
		}
		beads, err := ws.ListCurrent(r.Context(), base, 256, prefix)
		if err != nil {
			return fmt.Errorf("generic inventory unavailable")
		}
		for _, b := range beads {
			rep, err := bdpGenericResource(b)
			if err != nil {
				return err
			}
			if err := add(b.ID, rep); err != nil {
				return err
			}
		}
	} else {
		reader, err := s.reader(r)
		if err != nil {
			return err
		}
		// A storage limit here would discard candidates before global ordering.
		all := 0
		page, err := reader.List(r.Context(), issueops.ListRequest{
			AllFlag: true, IncludeAllTypes: true, SkipCounts: true, SortBy: string(orderCreated), Limit: &all,
		})
		if err != nil {
			return err
		}
		if page.HasMore {
			return bdpFail("limit-exceeded", "incomplete storage result")
		}
		for _, item := range page.Items {
			if item != nil && item.Issue != nil {
				if err := add(item.Issue.ID, bdpRepOf(item.Issue)); err != nil {
					return err
				}
			}
		}
	}
	caps := s.bdpCapabilitiesResource()
	if err := add(caps.ID.ID, caps); err != nil {
		return err
	}
	if s.cfg.EventsJournalEnabled {
		changes := s.bdpChangesResource()
		if err := add(changes.ID.ID, changes); err != nil {
			return err
		}
	}
	for _, m := range s.cfg.domainOps {
		if err := add(m.id, m.member); err != nil {
			return err
		}
	}
	for _, op := range s.operationCatalog().Ops() {
		if !s.ossTrackerInstalled(op.Path) {
			continue
		}
		if err := add(op.InstalledID, op.Member); err != nil {
			return err
		}
	}
	return nil
}

// Discovery enumerates installed descriptors only. The issue store and the
// package schema definitions are not installations of BeadType resources.
func (s *Server) bdpInstalledItems(kind string) []json.RawMessage {
	items := make([]json.RawMessage, 0)
	if cat := s.operationCatalog(); kind == "operations" && cat.Pack == "core" {
		for _, m := range s.cfg.domainOps {
			items = append(items, m.member)
		}
		for _, op := range cat.Ops() {
			if !s.ossTrackerInstalled(op.Path) {
				continue
			}
			items = append(items, op.Member)
		}
	}
	return items
}

func (s *Server) bdpInstalledCollection(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept")
		format := bdpListFormat(r.Header.Values("Accept"))
		if format == "" {
			s.failBDP(w, r, "not-acceptable", kind+" offers application/json and application/jsonl")
			return
		}
		if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
			s.failBDP(w, r, "invalid-parameter", "invalid discovery query encoding")
			return
		}
		if _, err := bdpQuery(r, kind); err != nil {
			s.bdpWriteProblem(w, r, err)
			return
		}
		items := s.bdpInstalledItems(kind)
		if format == "application/jsonl" {
			w.Header().Set("Content-Type", format)
			w.WriteHeader(http.StatusOK)
			enc := json.NewEncoder(w)
			for _, item := range items {
				if err := enc.Encode(item); err != nil {
					return
				}
			}
			return
		}
		writeJSON(w, items)
	}
}

// Protocol List walks IDs, independently of the filtered core/list Call.
func (s *Server) bdpProtocolList(w http.ResponseWriter, r *http.Request) {
	if bdpCatalog().Pack != "core" {
		s.bdpNotOffered("list")(w, r)
		return
	}
	w.Header().Add("Vary", "Accept")
	format := bdpListFormat(r.Header.Values("Accept"))
	if format == "" {
		s.failBDP(w, r, "not-acceptable", "list offers application/json and application/jsonl")
		return
	}
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		s.failBDP(w, r, "invalid-parameter", "invalid list query encoding")
		return
	}
	q, err := bdpQuery(r, "list", "after", "limit")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	limit, err := bdpLimit(q, 1)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}

	// Go string order is unsigned byte order. The exclusive boundary need
	// not be present, including when it was deleted since the last page.
	items := make(map[string]any)
	var ids []string
	err = s.bdpVisitResources(r, func(id string, resource any) error {
		if id > q["after"] {
			if _, seen := items[id]; !seen {
				ids = append(ids, id)
			}
			items[id] = resource
		}
		return nil
	})
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	slices.Sort(ids)
	ids = ids[:min(limit, len(ids))]
	if format == "application/jsonl" {
		w.Header().Set("Content-Type", format)
		enc := json.NewEncoder(w)
		for _, id := range ids {
			if err := enc.Encode(items[id]); err != nil {
				return
			}
		}
		return
	}
	page := make([]any, 0, len(ids))
	for _, id := range ids {
		page = append(page, items[id])
	}
	writeJSON(w, page)
}

// For each offer the most specific range sets its quality, even at q=0.
// JSON wins ties, including the default when no Accept field was sent.
func bdpListFormat(headers []string) string {
	return bdpCollectionFormat(headers, "application/json", "application/jsonl")
}

func bdpCollectionFormat(headers []string, offers ...string) string {
	if len(offers) == 0 {
		return ""
	}
	if len(headers) == 0 {
		return offers[0]
	}
	specificity := make([]int, len(offers))
	quality := make([]float64, len(offers))
	for _, header := range headers {
		for part := range strings.SplitSeq(header, ",") {
			media, params, err := mime.ParseMediaType(part)
			if err != nil {
				continue
			}
			q := 1.0
			if raw, ok := params["q"]; ok {
				q, err = strconv.ParseFloat(raw, 64)
				if err != nil || !(q >= 0 && q <= 1) {
					continue
				}
				delete(params, "q")
			}
			if len(params) != 0 {
				continue
			}
			for i, offer := range offers {
				rank := 0
				switch media {
				case "*/*":
					rank = 1
				case "application/*", "text/*":
					if strings.HasPrefix(offer, strings.TrimSuffix(media, "*")) {
						rank = 2
					}
				case offer:
					rank = 3
				}
				if rank > specificity[i] {
					specificity[i], quality[i] = rank, q
				}
			}
		}
	}
	var selected string
	var best float64
	for i, q := range quality {
		if q > best {
			selected, best = offers[i], q
		}
	}
	return selected
}

func bdpGenericResource(b bdpbead.Bead) (map[string]any, error) {
	rep, err := bdpGeneric(b)
	if err != nil {
		return nil, err
	}
	rep["id"] = map[string]any{"id": b.ID}
	return rep, nil
}

func (s *Server) ossTrackerInstalled(path string) bool {
	if s.isOSSWorkflowOp(path) {
		return s.cfg.OSSWorkflowOps[strings.TrimPrefix(path, "beads-oss/")] != nil
	}
	if installed, admin := s.ossAdministrationInstalled(path); admin {
		return installed
	}
	if maintenanceMember(path) {
		return s.cfg.OSSMaintenance[strings.TrimPrefix(path, "beads-oss/")] != nil
	}
	switch path {
	case "beads-oss/config/setMany":
		return s.cfg.OSSSetPublicConfig != nil
	case "beads-oss/config/show":
		return s.cfg.OSSConfigShow
	case "beads-oss/branch":
		return len(s.cfg.OSSBranchPolicy) >= 2 && s.cfg.OSSBranchState != nil && s.cfg.OSSBranchCreate != nil
	case "beads-oss/repo/list":
		return s.cfg.OSSRepoList != nil
	case "beads-oss/backup/status":
		return s.cfg.OSSBackupStatus != nil
	}
	member, tracker := strings.CutPrefix(path, "beads-oss/synchronization/")
	return !tracker || s.cfg.OSSTrackerReads[member] != nil || s.cfg.OSSTrackerWrites[member] != nil
}
