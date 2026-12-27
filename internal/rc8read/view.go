package rc8read

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/bdpbead"
)

var validEpoch = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

const wire811 = "0.2.3-rc.8.1.1"

// All reads operate on one caller-visible journal snapshot and the same
// immutable verified installation. The owner serializes continuation access.
type view struct {
	frames bool // Only for a scope authorized to read complete call contents.
	graph  *graphSnapshot
	presentation
	installed []object
}

func (h *view) member(id string) object {
	for _, row := range h.installed {
		if rowID(row) == id {
			return row
		}
	}
	return nil
}

func (h *view) apply(s selection, r object) object {
	// Only declared direct references on our installed descriptors expand.
	// Do not infer links from the shape of a dynamic record property.
	if len(s.expand) > 0 && strings.HasPrefix(rowID(r), "sys/") {
		resolve := func(value any) any {
			ref := obj(value)
			target := h.member(str(ref["id"]))
			if target != nil && ref["scope"] == nil && (ref["rev"] == nil || ref["rev"] == obj(target["id"])["rev"]) {
				return target
			}
			return value
		}
		r = maps.Clone(r)
		body := maps.Clone(obj(r["body"]))
		if s.expand["definition"] && body["definition"] != nil {
			body["definition"] = resolve(body["definition"])
		}
		if s.expand["imports"] && r["type"] == "Package" {
			imports := maps.Clone(obj(body["imports"]))
			for n, v := range imports {
				imports[n] = resolve(v)
			}
			body["imports"] = imports
		}
		r["body"] = body
	}
	m := s.project(r)
	if r["type"] == "Operation" && (s.include != nil || len(s.omit) > 0 || len(s.expand) > 0) {
		delete(obj(m["body"]), "limitsFor")
	}
	return m
}
func (h *view) list(path string, q url.Values, a object, c bdpbead.Cut) (any, error) {
	if path == "-/list" {
		var err error
		a, err = h.intrinsicArgs(q)
		if err != nil {
			return nil, err
		}
	} else if a == nil && !allowed(q, "bdp-page-size") {
		return nil, badInput
	}
	system := false
	limit := 0
	if a != nil {
		if !hasOnly(a, "limit includeSystem where sort select") || !bools(a, "includeSystem") {
			return nil, unsupported
		}
		system = a["includeSystem"] == true
		if v, yes := a["limit"]; yes {
			if _, ok := v.(json.Number); !ok {
				return nil, badInput
			}
			n, e := strconv.Atoi(fmt.Sprint(v))
			if e != nil {
				return nil, badInput
			}
			limit = n
		}
	}
	if where, ok := a["where"]; ok {
		if _, err := matches(nil, where); err != nil {
			return nil, err
		}
	}
	if limit < 0 || limit > 1000 {
		return nil, badInput
	}
	rows := []object{}
	if path != "-/types" && path != "-/operations" {
		for id, e := range c.Heads {
			if system || !strings.HasPrefix(id, "sys/") {
				rows = append(rows, h.graph.image(unpack(e.State)))
			}
		}
	}
	for _, r := range h.installed {
		if _, stored := c.Heads[rowID(r)]; stored {
			continue
		}
		graphType := r["type"] == "BeadType" || r["type"] == "RelationshipType"
		if path == "-/types" && graphType && obj(r["body"])["definition"] != nil ||
			path == "-/operations" && r["type"] == "Operation" ||
			system && path != "-/types" && path != "-/operations" {
			rows = append(rows, r)
		}
	}
	if where, ok := a["where"]; ok {
		filtered := rows[:0]
		for _, row := range rows {
			keep, err := matches(row, where)
			if err != nil {
				return nil, err
			}
			if keep {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}
	slices.SortFunc(rows, func(x, y object) int { return strings.Compare(rowID(x), rowID(y)) })
	if x, ok := a["sort"]; ok {
		if err := orderRows(rows, x); err != nil {
			return nil, err
		}
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	if x, ok := a["select"]; ok {
		sel, e := selector(x)
		if e != nil {
			return nil, e
		}
		for i, r := range rows {
			rows[i] = h.apply(sel, r)
		}
	}
	if q.Has("bdp-page-size") {
		n := number(q, "bdp-page-size", 0)
		if n <= 0 {
			return nil, badInput
		}
		return h.page(path, rows, n, ""), nil
	}
	return rows, nil
}

// A nil slot advances the physical cursor without consuming a visible
// result. The journal has already validated every mixed ordinal and kind.
func (h *view) changesAfter(c bdpbead.Cut, after int) ([]json.RawMessage, error) {
	if c.Feed == nil {
		if after < 0 || after > len(c.History) {
			return nil, badInput
		}
		rows := make([]json.RawMessage, 0, len(c.History)-after)
		for _, e := range c.History[after:] {
			rows = append(rows, e.Event)
		}
		return rows, nil
	}
	if after < 0 || after > len(c.Feed) {
		return nil, badInput
	}
	pending := c.Feed[after:]
	if h.frames {
		return pending, nil
	}
	visible := make([]json.RawMessage, len(pending))
	for i, event := range pending {
		switch str(unpack(event)["kind"]) {
		case "created", "updated", "deleted":
			visible[i] = event
		}
	}
	return visible, nil
}

func (h *view) get(w http.ResponseWriter, path string, q url.Values, c bdpbead.Cut) (any, error) {
	miss := refusal{404, "resource-not-found", ""}
	expired := refusal{410, "cursor-expired", ""}
	switch path {
	case "", "-/capabilities":
		if len(q) > 0 {
			return nil, badInput
		}
		if path == "" {
			return object{"version": wire811, "about": fmt.Sprintf("[Capabilities](%s-/capabilities)\n\n[Types](%s-/types)\n\n[Operations](%s-/operations)", h.base, h.base, h.base)}, nil
		}
		w.Header().Set("Link", "<"+h.base+">; rel=\"service\"")
		return caps81(), nil
	case "-/list", "-/types", "-/operations":
		return h.list(path, q, nil, c)
	case "-/changes":
		if !allowed(q, "after epoch limit") {
			return nil, badInput
		}
		after, n := number(q, "after", 0), number(q, "limit", 0)
		if after < 0 || n < 0 || n == 0 && q.Has("limit") || after > 0 && !q.Has("epoch") {
			return nil, badInput
		}
		if q.Has("epoch") && !validEpoch.MatchString(q.Get("epoch")) {
			return nil, badInput
		}
		if q.Has("epoch") && q.Get("epoch") != c.Epoch {
			return nil, expired
		}
		pending, err := h.changesAfter(c, after)
		if err != nil {
			return nil, err
		}
		w.Header().Set("BDP-Change-Epoch", c.Epoch)
		var buf bytes.Buffer
		for _, event := range pending {
			if event == nil {
				continue
			}
			buf.Write(event)
			buf.WriteByte('\n')
			if n > 0 {
				n--
				if n == 0 {
					break
				}
			}
		}
		return buf.Bytes(), nil
	case "-/export":
		if !allowed(q, "history") || q.Has("history") && q.Get("history") != "true" && q.Get("history") != "false" {
			return nil, badInput
		}
		if q.Get("history") == "true" {
			return nil, unsupported
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		_ = enc.Encode(object{"kind": "export-begin", "scope": h.base, "cursor": rand.Text(), "history": false, "changeEpoch": c.Epoch, "changeOrdinal": c.Ordinal})
		for _, k := range slices.Sorted(maps.Keys(c.Heads)) {
			raw := c.Heads[k].State
			if h.graph != nil && !strings.HasPrefix(k, "sys/") {
				raw = encode(h.graph.image(unpack(raw)))
			}
			buf.Write(raw)
			buf.WriteByte('\n')
		}
		_ = enc.Encode(object{"kind": "export-end", "count": len(c.Heads)})
		return buf.Bytes(), nil
	}
	if token, ok := strings.CutPrefix(path, "-/pages/"); ok {
		p, found := h.next[token]
		if !found || p.step == 0 {
			return nil, miss
		}
		if len(q) != 0 {
			return nil, badInput
		}
		return h.page(p.path, p.rows, p.step, token), nil
	}
	if id, ok := strings.CutSuffix(path, "/-/revisions"); ok {
		n := number(q, "limit", 100)
		if !allowed(q, "limit after") || n < 1 {
			return nil, badInput
		}
		rows := []object{}
		token := q.Get("after")
		if q.Has("after") {
			p, ok := h.next[token]
			if !ok || p.path != path {
				return nil, badInput
			}
			rows = p.rows
		} else {
			for _, e := range c.History {
				if e.ID == id {
					rows = append(rows, h.graph.image(unpack(e.State)))
				}
			}
		}
		if len(rows) == 0 {
			return nil, miss
		}
		if len(rows) > n {
			key := rand.Text()
			h.next[key] = window{path: path, rows: rows[n:]}
			q.Set("after", key)
			w.Header().Set("Link", "<"+h.base+escapedID(id)+"/-/revisions"+"?"+q.Encode()+">; rel=\"next\"")
			rows = rows[:n]
		}
		return rows, nil
	}
	return h.show(w, path, q, c, false)
}

func (h *view) show(w http.ResponseWriter, path string, q url.Values, c bdpbead.Cut, installed bool) (any, error) {
	miss := refusal{404, "resource-not-found", ""}
	var sel selection
	if q.Has("select") {
		raw := []byte(q.Get("select"))
		if !bdpbead.UniqueJSON(raw) {
			return nil, badInput
		}
		var e error
		sel, e = selector(unpack(raw))
		if e != nil {
			return nil, e
		}
	}
	if !allowed(q, "revision select") || q.Has("revision") && q.Get("revision") == "" {
		return nil, badInput
	}
	if !installed {
		if len(sel.expand) > 0 {
			return nil, unsupported
		}
		w.Header().Set("Link", "<"+h.base+">; rel=\"service\"")
	}
	// Only the projected members are computed. Protected records use journal pins.
	if m := h.member(path); m != nil && !protected(m) {
		if q.Has("revision") && obj(m["id"])["rev"] != q.Get("revision") {
			return nil, miss
		}
		return h.apply(sel, m), nil
	}
	if q.Has("revision") {
		for _, e := range c.History {
			if e.ID == path && e.Rev == q.Get("revision") {
				return h.apply(sel, h.graph.image(unpack(e.State))), nil
			}
		}
		return nil, miss
	}
	if e, ok := c.Heads[path]; ok {
		return h.apply(sel, h.graph.image(unpack(e.State))), nil
	}
	for _, e := range c.History {
		if e.ID == path {
			return nil, refusal{410, "resource-erased", ""}
		}
	}
	return nil, miss
}
func caps81() object {
	return object{"scope": object{"storageClasses": []string{"durable"}, "revisionModel": "versioned", "idModel": "permanent", "provenance": true},
		"intrinsics": object{"show": object{}, "list": object{"maxLimit": 1000}, "types": object{}, "operations": object{}, "call": object{}, "revisions": object{}, "changes": object{"sse": true}, "export": object{"history": false, "continuation": false}, "import": object{"history": false, "atomic": true}},
		"pages":      object{"maxPageSize": 100, "minLifetimeSeconds": 300}}
}

// Interpret only complete JSON scalars. The unquoted string fallback is
// deliberately unavailable for malformed numbers and structured input.
func scalarValue(raw string) (any, error) {
	if json.Valid([]byte(raw)) {
		var value any
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if d.Decode(&value) != nil {
			return nil, badInput
		}
		switch value.(type) {
		case object, []any:
			return nil, badInput
		}
		return value, nil
	}
	text := strings.TrimSpace(raw)
	if text != "" && strings.ContainsRune("\"[{-0123456789", rune(text[0])) {
		return nil, badInput
	}
	return raw, nil
}

func (h *view) intrinsicArgs(q url.Values) (object, error) {
	terms := []any{}
	eq := func(path []any, v any) {
		terms = append(terms, object{"field": path, "kind": "compare", "op": "eq", "value": v})
	}
	a := object{}
	for key, values := range q {
		if len(values) != 1 {
			return nil, badInput
		}
		s := values[0]
		switch key {
		case "bdp-page-size":
		case "limit":
			n := number(q, key, 0)
			if n < 0 {
				return nil, badInput
			}
			a[key] = json.Number(strconv.Itoa(n))
		case "includeSystem":
			if s != "true" && s != "false" {
				return nil, badInput
			}
			a[key] = s == "true"
		case "type":
			t := resolveType(h.installed, s)
			if t.authority == "" || t.name == "" {
				return nil, badInput
			}
			eq([]any{"type"}, t.name)
			eq([]any{"authority"}, t.authority)
		default:
			field, ok := strings.CutPrefix(key, "body.")
			if !ok || !localName.MatchString(field) {
				return nil, badInput
			}
			v, e := scalarValue(s)
			if e != nil {
				return nil, e
			}
			eq([]any{"body", field}, v)
		}
	}
	if len(terms) > 0 {
		a["where"] = terms
	}
	return a, nil
}
