package rc8read

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

func unpack(raw []byte) object {
	var m object
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&m) != nil {
		return nil
	}
	return m
}

func encode(v any) []byte { b, _ := json.Marshal(v); return b }

func obj(x any) object { m, _ := x.(object); return m }

func str(x any) string { s, _ := x.(string); return s }

func hasOnly(m object, keys string) bool {
	if m == nil {
		return false
	}
	for k := range m {
		if !strings.Contains(" "+keys+" ", " "+k+" ") || strings.Contains(k, " ") {
			return false
		}
	}
	return true
}

func rowID(r object) string { return str(obj(r["id"])["id"]) }

type refusal struct {
	status int
	code   string
	detail string
}

func (e refusal) Error() string { return e.code }

var badInput = refusal{400, "invalid-parameter", ""}
var unsupported = refusal{501, "capability-not-supported", ""}

func fieldPath(raw any) ([]string, error) {
	path, ok := raw.([]any)
	if !ok || len(path) == 0 {
		return nil, badInput
	}
	result := make([]string, len(path))
	for i, v := range path {
		key, ok := v.(string)
		if !ok {
			return nil, badInput
		}
		result[i] = key
	}
	switch result[0] {
	case "id", "authority", "type", "body", "metadata", "provenance", "createdAt", "storageClass", "retired", "current", "transaction":
	default:
		return nil, badInput
	}
	return result, nil
}

func field(row object, path []string) (any, bool) {
	var v any = row
	for _, key := range path {
		x, ok := obj(v)[key]
		if !ok {
			return nil, false
		}
		v = x
	}
	return v, true
}

type orderKey struct {
	rank int
	text string
	num  *big.Rat
}

func keyFor(v any, present bool) (orderKey, error) {
	if !present {
		return orderKey{}, nil
	}
	switch x := v.(type) {
	case nil:
		return orderKey{rank: 1}, nil
	case bool:
		if x {
			return orderKey{rank: 3}, nil
		}
		return orderKey{rank: 2}, nil
	case json.Number:
		n, ok := new(big.Rat).SetString(string(x))
		if !ok {
			return orderKey{}, unsupported
		}
		return orderKey{rank: 4, num: n}, nil
	case string:
		return orderKey{rank: 5, text: x}, nil
	}
	return orderKey{}, nil
}

func (a orderKey) compare(b orderKey) int {
	if a.rank != b.rank {
		return cmp.Compare(a.rank, b.rank)
	}
	if a.num != nil {
		return a.num.Cmp(b.num)
	}
	return strings.Compare(a.text, b.text)
}

func orderRows(rows []object, raw any) error {
	specs, ok := raw.([]any)
	if !ok {
		return badInput
	}
	// Validate every key before inspecting rows, even on an empty scan.
	type column struct {
		path []string
		dir  int
	}
	columns := make([]column, 0, len(specs))
	for _, spec := range specs {
		m := obj(spec)
		if !hasOnly(m, "field direction") {
			return badInput
		}
		path, e := fieldPath(m["field"])
		if e != nil {
			return e
		}
		dir := 1
		if d, yes := m["direction"]; yes {
			switch d {
			case "desc":
				dir = -1
			case "asc":
			default:
				return badInput
			}
		}
		columns = append(columns, column{path, dir})
	}
	// Compute the whole tuple before reordering. A refused key cannot
	// leave a partially sorted result. Live rows have distinct local IDs.
	keys := make(map[string][]orderKey, len(rows))
	for _, r := range rows {
		tuple := make([]orderKey, len(columns))
		for i, c := range columns {
			k, e := keyFor(field(r, c.path))
			if e != nil {
				return e
			}
			tuple[i] = k
		}
		keys[rowID(r)] = tuple
	}
	slices.SortStableFunc(rows, func(a, b object) int {
		x, y := keys[rowID(a)], keys[rowID(b)]
		for i, c := range columns {
			if d := x[i].compare(y[i]); d != 0 {
				return c.dir * d
			}
		}
		return 0
	})
	return nil
}

type selection struct{ include, omit, expand map[string]bool }

func selector(v any) (selection, error) {
	var s selection
	m := obj(v)
	if !hasOnly(m, "include omit expand") {
		return s, badInput
	}
	for k, raw := range m {
		a, ok := raw.([]any)
		if !ok {
			return s, badInput
		}
		paths := map[string]bool{}
		for _, p := range a {
			key, ok := p.(string)
			if !ok || k != "expand" && !pointer.MatchString(key) || k == "expand" && !localName.MatchString(key) {
				return s, badInput
			}
			paths[key] = true
		}
		switch k {
		case "include":
			s.include = paths
		case "omit":
			s.omit = paths
		case "expand":
			s.expand = paths
		}
	}
	return s, nil
}

// Both pointer sets address the original tree. Compact arrays only once.
func (s selection) walk(v any, path string, whole bool) (any, bool) {
	if s.omit[path] {
		return nil, false
	}
	whole = whole || s.include[path]
	switch a := v.(type) {
	case object:
		m := object{}
		for key, x := range a {
			p := strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
			if out, ok := s.walk(x, path+"/"+p, whole); ok {
				m[key] = out
			}
		}
		return m, whole || len(m) > 0
	case []any:
		items := []any{}
		for i, x := range a {
			if out, ok := s.walk(x, path+"/"+strconv.Itoa(i), whole); ok {
				items = append(items, out)
			}
		}
		return items, whole || len(items) > 0
	}
	return v, whole
}

// project works on the authorized tree after any one-hop expansion.
func (s selection) project(r object) object {
	v, _ := s.walk(r, "", s.include == nil)
	m := obj(v)
	if m == nil {
		m = object{}
	}
	m["id"], m["type"] = maps.Clone(obj(r["id"])), r["type"]
	return m
}

// Compare numbers by exact value even inside dynamic objects and arrays.
func equalValue(a, b any) (bool, error) {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false, nil
		}
		lhs, e := keyFor(x, true)
		if e != nil {
			return false, e
		}
		rhs, e := keyFor(y, true)
		if e != nil {
			return false, e
		}
		return lhs.compare(rhs) == 0, nil
	case object:
		y, ok := b.(object)
		if !ok || len(x) != len(y) {
			return false, nil
		}
		for k, v := range x {
			w, has := y[k]
			if !has {
				return false, nil
			}
			if same, e := equalValue(v, w); e != nil || !same {
				return false, e
			}
		}
		return true, nil
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false, nil
		}
		for i, v := range x {
			if same, e := equalValue(v, y[i]); e != nil || !same {
				return false, e
			}
		}
		return true, nil
	default:
		return a == b, nil
	}
}

func comparison(actual any, op string, want any) (bool, error) {
	switch op {
	case "eq", "ne":
		same, e := equalValue(actual, want)
		return same == (op == "eq"), e
	case "in":
		set, ok := want.([]any)
		if !ok {
			return false, badInput
		}
		for _, v := range set {
			if same, e := equalValue(actual, v); same || e != nil {
				return same, e
			}
		}
		return false, nil
	case "lt", "le", "gt", "ge":
		a, e := keyFor(actual, true)
		if e != nil {
			return false, e
		}
		b, e := keyFor(want, true)
		if e != nil {
			return false, e
		}
		if a.rank != b.rank || a.rank < 4 {
			return false, nil
		}
		d := a.compare(b)
		return op == "lt" && d < 0 || op == "le" && d <= 0 || op == "gt" && d > 0 || op == "ge" && d >= 0, nil
	}
	return false, badInput
}

func matches(row object, cond any) (bool, error) {
	terms, ok := cond.([]any)
	if !ok {
		return false, badInput
	}
	type predicate struct {
		path []string
		op   string
		want any
	}
	checks := make([]predicate, 0, len(terms))
	for _, term := range terms {
		m := obj(term)
		path, e := fieldPath(m["field"])
		if e != nil || m["kind"] != "compare" || !hasOnly(m, "kind field op value") {
			return false, badInput
		}
		want, ok := m["value"]
		if !ok {
			return false, badInput
		}
		op := str(m["op"])
		switch op {
		case "in":
			if _, ok := want.([]any); !ok {
				return false, badInput
			}
		case "eq", "ne", "lt", "le", "gt", "ge":
		default:
			return false, badInput
		}
		checks = append(checks, predicate{path, op, want})
	}
	result := true
	for _, check := range checks {
		v, found := field(row, check.path)
		pass, err := comparison(v, check.op, check.want)
		if err != nil {
			return false, err
		}
		result = result && found && pass
	}
	return result, nil
}
