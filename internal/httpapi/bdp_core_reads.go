package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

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
	var rep map[string]any
	if intrinsic != nil {
		rep, err = bdpGeneric(intrinsic)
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
	raw, err := json.Marshal(selected)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	raw = append(raw, '\n')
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
	// A partial descriptor cannot assert the operation's effective limits.
	if rep["type"] == "package/Operation" {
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
	var limit int
	if err := c.decode("limit", &limit); err != nil {
		return nil, err
	}
	if limit < 0 || limit > bdpcatalog.CoreListMaxLimit {
		return nil, bdpInvalid("limit", "want 0 through %d", bdpcatalog.CoreListMaxLimit)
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
	var filter bdpFilter
	if c.has("where") {
		var err error
		filter, err = bdpParseFilter("where", c.raw("where"))
		if err != nil {
			return nil, err
		}
	}
	var sel bdpCoreSelector
	if err := sel.parse(c.raw("select")); err != nil {
		return nil, err
	}

	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	// A storage limit here would discard candidates before global ordering.
	all := 0
	page, err := reader.List(r.Context(), issueops.ListRequest{
		AllFlag: true, IncludeAllTypes: true, SkipCounts: true, SortBy: string(orderCreated), Limit: &all,
	})
	if err != nil {
		return nil, err
	}
	if page.HasMore {
		return nil, bdpFail("limit-exceeded", "incomplete storage result")
	}
	rows := make([]map[string]any, 0)
	add := func(resource any) error {
		rep, err := bdpGeneric(resource)
		if err != nil {
			return err
		}
		if filter.match(rep, bdpSupertypes) {
			rows = append(rows, rep)
			if limit == 0 && len(rows) > bdpcatalog.CoreListMaxLimit {
				return bdpFail("limit-exceeded", "more than %d matching resources", bdpcatalog.CoreListMaxLimit)
			}
		}
		return nil
	}
	for _, item := range page.Items {
		if item != nil && item.Issue != nil {
			if err := add(bdpRepOf(item.Issue)); err != nil {
				return nil, err
			}
		}
	}
	if err := add(s.bdpCapabilitiesResource()); err != nil {
		return nil, err
	}
	if s.cfg.EventsJournalEnabled {
		if err := add(s.bdpChangesResource()); err != nil {
			return nil, err
		}
	}
	for _, op := range bdpCatalog().Ops() {
		if err := add(op.Member); err != nil {
			return nil, err
		}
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
