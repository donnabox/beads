package main

import (
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/bdproute"
)

func TestRoutedOmit(t *testing.T) {
	page := `{"items":[{"id":{"id":"a"},"type":"issue","body":{"title":"<T> & co","notes":"n","priority":2.50,"nested":{"notes":"stays"},"labels":["x"]}},` +
		`{"id":{"id":"b"},"type":"issue","body":{"title":"U","description":null}}],"notes":"not an item","head":"h"}`
	got, err := routedOmit([]byte(page), []string{"/body/notes", "/body/description", "/body/labels"})
	if err != nil {
		t.Fatal(err)
	}
	// The members named are gone from each item and from nowhere else.
	// What stays keeps its order and its spelling.
	want := `{"items":[{"id":{"id":"a"},"type":"issue","body":{"title":"<T> & co","priority":2.50,"nested":{"notes":"stays"}}},` +
		`{"id":{"id":"b"},"type":"issue","body":{"title":"U"}}],"notes":"not an item","head":"h"}`
	if string(got) != want {
		t.Errorf("routedOmit:\n got %s\nwant %s", got, want)
	}

	if got, err := routedOmit([]byte(`{"items":[]}`), []string{"/body/notes"}); err != nil || string(got) != `{"items":[]}` {
		t.Errorf("an empty page: %s, %v", got, err)
	}
	for _, bad := range []string{`{"items":[`, `{} {}`, ``} {
		if _, err := routedOmit([]byte(bad), nil); err == nil {
			t.Errorf("routedOmit(%q) did not fail", bad)
		}
	}
}

func TestRoutedListParams(t *testing.T) {
	req := bdproute.Request{
		Primitive: "list",
		Limit:     20,
		Where:     []bdproute.Condition{{"kind": "missing", "field": []string{"body", "closedAt"}}},
		Sort:      []bdproute.SortKey{{Field: []string{"body", "priority"}}, {Field: []string{"id"}, Direction: "desc"}},
		Omit:      []string{"/body/notes"},
		Expand:    []string{"dependencies"},
	}
	p := routedListParams(req)
	if p.Limit != 20 || string(p.Where) != `[{"field":["body","closedAt"],"kind":"missing"}]` {
		t.Errorf("limit %d, where %s", p.Limit, p.Where)
	}
	if string(p.Sort) != `[{"field":["body","priority"]},{"field":["id"],"direction":"desc"}]` {
		t.Errorf("sort %s", p.Sort)
	}
	if string(p.Select) != `{"expand":["dependencies"],"omit":["/body/notes"]}` {
		t.Errorf("select %s", p.Select)
	}

	// An omit bd does on the answer is not sent, and a list with neither
	// an order nor a selector sends neither parameter.
	req.OmitHere, req.Expand, req.Sort = true, nil, nil
	p = routedListParams(req)
	if len(p.Select) != 0 || len(p.Sort) != 0 {
		t.Errorf("select %q and sort %q, want neither", p.Select, p.Sort)
	}
	if strings.Contains(string(p.Where), "notes") {
		t.Errorf("where %s", p.Where)
	}
}
