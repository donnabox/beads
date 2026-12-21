package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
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
	accept := r.Header.Values("Accept")
	format := bdpCollectionFormat(accept, "application/json", "text/markdown")
	// Only the absent header gets the installed bead presentation default.
	// An explicit wildcard still uses the machine-first tie order.
	_, caps := intrinsic.(bdpCapabilitiesRep)
	if s.usesSnapshotCore() {
		w.Header().Add("Link", "<"+bdpBase(r)+`/>; rel="service"`)
	}
	if len(accept) == 0 && (genericType.Type != "" || caps) && s.usesSnapshotCore() {
		format = "text/markdown"
	}
	if format == "" {
		s.failBDP(w, r, "not-acceptable", "expected JSON or Markdown")
		return
	}
	// Empty records in basis declare support. The generic Markdown renderer
	// omits empty objects, so label only the visible offers in this request's
	// projected copy. Neither JSON nor user resources get this treatment.
	if _, ok := intrinsic.(bdpCapabilitiesRep); ok && format == "text/markdown" && s.usesSnapshotCore() {
		body, _ := selected["body"].(map[string]any)
		basis, _ := body["basis"].(map[string]any)
		for name, value := range basis {
			if limits, ok := value.(map[string]any); ok && len(limits) == 0 {
				basis[name] = "supported"
			}
		}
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
type stdlibRestriction string

func (e stdlibRestriction) Error() string { return string(e) }

func failStdlib(w http.ResponseWriter, r *http.Request, reason, detail string) {
	const code = "invalid-parameter"
	writeProblemReason(w, r, http.StatusBadRequest, code, bdpCodes[code].title, detail, reason)
}

func (s *Server) domainRead(w http.ResponseWriter, r *http.Request, req bdpCallRequest, op domainOp, format string) {
	c := &bdpPkgCall{op: &bdpcatalog.Operation{Path: "stdlib/" + op.name}, args: req.Arguments, base: bdpBase(r)}
	var limit int
	if c.has("limit") && (c.decode("limit", &limit) != nil || limit <= 0) {
		s.failBDP(w, r, "invalid-parameter", "expected positive limit")
		return
	}
	if c.has("select") {
		failStdlib(w, r, "query-capability-unsupported", "selectors unavailable")
		return
	}
	var mode string
	if c.decode("mode", &mode) != nil || c.has("mode") && mode != "lexical" {
		failStdlib(w, r, "search-mode-unsupported", "only lexical search is available")
		return
	}
	value, err := s.bdpStdlibRead(r, c)
	var restriction stdlibRestriction
	if errors.As(err, &restriction) {
		failStdlib(w, r, string(restriction), err.Error())
		return
	}
	var fault *bdpFaultError
	if errors.As(err, &fault) && fault.code == "invalid-parameter" {
		s.failBDP(w, r, fault.code, fault.detail)
		return
	}
	if err == nil {
		if data, e := json.Marshal(value); e != nil || op.success(data) != nil {
			err = bdpFail("temporarily-unavailable", "invalid Stdlib read result")
		}
	}
	s.bdpAnswerFormat(w, r, req, value, err, format)
}

// Keep JSON kinds distinct. Normalize a decimal as signed digits and
// a base-ten exponent without rounding large integers or expanding powers.
func countKey(value any) (any, error) {
	switch n := value.(type) {
	case nil, bool, string:
		return n, nil
	case json.Number:
		mantissa, exponent, hasExp := strings.Cut(strings.ToLower(n.String()), "e")
		power := new(big.Int)
		if hasExp {
			if _, ok := power.SetString(exponent, 10); !ok {
				return nil, bdpInvalid("by", "invalid numeric key")
			}
		}
		whole, frac, _ := strings.Cut(mantissa, ".")
		digits := strings.TrimLeft(strings.TrimPrefix(whole, "-")+frac, "0")
		if digits == "" {
			return json.Number("0"), nil
		}
		significant := strings.TrimRight(digits, "0")
		power.Add(power, big.NewInt(int64(len(digits)-len(significant)-len(frac))))
		if strings.HasPrefix(whole, "-") {
			significant = "-" + significant
		}
		return json.Number(significant + "e" + power.String()), nil
	default:
		return nil, bdpInvalid("by", "grouping requires scalar keys")
	}
}

func (s *Server) bdpStdlibRead(r *http.Request, c *bdpPkgCall) (any, error) {
	match := bdpResourcePredicate(func(map[string]any) bool { return true })
	if c.has("where") {
		var err error
		if s.cfg.GenericReads != nil {
			match, err = parseBoundPredicate(c.raw("where"), 0, s)
			var restriction stdlibRestriction
			if err != nil && !errors.As(err, &restriction) {
				return nil, stdlibRestriction("malformed-query")
			}
		} else {
			match, err = parseResourcePredicate(c.raw("where"))
		}
		if err != nil {
			return nil, err
		}
	}
	if c.op.Path == "stdlib/query" {
		return s.bdpOrderedResources(r, c, match)
	}
	grouping := c.op.Path == "stdlib/groupCount"
	var by []string
	type bucket struct {
		Key   any `json:"key"`
		Count int `json:"count"`
	}
	var groups []bucket
	var positions map[any]int
	if grouping {
		if err := c.decode("by", &by); err != nil || len(by) == 0 {
			return nil, bdpInvalid("by", "expected nonempty grouping path")
		}
		groups = make([]bucket, 0)
		positions = make(map[any]int)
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
			return nil, bdpInvalid("mode", "only lexical search is available")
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
		if grouping {
			value, _ := bdpLookup(rep, by)
			key, e := countKey(value)
			if e != nil {
				return e
			}
			pos, found := positions[key]
			if !found {
				pos = len(groups)
				positions[key] = pos
				groups = append(groups, bucket{Key: value})
			}
			groups[pos].Count++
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
	if grouping {
		return groups, nil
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
			x, xok := bdpLookup(a, key.Field)
			y, yok := bdpLookup(b, key.Field)
			order, ok := bdpOrder(x, y)
			if c.op.Path == "stdlib/query" && s.cfg.GenericReads != nil {
				order = queryOrder(x, xok, y, yok)
			} else if !ok {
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

// Stdlib query-order distinguishes absent paths from explicit JSON null.
// Structured values tie with absent paths and fall through to the next key.
func queryOrder(x any, xok bool, y any, yok bool) int {
	rank := func(v any, found bool) int {
		if !found {
			return 0
		}
		switch v.(type) {
		case nil:
			return 1
		case bool:
			return 2
		case json.Number:
			return 3
		case string:
			return 4
		default:
			return 0
		}
	}
	a, b := rank(x, xok), rank(y, yok)
	if a != b {
		return a - b
	}
	order, _ := bdpOrder(x, y)
	return order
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
	for _, m := range s.installedResources() {
		if err := add(m.id, m.member); err != nil {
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
	if kind == "types" {
		for _, m := range s.cfg.domainTypes {
			items = append(items, m.member)
		}
		return items
	}
	if cat := s.operationCatalog(); kind == "operations" && cat.Pack == "core" {
		if s.offersWorkspaceExport() {
			items = append(items, rc7Export)
		}
		if s.offersWorkspaceImport() {
			items = append(items, rc7Import)
		}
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
		if s.usesSnapshotCore() {
			format = discoveryFormat(r, true)
		}
		if format == "" {
			s.failBDP(w, r, "not-acceptable", "no acceptable format for "+kind)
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
		if s.usesSnapshotCore() {
			raw, err := encodeDiscoveryIndex(r, kind, format, items)
			if err != nil {
				s.failBDP(w, r, "temporarily-unavailable", "invalid installed member")
				return
			}
			sendDiscovery(w, r, format, raw)
			return
		}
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
	// Workspace beads come from the durable issue table. Native count
	// explicitly filters on this field, so absence would silently lose rows.
	rep["storageClass"] = "durable"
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

// RC7 installed Calls take a JSON Request. The intrinsic import route has
// its own request format. Reject other media before binding or dispatch.
func (s *Server) validCallMedia(w http.ResponseWriter, r *http.Request) bool {
	if !s.usesSnapshotCore() {
		return true
	}
	values := r.Header.Values("Content-Type")
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(values) != 1 || err != nil || media != "application/json" || (len(params) != 0 && (len(params) != 1 || !strings.EqualFold(params["charset"], "utf-8"))) {
		s.failBDP(w, r, "unsupported-media-type", "expected application/json")
		return false
	}
	return true
}

// These installed reads have direct seq<ProjectedResource> results.
// Ordinary arrays do not acquire stream offers from their JSON shape.
func rc7ReadFormat(r *http.Request, sequence bool) string {
	offers := []string{"application/json", "text/markdown"}
	if sequence {
		offers = append(offers, "application/jsonl", "text/event-stream")
	}
	return bdpCollectionFormat(r.Header.Values("Accept"), offers...)
}

// The finite read has already settled. Frame only the authorized value,
// keeping the final Reply metadata out of the provisional opening.
func (s *Server) writeReadTransfer(w http.ResponseWriter, r *http.Request, format string, reply bdpReply, value json.RawMessage) {
	var data []byte
	var err error
	if format == "text/markdown" {
		data, err = s.readMarkdown(r, value)
	} else {
		data, err = frameReadSequence(format, reply, value)
	}
	if err != nil {
		s.failBDP(w, r, "temporarily-unavailable", "cannot encode read result")
		return
	}
	w.Header().Set("Content-Type", format)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if format == "text/markdown" {
		w.Header().Set("Content-Disposition", "attachment; filename=beads.md")
	}
	//nolint:gosec // G705: typed JSON records or a Markdown attachment, never HTML.
	_, _ = w.Write(data)
}

func frameReadSequence(format string, reply bdpReply, value json.RawMessage) ([]byte, error) {
	var rows []json.RawMessage
	if json.Unmarshal(value, &rows) != nil || rows == nil {
		return nil, fmt.Errorf("expected finite sequence")
	}
	reply.Outcome = bdpSuccess{Kind: "success", Value: json.RawMessage("null")}
	tail, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	reply.Metadata = nil
	start, err := json.Marshal(reply)
	if err != nil {
		return nil, err
	}
	var out strings.Builder
	if format == "text/event-stream" {
		out.WriteString("event: start\ndata: " + string(start) + "\n\n")
		for _, row := range rows {
			out.WriteString("data: " + string(row) + "\n\n")
		}
		out.WriteString("event: reply\ndata: " + string(tail) + "\n\n")
	} else {
		out.Write(start)
		out.WriteByte('\n')
		for _, row := range rows {
			out.Write(row)
			out.WriteByte('\n')
		}
		out.Write(tail)
	}
	return []byte(out.String()), nil
}

type readMarkdownRow struct {
	ID        bdpRef
	Type      string
	Authority string
	Body      bdpbead.Object
}

func (s *Server) readMarkdown(r *http.Request, value json.RawMessage) ([]byte, error) {
	// Stdlib count is a scalar. List and query return projected resources.
	if len(value) > 0 && value[0] != '[' {
		return value, nil
	}
	var rows []readMarkdownRow
	if err := json.Unmarshal(value, &rows); err != nil {
		return nil, err
	}
	var out strings.Builder
	for _, row := range rows {
		title := s.cfg.GenericReads.ListTitle(bdpbead.TypeRef{Type: row.Type, Authority: row.Authority})
		line, err := row.inline(bdpBase(r), title)
		if err != nil {
			return nil, err
		}
		out.WriteString("- " + line + "\n")
	}
	return []byte(out.String()), nil
}

func (row readMarkdownRow) inline(base, title string) (string, error) {
	if title == "" {
		return inlineReadFields(row.Body)
	}
	raw, ok := row.Body[title]
	if !ok {
		return "{}", nil
	}
	if string(raw) == "null" {
		return "null", nil
	}
	var label string
	if err := json.Unmarshal(raw, &label); err != nil {
		return "", err
	}
	label = bdpbead.MarkdownInline(label)
	if row.ID.ID == "" {
		return label, nil
	}
	dst := readAddress(base, row.ID.ID)
	if row.ID.Rev != "" {
		dst += "?revision=" + url.QueryEscape(row.ID.Rev)
	}
	return "[" + label + "](" + dst + ")", nil
}

func inlineReadFields(body bdpbead.Object) (string, error) {
	if len(body) == 0 {
		return "{}", nil
	}
	names := make([]string, 0, len(body))
	for key := range body {
		names = append(names, key)
	}
	slices.Sort(names)
	fields := make([]string, 0, len(names))
	for _, key := range names {
		raw := body[key]
		text := string(raw)
		if len(raw) > 0 && raw[0] == '"' {
			if err := json.Unmarshal(raw, &text); err != nil {
				return "", err
			}
			text = bdpbead.MarkdownInline(text)
		} else if len(raw) > 0 && (raw[0] == '[' || raw[0] == '{') {
			text = bdpbead.MarkdownInline(text)
		}
		fields = append(fields, bdpbead.MarkdownInline(key)+": "+text)
	}
	return strings.Join(fields, " · "), nil
}

func readAddress(base, id string) string {
	parts := strings.Split(id, "/")
	for i, part := range parts {
		if part == "-" {
			parts[i] = "%2D"
		} else {
			parts[i] = bdpEscapeSegment(part)
		}
	}
	return base + "/" + strings.Join(parts, "/")

}

// Discovery defaults to a human-readable overview. An explicit wildcard
// follows the JSON-first tie order. Protocol List has a separate default.
func discoveryFormat(r *http.Request, index bool) string {
	accept := r.Header.Values("Accept")
	if len(accept) == 0 {
		return "text/markdown"
	}
	if index {
		return bdpCollectionFormat(accept, "application/json", "application/jsonl", "text/markdown")
	}
	return bdpCollectionFormat(accept, "application/json", "text/markdown")
}

func encodeDiscoveryIndex(r *http.Request, kind, format string, items []json.RawMessage) ([]byte, error) {
	if format == "application/json" {
		data, err := json.Marshal(items)
		return append(data, '\n'), err
	}
	var b strings.Builder
	if format == "application/jsonl" {
		enc := json.NewEncoder(&b)
		for _, item := range items {
			if err := enc.Encode(item); err != nil {
				return nil, err
			}
		}
		return []byte(b.String()), nil
	}
	title, fallback := "Types", "Installed type"
	if kind == "operations" {
		title, fallback = "Operations", "Installed operation"
	}
	b.WriteString("# " + title + "\n\n")
	for _, item := range items {
		var entry struct {
			ID   bdpRef
			Body struct{ MemberName, About string }
		}
		if err := json.Unmarshal(item, &entry); err != nil || entry.ID.ID == "" {
			return nil, fmt.Errorf("invalid installed %s descriptor", kind)
		}
		label := strings.TrimSpace(entry.Body.MemberName)
		if label == "" {
			label = entry.ID.ID
		}
		about := strings.Join(strings.Fields(entry.Body.About), " ")
		if about == "" {
			about = fallback
		}
		if summary := []rune(about); len(summary) > 180 {
			about = string(summary[:179]) + "…"
		}
		b.WriteString("- [" + bdpbead.MarkdownInline(label) + "](" + readAddress(bdpBase(r), entry.ID.ID) + ") — " + bdpbead.MarkdownInline(about) + "\n")
	}
	return []byte(b.String()), nil
}

func sendDiscovery(w http.ResponseWriter, r *http.Request, format string, data []byte) {
	w.Header().Set("Content-Type", format)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-cache")
	tag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(format+"\n"+string(data))))
	w.Header().Set("ETag", tag)
	for _, line := range r.Header.Values("If-None-Match") {
		for _, part := range strings.Split(line, ",") {
			token := strings.TrimSpace(part)
			if token == "*" || strings.TrimPrefix(token, "W/") == tag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	//nolint:gosec // G705: explicit negotiated types with nosniff and escaped Markdown.
	_, _ = w.Write(data)
}
