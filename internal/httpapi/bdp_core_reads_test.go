package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

func TestBDPCoreShowGET(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	path := "/bd-2?select=" + url.QueryEscape(`{"include":["/body/title"],"omit":["/type","/id"]}`)
	status, h, raw := ts.bdpSend(t, "GET", path, "", nil)
	got := bdpJSON(t, raw)
	want := map[string]any{"title": "two"}
	tag := h.Get("ETag")
	if status != 200 || tag == "" || got["id"].(map[string]any)["id"] != "bd-2" || got["type"] == nil || !reflect.DeepEqual(got["body"], want) {
		t.Fatalf("projected show %d %v %s", status, h, raw)
	}
	status, h, raw = ts.bdpSend(t, "GET", path, "", map[string]string{"Accept": "text/markdown, application/json;q=0.9", "If-None-Match": tag})
	if status != 200 || !strings.HasPrefix(h.Get("Content-Type"), "text/markdown") || h.Get("ETag") == tag || h.Get("ETag") == "" || !strings.Contains(string(raw), "two") || strings.Contains(strings.ToLower(string(raw)), "status") {
		t.Fatalf("selected Markdown %d %v %s", status, h, raw)
	}
	conditional := map[string]string{"If-None-Match": "W/" + tag}
	if status, _, raw = ts.bdpSend(t, "GET", path, "", conditional); status != 304 || len(raw) != 0 {
		t.Fatalf("conditional show %d %s", status, raw)
	}
	if status, _, raw = ts.bdpSend(t, "GET", "/bd-2", "", conditional); status != 200 {
		t.Fatalf("full show should have a different validator: %d %s", status, raw)
	}
	for _, query := range []string{"revision=not-current", "select=" + url.QueryEscape(`{"expand":["links"]}`), "select=" + url.QueryEscape(`{"include":["/bad~3"]}`), "select=null", "select=%XX"} {
		if status, _, raw = ts.bdpSend(t, "GET", "/bd-2?"+query, "", nil); status != 400 {
			t.Fatalf("show %s: %d %s", query, status, raw)
		}
	}
	if status, reply := ts.bdpPkgCall(t, "core/show", "target", `{"id":"bd-2"}`); status != 405 || reply["code"] != "capability-not-supported" {
		t.Fatalf("unexpected show Call %d %v", status, reply)
	}
}

func TestBDPCoreListOrderAndSelection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	status, reply := ts.bdpPkgCall(t, "core/list",
		"where", `[{"kind":"has","field":["body","priority"]},{"kind":"missing","field":["body","closedAt"]}]`,
		"sort", `[{"field":["body","priority"],"direction":"desc"}]`,
		"limit", "2", "select", `{"include":["/body/title"]}`)
	rows := bdpSuccessValue(t, status, reply).([]any)
	if len(rows) != 2 {
		t.Fatalf("rows: %v", rows)
	}
	for i, title := range []string{"four", "two"} {
		row := rows[i].(map[string]any)
		if row["type"] == nil || row["id"] == nil || !reflect.DeepEqual(row["body"], map[string]any{"title": title}) {
			t.Fatalf("row %d: %v", i, row)
		}
	}
	status, reply = ts.bdpPkgCall(t, "core/list", "where", `[{"kind":"missing","field":["id"]}]`)
	if empty, ok := bdpSuccessValue(t, status, reply).([]any); !ok || len(empty) != 0 {
		t.Fatalf("expected an empty array: %v", reply)
	}
}

func TestBDPCoreListIntrinsics(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	status, reply := ts.bdpPkgCall(t, "core/list", "limit", "0")
	rows := bdpSuccessValue(t, status, reply).([]any)
	if len(rows) != 11 {
		t.Fatalf("expected five issues, five operations and capabilities, got %d", len(rows))
	}
	for _, value := range rows {
		row := value.(map[string]any)
		id := row["id"].(map[string]any)["id"].(string)
		status, _, raw := ts.bdpSend(t, "GET", "/"+id, "", nil)
		if status != 200 || !reflect.DeepEqual(row, bdpJSON(t, raw)) {
			t.Fatalf("list and GET differ for %q: %d %.400s", id, status, raw)
		}
	}
	status, reply = ts.bdpPkgCall(t, "core/list", "where", `[{"kind":"is-type","type":{"type":"capabilities","authority":{"scope":"uri","id":"https://pkg.gastownhall.dev/core","rev":"3cba332cfb16603cc965bd49fcd5eb4846c8948c"}}}]`)
	rows = bdpSuccessValue(t, status, reply).([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"].(map[string]any)["id"] != "sys/capabilities" {
		t.Fatalf("capabilities missing: %.500v", rows)
	}
}

func TestBDPCoreListInvalidLimitBeforeDispatch(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	samples := bdpSampleIssues()
	for _, n := range []int{0, len(samples)} {
		ts := bdpCoreServer(t, newBDPMemStore(samples[:n]...))
		for _, limit := range []string{"-1", "1001"} {
			status, problem := ts.bdpPkgCall(t, "core/list", "limit", limit)
			_, wrapped := problem["outcome"]
			_, dispatched := problem["callId"]
			if status != 400 || wrapped || dispatched || problem["code"] != "invalid-parameter" {
				t.Errorf("rows=%d limit=%s: want bare invalid-parameter, got %d %.500v", n, limit, status, problem)
			}
		}
	}
}

func TestBDPCoreListBounds(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	m := newBDPMemStore()
	for i := 0; i <= 1000; i++ {
		is := bdpSampleIssues()[0]
		is.ID = fmt.Sprintf("bd-%d", i)
		m.issues[is.ID] = is
	}
	ts := bdpCoreServer(t, m)
	for _, args := range [][]string{nil, {"limit", "0"}, {"select", `{"expand":["links"]}`}} {
		status, reply := ts.bdpPkgCall(t, "core/list", args...)
		want := "invalid-parameter"
		if args == nil || args[1] == "0" {
			want = "limit-exceeded"
		}
		if status != 400 || bdpFaultProblem(t, reply)["code"] != want {
			t.Fatalf("args %v expected %s, got %d %.500v", args, want, status, reply)
		}
	}
	status, reply := ts.bdpPkgCall(t, "core/list", "limit", "1")
	if n := len(bdpSuccessValue(t, status, reply).([]any)); n != 1 {
		t.Fatalf("got %d", n)
	}
}

func TestBDPCoreSelectorArrays(t *testing.T) {
	var sel bdpCoreSelector
	if err := sel.parse(json.RawMessage(`{"include":["/body/a~1b/1","/body/a~1b/2"],"omit":["/body/a~1b/1"]}`)); err != nil {
		t.Fatal(err)
	}
	got := sel.project(map[string]any{"body": map[string]any{"a/b": []any{"first", "second", "third"}}})
	if !reflect.DeepEqual(got["body"], map[string]any{"a/b": []any{"third"}}) {
		t.Fatalf("array indexes refer to original: %v", got)
	}
}

func TestBDPProtocolList(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	status, _, raw := ts.bdpSend(t, "GET", "/sys/capabilities", "", nil)
	body := bdpJSON(t, raw)["body"].(map[string]any)
	want := map[string]any{"types": map[string]any{}, "operations": map[string]any{}, "show": map[string]any{}, "call": map[string]any{}, "list": map[string]any{"maxLimit": float64(bdpMaxLimit)}}
	if status != 200 || !reflect.DeepEqual(body["basis"], want) || len(body) != 2 || body["scope"] == nil {
		t.Fatalf("capabilities %d %s", status, raw)
	}
	get := func(query string) []map[string]any {
		t.Helper()
		status, h, raw := ts.bdpSend(t, "GET", "/-/list"+query, "", nil)
		var rows []map[string]any
		if status != 200 || h.Get("Vary") != "Accept" || json.Unmarshal(raw, &rows) != nil || rows == nil {
			t.Fatalf("list %s: %d %v %.400s", query, status, h, raw)
		}
		return rows
	}
	var ids []string
	after := ""
	for len(ids) < 12 {
		page := get("?limit=2&after=" + url.QueryEscape(after))
		if len(page) == 0 {
			break
		}
		if len(page) > 2 {
			t.Fatal("list exceeded window")
		}
		for _, row := range page {
			id := row["id"].(map[string]any)["id"].(string)
			status, _, raw := ts.bdpSend(t, "GET", "/"+id, "", nil)
			if id <= after || status != 200 || !reflect.DeepEqual(row, bdpJSON(t, raw)) {
				t.Fatalf("invalid row %q after %q: %d", id, after, status)
			}
			ids = append(ids, id)
			after = id
		}
	}
	if len(ids) != 11 || ids[5] != "sys/capabilities" || len(get("")) != 11 || len(get("?after=sys%2Fcapabilities")) != 5 || len(get("?after=sys%252Fcapabilities")) != 6 || len(get("?after=bd-2z")) != 9 {
		t.Fatalf("wrong inventory or exclusive boundary: %v", ids)
	}
	for _, q := range []string{"limit=0", "limit=-1", "limit=1.5", "limit=", "limit=1&limit=2", "after=a&after=b", "after=%XX", "select={}", "sort=x", "where=x"} {
		status, _, raw := ts.bdpSend(t, "GET", "/-/list?"+q, "", nil)
		bdpExpect(t, q, status, raw, 400, "invalid-parameter")
	}
}

func TestBDPProtocolListFormats(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	for _, accept := range []string{"application/jsonl", "application/*;q=1, application/json;q=0", "application/json;q=0.3, application/jsonl;q=0.8"} {
		status, h, raw := ts.bdpSend(t, "GET", "/-/list?limit=2", "", map[string]string{"Accept": accept})
		lines := strings.Split(string(raw), "\n")
		if status != 200 || h.Get("Content-Type") != "application/jsonl" || len(lines) != 3 || lines[2] != "" || !json.Valid([]byte(lines[0])) || !json.Valid([]byte(lines[1])) {
			t.Fatalf("Accept %q: %d %v %.400s", accept, status, h, raw)
		}
	}
	status, _, raw := ts.bdpSend(t, "GET", "/-/list?after=z", "", map[string]string{"Accept": "application/jsonl"})
	if status != 200 || len(raw) != 0 {
		t.Fatalf("empty jsonl %d %s", status, raw)
	}
	status, _, raw = ts.bdpSend(t, "GET", "/-/list", "", map[string]string{"Accept": "text/plain, */*;q=0"})
	bdpExpect(t, "unsupported format", status, raw, 406, "not-acceptable")
}

func TestBDPProtocolListClampsWindow(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	m := newBDPMemStore()
	for i := 0; i < bdpMaxLimit; i++ {
		is := bdpSampleIssues()[0]
		is.ID = fmt.Sprintf("bd-%04d", i)
		m.issues[is.ID] = is
	}
	ts := bdpCoreServer(t, m)
	status, _, raw := ts.bdpSend(t, "GET", "/-/list?limit=9999", "", nil)
	var page []json.RawMessage
	if status != 200 || json.Unmarshal(raw, &page) != nil || len(page) != bdpMaxLimit {
		t.Fatalf("window %d: %d rows %.200s", status, len(page), raw)
	}
}

func TestBDPProtocolLegacyProfile(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "")
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	status, _, raw := ts.bdpSend(t, "GET", "/sys/capabilities", "", nil)
	body := bdpJSON(t, raw)["body"].(map[string]any)
	if status != 200 || body["basis"] != nil || body["core"] == nil {
		t.Fatalf("legacy capabilities %d %s", status, raw)
	}
	status, _, raw = ts.bdpSend(t, "GET", "/-/list?limit=2", "", nil)
	bdpExpect(t, "legacy list", status, raw, 405, "capability-not-supported")
	status, _, raw = ts.bdpSend(t, "GET", "/-/enumerate?limit=2", "", nil)
	if status != 200 || bdpJSON(t, raw)["items"] == nil {
		t.Fatalf("legacy enumerate %d %s", status, raw)
	}
}

func TestBDPStdlibReads(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "1")
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	const where = `{"kind":"all","of":[{"kind":"cond","condition":{"kind":"has","field":["body","priority"]}},{"kind":"not","expr":{"kind":"cond","condition":{"kind":"has","field":["body","closedAt"]}}}]}`
	status, reply := ts.bdpPkgCall(t, "stdlib/count", "where", where)
	if got := fmt.Sprint(bdpSuccessValue(t, status, reply)); got != "4" {
		t.Fatalf("count %s", got)
	}
	status, reply = ts.bdpPkgCall(t, "stdlib/query", "where", where, "sort", `[{"field":["body","priority"],"direction":"desc"}]`, "limit", "2", "select", `{"include":["/body/title"]}`)
	rows := bdpSuccessValue(t, status, reply).([]any)
	if len(rows) != 2 {
		t.Fatalf("query %v", rows)
	}
	for i, title := range []string{"four", "two"} {
		body := rows[i].(map[string]any)["body"]
		if !reflect.DeepEqual(body, map[string]any{"title": title}) {
			t.Fatalf("row %d %v", i, body)
		}
	}
	status, reply = ts.bdpPkgCall(t, "stdlib/search", "where", where, "text", `"TWO"`)
	hits := bdpSuccessValue(t, status, reply).([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["resource"].(map[string]any)["id"] != "bd-2" {
		t.Fatalf("search %v", hits)
	}
	for _, op := range []string{"query", "count", "search"} {
		for _, scope := range []string{"null", `"https://scope.example/"`} {
			args := []string{"where", where, "scope", scope}
			if op == "search" {
				args = append(args, "text", `"two"`)
			}
			status, p := ts.bdpPkgCall(t, "stdlib/"+op, args...)
			if status != 400 || p["code"] != "invalid-parameter" || p["outcome"] != nil || p["callId"] != nil {
				t.Errorf("%s explicit scope: %d %v", op, status, p)
			}
		}
	}
}

func TestBDPStdlibGraphTraversal(t *testing.T) {
	edge := func(a, b, typ string) bdpLinkEdge {
		return bdpLinkEdge{Edge: bdpRepID{ID: a + b}, Type: typ, Source: bdpRepID{ID: a}, Target: bdpRepID{ID: b}}
	}
	edges := []bdpLinkEdge{edge("a", "b", "issue/Blocks"), edge("b", "c", "issue/Related"), edge("c", "a", "issue/Related"), edge("x", "y", "issue/Related")}
	for _, tc := range []struct {
		name, direction string
		depth           int
		roots, prefixes []string
		nodes           map[string]int
		ids             []string
	}{
		{"zero", "both", 0, []string{"b"}, nil, map[string]int{"b": 0}, []string{}},
		{"incoming", "in", 1, []string{"a"}, nil, map[string]int{"a": 0, "c": 1}, []string{"ca"}},
		{"cycle", "out", 4, []string{"a"}, nil, map[string]int{"a": 0, "b": 1, "c": 2}, []string{"ab", "bc", "ca"}},
		{"two-roots", "both", 3, []string{"a", "c", "a"}, []string{"issue"}, map[string]int{"a": 0, "c": 0, "b": 1}, []string{"ab", "ca", "bc"}},
		{"filtered", "both", 2, []string{"b"}, []string{"issue/Blocks"}, map[string]int{"a": 1, "b": 0}, []string{"ab"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(bdpTraverseLinks(tc.roots, edges, tc.direction, tc.depth, tc.prefixes))
			if err != nil {
				t.Fatal(err)
			}
			var graph struct {
				Nodes []struct {
					Resource bdpRepID
					Depth    int
				}
				Edges []bdpLinkEdge
			}
			if err := json.Unmarshal(encoded, &graph); err != nil {
				t.Fatal(err)
			}
			nodes := map[string]int{}
			for _, node := range graph.Nodes {
				nodes[node.Resource.ID] = node.Depth
			}
			ids := []string{}
			for _, e := range graph.Edges {
				ids = append(ids, e.Edge.ID)
			}
			if len(graph.Nodes) != len(tc.nodes) || graph.Edges == nil || !reflect.DeepEqual(tc.nodes, nodes) || !reflect.DeepEqual(ids, tc.ids) {
				t.Fatalf("graph %s", encoded)
			}
		})
	}
}

func TestBDPDiscoveryCollections(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "")
	ts := bdpCoreServer(t, newBDPMemStore())
	for _, kind := range []string{"types", "operations"} {
		t.Run(kind, func(t *testing.T) {
			path := "/-/" + kind
			status, h, raw := ts.bdpSend(t, "GET", path, "", nil)
			var rows []map[string]any
			if status != 200 || json.Unmarshal(raw, &rows) != nil || rows == nil || !strings.Contains(h.Get("Vary"), "Accept") {
				t.Fatalf("%d %v %s", status, h, raw)
			}
			if (kind == "types" && len(rows) != 0) || (kind == "operations" && len(rows) != 5) {
				t.Fatalf("%s: %s", kind, raw)
			}
			status, h, raw = ts.bdpSend(t, "GET", path, "", map[string]string{"Accept": "application/jsonl"})
			lines := strings.Split(string(raw), "\n")
			if status != 200 || h.Get("Content-Type") != "application/jsonl" || len(lines) != len(rows)+1 || lines[len(rows)] != "" {
				t.Fatalf("%d %v %s", status, h, raw)
			}
			seen := map[string]bool{}
			for i, row := range rows {
				id := row["id"].(map[string]any)["id"].(string)
				code, _, one := ts.bdpSend(t, "GET", "/"+id, "", nil)
				if seen[id] || code != 200 || !reflect.DeepEqual(row, bdpJSON(t, one)) || !reflect.DeepEqual(row, bdpJSON(t, []byte(lines[i]))) {
					t.Fatalf("bad descriptor %s: %s", id, one)
				}
				seen[id] = true
			}
			if code, _, _ := ts.bdpSend(t, "GET", path+"?limit=1", "", nil); code != 400 {
				t.Fatalf("unknown parameter: %d", code)
			}
			if code, _, _ := ts.bdpSend(t, "GET", path, "", map[string]string{"Accept": "text/plain"}); code != 406 {
				t.Fatalf("encoding: %d", code)
			}
		})
	}
	if code, _, _ := ts.bdpSend(t, "POST", "/sys/packages/stdlib/reflect/-/call", `{"arguments":{}}`, nil); code != 404 {
		t.Fatalf("legacy reflect still mounted: %d", code)
	}
}

func TestBDPStdlibGraphBinding(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "1")
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	const roots = `[{"id":"bd-1"}]`
	for _, bad := range [][]string{
		{},
		{"roots", roots, "scope", "null"},
		{"roots", roots, "scope", `"https://scope.example/"`},
		{"roots", roots, "direction", `"sideways"`},
		{"roots", roots, "depth", "-1"},
		{"roots", roots, "depth", "0.5"},
		{"roots", roots, "edgeTypes", `"issue/Blocks"`},
	} {
		status, p := ts.bdpPkgCall(t, "stdlib/graph", bad...)
		if status != 400 || p["code"] != "invalid-parameter" || p["outcome"] != nil || p["callId"] != nil {
			t.Errorf("arguments %v: %d %v", bad, status, p)
		}
	}
}

func TestBDPDiscoveryEmpty(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "")
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "")
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "")
	ts := bdpCoreServer(t, newBDPMemStore())
	for _, kind := range []string{"types", "operations"} {
		t.Run(kind, func(t *testing.T) {
			path := "/-/" + kind
			code, _, body := ts.bdpSend(t, "GET", path, "", nil)
			if code != 200 || strings.TrimSpace(string(body)) != "[]" {
				t.Fatalf("JSON: %d %s", code, body)
			}
			code, _, body = ts.bdpSend(t, "GET", path, "", map[string]string{"Accept": "application/jsonl"})
			if code != 200 || len(body) != 0 {
				t.Fatalf("JSONL: %d %s", code, body)
			}
		})
	}
}

func TestBDPUnadvertisedBasis(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "1")
	ts := bdpCoreServer(t, newBDPMemStore(bdpSampleIssues()...))
	for _, prefix := range []string{"", BDPMountPath} {
		code, headers, doc := ts.bdpDo(t, "GET", prefix+"/", "")
		if code != 200 || doc["links"].(map[string]any)["changes"] != nil || strings.Contains(headers.Get("Link"), "changes") {
			t.Fatalf("discovery %s: %d %v %v", prefix, code, headers, doc)
		}
		code, _, caps := ts.bdpDo(t, "GET", prefix+"/sys/capabilities", "")
		basis := caps["body"].(map[string]any)["basis"].(map[string]any)
		if code != 200 || basis["operations"] == nil || basis["types"] == nil {
			t.Fatalf("missing discovery: %v", caps)
		}
		for _, tc := range []struct{ name, method, path string }{
			{"changes", "GET", "/-/changes"},
			{"revisions", "GET", "/sys/capabilities/-/revisions"},
			{"revisions", "GET", "/bd-1/-/revisions"},
			{"export", "GET", "/-/export"},
			{"import", "POST", "/-/import?dryRun=true"},
			{"import", "POST", "/-/import"},
		} {
			code, h, problem := ts.bdpDo(t, tc.method, prefix+tc.path, "")
			if _, ok := basis[tc.name]; ok || code != 501 || h.Get("Content-Type") != "application/problem+json" || problem["status"] != float64(501) || problem["code"] != "capability-not-supported" || problem["outcome"] != nil || problem["callId"] != nil {
				t.Errorf("%s%s: %d %v %v", prefix, tc.path, code, basis, problem)
			}
		}
		if code, _, problem := ts.bdpDo(t, "GET", prefix+"/sys/unknown", ""); code != 404 || problem["code"] != "resource-not-found" {
			t.Fatalf("unknown resource: %d %v", code, problem)
		}
	}
}

func TestBDPInvalidArgumentsBeforeUnsupportedKey(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	m := newBDPMemStore()
	ts := bdpCoreServer(t, m)
	for _, args := range []string{`{}`, `{"type":42}`, `{"scope":null,"type":"issue/task"}`, `{"type":"issue/task","unknown":true}`} {
		code, problem := ts.bdpPkgCallRaw(t, "core/create", `{"arguments":`+args+`,"idempotencyKey":"unsupported"}`)
		if code != 400 || problem["code"] != "invalid-parameter" || problem["callId"] != nil || problem["outcome"] != nil {
			t.Fatalf("%s: %d %v", args, code, problem)
		}
	}
	if len(m.creates) > 0 {
		t.Fatal("unbound call reached storage")
	}
}

func TestBDPCallFormats(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "1")
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	post := func(op, args, accept string) (int, string, []byte) {
		t.Helper()
		code, h, body := ts.bdpSend(t, "POST", "/sys/packages/"+op+"/-/call", `{"arguments":`+args+`}`, map[string]string{"Accept": accept})
		if !strings.Contains(h.Get("Vary"), "Accept") {
			t.Fatalf("missing Vary: Accept on %s: %d %.300s", op, code, body)
		}
		return code, h.Get("Content-Type"), body
	}
	for op, args := range map[string]string{
		"core/create": `{"type":"issue/task","body":{"title":"No effect"}}`,
		"core/update": `{"target":{"id":"bd-1"},"body":{"kind":"merge","value":{"title":"No effect"}}}`,
		"core/delete": `{"target":{"id":"bd-1"},"dryRun":false}`,
		"core/list":   `{}`,
	} {
		code, _, body := post(op, args, "application/jsonl")
		p := bdpJSON(t, body)
		if code != 406 || p["code"] != "not-acceptable" || p["callId"] != nil || p["outcome"] != nil {
			t.Fatalf("%s: %d %s", op, code, body)
		}
	}
	if len(m.creates)+len(m.updates)+len(m.deletes) != 0 {
		t.Fatal("unacceptable response format reached storage")
	}
	for _, tc := range []struct {
		args string
		n    int
	}{
		{`{"where":{"kind":"cond","condition":{"kind":"has","field":["body","priority"]}},"limit":2}`, 2},
		{`{"where":{"kind":"cond","condition":{"kind":"has","field":["body","never-present"]}}}`, 0},
	} {
		code, _, body := post("stdlib/query", tc.args, "*/*")
		if code != 200 {
			t.Fatal(string(body))
		}
		rows := bdpSuccessValue(t, code, bdpJSON(t, body)).([]any)
		code, typ, stream := post("stdlib/query", tc.args, "application/json;q=0.1, application/jsonl")
		lines := strings.Split(string(stream), "\n")
		if code != 200 || typ != "application/jsonl" || len(rows) != tc.n || len(lines) != tc.n+1 {
			t.Fatalf("%d %s %.300s", code, typ, stream)
		}
		for i, row := range rows {
			if !reflect.DeepEqual(row, bdpJSON(t, []byte(lines[i]))) {
				t.Fatalf("item %d differs", i)
			}
		}
		tail := bdpJSON(t, []byte(lines[tc.n]))
		if tail["callId"] == nil || !reflect.DeepEqual(tail["outcome"], map[string]any{"kind": "success", "value": nil}) {
			t.Fatal(tail)
		}
	}
}

func TestOSSTrackerInstallation(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	calls := 0
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
		OSSTrackerReads: map[string]func(context.Context) (any, error){
			"github/status": func(context.Context) (any, error) {
				calls++
				return map[string]any{"configured": false, "owner": "acme", "repo": "sample"}, nil
			},
			"github/repos": func(context.Context) (any, error) { calls++; return nil, fmt.Errorf("sentinel tracker failure") },
		},
	}))
	code, _, raw := ts.bdpSend(t, "GET", "/-/operations", "", nil)
	if code != 200 || !strings.Contains(string(raw), "synchronization/github/status") || strings.Contains(string(raw), "synchronization/ado/status") {
		t.Fatal("incorrect tracker discovery")
	}
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/actions/200/-/call", `{"arguments":{}}`, 404},
		{"/actions/201/-/call", `{"arguments":{"token":"invalid"}}`, 400},
		{"/actions/201/-/call", `{"arguments":{}}`, 200},
		{"/actions/206/-/call", `{"arguments":{}}`, 503},
	} {
		status, _, body := ts.bdpSend(t, "POST", tc.path, tc.body, nil)
		if status != tc.status || strings.Contains(string(body), "sentinel") {
			t.Fatalf("%s: status %d, want %d with sanitized output", tc.path, status, tc.status)
		}
	}
	if calls != 2 {
		t.Fatalf("unexpected tracker calls: %d", calls)
	}
}

func TestOSSProvenanceInstalledCall(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	var refs []string
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m, ProvenanceByRef: func(_ context.Context, ref string) ([]types.ProvenanceEvent, error) {
		refs = append(refs, ref)
		return nil, nil
	}}))
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/actions/42", `{"arguments":{"ref":"work/0003:branch@a"}}`, 200},
		{"/actions/42", `{"arguments":{"ref":null}}`, 400},
		{"/actions/42", `{"arguments":{}}`, 400},
		{"/sys/packages/beads-oss/provenance/byRef", `{"arguments":{"ref":"other"}}`, 404},
	} {
		code, _, raw := ts.bdpSend(t, "POST", tc.path+"/-/call", tc.body, nil)
		if code != tc.status {
			t.Fatalf("got %d want %d: %s", code, tc.status, raw)
		}
		if code == 200 && !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], map[string]any{"kind": "success", "value": []any{}}) {
			t.Fatalf("wrong empty result %s", raw)
		}
	}
	if !reflect.DeepEqual(refs, []string{"work/0003:branch@a"}) {
		t.Fatal(refs)
	}
}

func TestOSSDoltRemoteList(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	const allowed = "file:///srv/archive"
	for _, tc := range []struct {
		name, remote, approved string
		code                   int
	}{
		{"empty", "", "", 200},
		{"configured", allowed, allowed, 200},
		{"not allowed", allowed, "", 403},
		{"credentials", "https://user:password@example.invalid/repo", "https://user:password@example.invalid/repo", 403},
		{"query", "file:///srv/archive?secret=abc", "file:///srv/archive?secret=abc", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newBDPMemStore(bdpSampleIssues()...)
			ts := newTestServer(t, rolesConfig(Config{
				Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
				ProvenanceByRef:  func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
				OSSAllowedRemote: tc.approved,
				OSSRemoteList: func(context.Context) ([]storage.RemoteInfo, error) {
					if tc.remote == "" {
						return nil, nil
					}
					return []storage.RemoteInfo{{Name: "archive", URL: tc.remote}}, nil
				},
			}))
			code, _, raw := ts.bdpSend(t, "POST", "/actions/73/-/call", `{"arguments":{}}`, nil)
			if code != tc.code {
				t.Fatalf("got %d want %d: %s", code, tc.code, raw)
			}
			if code != 200 {
				if strings.Contains(string(raw), tc.remote) || strings.Contains(string(raw), "archive") {
					t.Fatal("disclosed remote")
				}
				return
			}
			want := []any{}
			if tc.remote != "" {
				want = append(want, map[string]any{"name": "archive", "url": allowed, "sql_url": allowed, "status": "ok"})
			}
			if !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], map[string]any{"kind": "success", "value": want}) {
				t.Fatalf("unexpected reply %s", raw)
			}
		})
	}
}

func TestOSSProvenanceLogInstalledCall(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	var calls [][2]string
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
		ProvenanceLog: func(_ context.Context, issue, kind string) ([]types.ProvenanceEvent, error) {
			calls = append(calls, [2]string{issue, kind})
			return nil, nil
		},
	}))
	for _, tc := range []struct {
		args   string
		status int
	}{
		{`{"issue":"abc","kind":"commit"}`, 200},
		{`{"issue":"bd-123"}`, 200},
		{`{"issue":"bd-123","kind":null}`, 400},
		{`{"kind":"commit"}`, 400},
	} {
		code, _, raw := ts.bdpSend(t, "POST", "/actions/43/-/call", `{"arguments":`+tc.args+"}", nil)
		if code != tc.status {
			t.Fatalf("%s: got %d, want %d: %s", tc.args, code, tc.status, raw)
		}
		if code == 200 && !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], map[string]any{"kind": "success", "value": []any{}}) {
			t.Fatal(string(raw))
		}
	}
	if !reflect.DeepEqual(calls, [][2]string{{"abc", "commit"}, {"bd-123", ""}}) {
		t.Fatal(calls)
	}
}

func TestOSSQueueInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	rows := bdpSampleIssues()[:3]
	rows[0].Status = types.StatusInProgress
	rows[1].Status = types.StatusClosed
	rows[1].CloseReason = "Dismissed: duplicate"
	for _, is := range rows {
		is.Labels = []string{"human"}
	}
	m := newBDPMemStore(rows...)
	var todoArgs []bool
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
		OSSTodos: func(_ context.Context, all bool) ([]*types.Issue, error) {
			todoArgs = append(todoArgs, all)
			if all {
				return []*types.Issue{rows[2]}, nil
			}
			return nil, nil
		},
	}))
	for _, tc := range []struct {
		path, args string
		status     int
	}{
		{"actions/44", `{"status":"open,closed"}`, 200},
		{"actions/44", `{"status":123}`, 400},
		{"actions/45", `{}`, 200},
		{"actions/45", `{"status":"closed"}`, 400},
		{"actions/46", `{}`, 200},
		{"actions/46", `{"all":true}`, 200},
		{"actions/46", `{"all":false}`, 200},
		{"actions/46", `{"all":"yes"}`, 400},
		{"sys/packages/beads-oss/human/list", `{}`, 404},
	} {
		code, _, raw := ts.bdpSend(t, "POST", "/"+tc.path+"/-/call", `{"arguments":`+tc.args+"}", nil)
		if code != tc.status {
			t.Fatalf("%s %s got %d, want %d: %s", tc.path, tc.args, code, tc.status, raw)
		}
		if code != 200 {
			continue
		}
		outcome := bdpJSON(t, raw)["outcome"].(map[string]any)
		if outcome["kind"] != "success" {
			t.Fatal(string(raw))
		}
		switch tc.path {
		case "actions/44":
			got := outcome["value"].([]any)
			if len(got) != 3 || got[0].(map[string]any)["id"] != "bd-3" {
				t.Fatal(string(raw))
			}
		case "actions/45":
			if !reflect.DeepEqual(outcome["value"], map[string]any{"total": float64(3), "pending": float64(1), "responded": float64(1), "dismissed": float64(1)}) {
				t.Fatal(string(raw))
			}
		case "actions/46":
			got := outcome["value"].([]any)
			if tc.args == `{"all":true}` {
				if len(got) != 1 || got[0].(map[string]any)["id"] != "bd-3" {
					t.Fatal(string(raw))
				}
			} else if len(got) != 0 {
				t.Fatal(string(raw))
			}
		}
	}
	if !reflect.DeepEqual(todoArgs, []bool{false, true, false}) {
		t.Fatal(todoArgs)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.lists) != 2 {
		t.Fatal(m.lists)
	}
	for i, req := range m.lists {
		if req.Status != []string{"open,closed", "all"}[i] || req.Limit == nil || *req.Limit != 0 || !req.IncludeAllTypes || !reflect.DeepEqual(req.Labels, []string{"human"}) {
			t.Fatalf("%+v", req)
		}
	}
}

func TestOSSDetailInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	rows := bdpSampleIssues()
	rows[0].Labels = []string{"plain", "state:value:more", "mode:active"}
	m := newBDPMemStore(rows...)
	detector := &roleCycleDetector{report: issueops.CycleReport{Cycles: []issueops.Cycle{{Members: []issueops.CycleMember{{ID: "bd-1"}, {ID: "bd-2"}}, Partial: true}}}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m, CycleDetector: detector,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
		OSSResolveIssue: func(_ context.Context, input string) (string, error) {
			if input != "1" {
				t.Error(input)
			}
			return "bd-1", nil
		},
		OSSBuiltinStatuses: []OSSStatusInfo{{Name: "open", Category: "active", Icon: "o", Description: "Open"}},
		CustomStatuses: func(context.Context) ([]types.CustomStatus, error) {
			return []types.CustomStatus{{Name: "review", Category: types.CategoryWIP}}, nil
		},
	}))
	for _, tc := range []struct{ id, args, want string }{
		{"47", `{}`, `{"clean":false,"cycles":[["bd-1","bd-2"]],"summary":{"cycle_count":1}}`},
		{"48", `{"issueId":"1"}`, `{"issue_id":"bd-1","states":{"mode":"active","state":"value:more"}}`},
		{"49", `{}`, `{"built_in_statuses":[{"name":"open","category":"active","icon":"o","description":"Open"}],"custom_statuses":[{"name":"review","category":"wip"}]}`},
	} {
		code, _, raw := ts.bdpSend(t, "POST", "/actions/"+tc.id+"/-/call", `{"arguments":`+tc.args+"}", nil)
		if code != 200 {
			t.Fatalf("%s %d: %s", tc.id, code, raw)
		}
		expected := map[string]any{"kind": "success", "value": bdpJSON(t, []byte(tc.want))}
		if !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], expected) {
			t.Fatal(string(raw))
		}
	}
}

func TestOSSWorkflowInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}

	m := newBDPMemStore(bdpSampleIssues()...)
	reads := &OSSWorkflowReads{
		SwarmList: func(context.Context) (any, error) { return map[string]any{"swarms": []string{}}, nil },
		SwarmStatus: func(_ context.Context, id string) (any, error) {
			if id != "bd-s" {
				t.Error("wrong swarm")
			}
			return json.RawMessage(`{"epic_id":"bd-e","epic_title":"Work","total_issues":0,"completed":[],"active":[],"ready":[],"blocked":[],"progress_percent":0,"active_count":0,"ready_count":0,"blocked_count":0}`), nil
		},
		SwarmValidate: func(_ context.Context, id string, v bool) (any, error) {
			if id != "bd-e" || !v {
				t.Error("wrong validate flags")
			}
			return json.RawMessage(`{"epic_id":"bd-e","epic_title":"Work","total_issues":0,"closed_issues":0,"ready_fronts":null,"max_parallelism":0,"estimated_sessions":0,"warnings":["Epic has no children"],"errors":null,"swarmable":false}`), nil
		},

		Slot: func(context.Context) (any, error) {
			return map[string]any{"id": "bd-merge-slot", "available": false, "error": "not found"}, nil
		},
		Gate: func(_ context.Context, id string) (any, error) {
			return map[string]any{"id": id, "title": "Gate", "status": "open"}, nil
		},
		Activity: func(_ context.Context, id string) (any, error) {
			return map[string]any{"molecule_id": id, "last_activity": "2026-01-01T00:00:00Z", "source": "molecule_updated"}, nil
		},
		Stale: func(_ context.Context, b, u, a bool) (any, error) {
			if !b || u || !a {
				t.Error("stale flags")
			}
			return map[string]any{"stale_molecules": []string{}, "total_count": 0, "blocking_count": 0}, nil
		},
		Wisps: func(_ context.Context, a bool, k string) (any, error) {
			if !a || k != "task" {
				t.Error("wisp flags")
			}
			return map[string]any{"wisps": []string{}, "count": 0}, nil
		},
	}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m, OSSWorkflow: reads,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
	}))
	for _, tc := range []struct{ id, args, want string }{

		{"55", `{}`, `{"swarms":[]}`},
		{"56", `{"epicOrSwarmId":"bd-s"}`, `{"epic_id":"bd-e","epic_title":"Work","total_issues":0,"completed":[],"active":[],"ready":[],"blocked":[],"progress_percent":0,"active_count":0,"ready_count":0,"blocked_count":0}`},
		{"57", `{"epicId":"bd-e","verbose":true}`, `{"epic_id":"bd-e","epic_title":"Work","total_issues":0,"closed_issues":0,"ready_fronts":null,"max_parallelism":0,"estimated_sessions":0,"warnings":["Epic has no children"],"errors":null,"swarmable":false}`},
		{"50", `{}`, `{"id":"bd-merge-slot","available":false,"error":"not found"}`},
		{"51", `{"gateId":"bd-4"}`, `{"id":"bd-4","title":"Gate","status":"open"}`},
		{"52", `{"moleculeId":"bd-1"}`, `{"molecule_id":"bd-1","last_activity":"2026-01-01T00:00:00Z","source":"molecule_updated"}`},
		{"53", `{"blocking":true,"all":true}`, `{"stale_molecules":[],"total_count":0,"blocking_count":0}`},
		{"54", `{"type":"task","all":true}`, `{"wisps":[],"count":0}`},
	} {
		code, _, raw := ts.bdpSend(t, "POST", "/actions/"+tc.id+"/-/call", `{"arguments":`+tc.args+"}", nil)
		if code != 200 {
			t.Fatalf("%s %d: %s", tc.id, code, raw)
		}
		expected := map[string]any{"kind": "success", "value": bdpJSON(t, []byte(tc.want))}
		if !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], expected) {
			t.Fatal(string(raw))
		}
	}
	code, _, _ := ts.bdpSend(t, "POST", "/actions/51/-/call", `{"arguments":{"gateId":" "}}`, nil)
	if code != 400 {
		t.Fatal(code)
	}
}

func TestOSSRecordInstalledCall(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	calls := 0
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
		ValidateProvenance: func(ev types.ProvenanceEvent) error {
			if ev.Source == "forbidden" {
				return fmt.Errorf("reserved producer")
			}
			return nil
		},
		ProvenanceRecord: func(_ context.Context, ev types.ProvenanceEvent) (ProvenanceReceipt, error) {
			calls++
			if ev.IssueID != "a" || ev.Kind != "commit" || ev.Source != "git" || ev.Ref == nil || *ev.Ref != "fix" || ev.RefKind == nil || *ev.RefKind != "branch" || ev.Actor == nil || *ev.Actor != "person" || ev.Payload == nil || *ev.Payload != "note" || ev.OccurredAt == nil || ev.OccurredAt.Hour() != 19 {
				t.Errorf("event %+v", ev)
			}
			return ProvenanceReceipt{ID: "event", IssueID: "bd-a", Kind: ev.Kind, Inserted: calls == 1}, nil
		},
	}))
	const path = "/actions/58/-/call"
	const valid = `{"arguments":{"issue":"a","kind":"commit","source":"git","ref":"fix","refKind":"branch","actor":"person","at":"2026-12-18T11:00:00-08:00","payload":"note"}}`
	for _, bad := range []string{
		strings.Replace(valid, `"commit"`, `"unknown"`, 1),
		strings.Replace(valid, `"branch"`, `"unknown"`, 1),
		strings.Replace(valid, `"git"`, `"forbidden"`, 1),
		strings.Replace(valid, `"arguments":`, `"idempotencyKey":"key","arguments":`, 1),
	} {
		code, _, raw := ts.bdpSend(t, "POST", path, bad, nil)
		if code < 400 || calls != 0 {
			t.Fatal(code, string(raw), calls)
		}
	}
	for i := 0; i < 2; i++ {
		code, _, raw := ts.bdpSend(t, "POST", path, valid, nil)
		want := map[string]any{"kind": "success", "value": map[string]any{"id": "event", "issue_id": "bd-a", "kind": "commit", "inserted": i == 0}}
		if code != 200 || calls != i+1 || !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], want) {
			t.Fatal(code, calls, string(raw))
		}
	}
}

func TestOSSVersionCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	calls := 0
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
		OSSInfo: func(_ context.Context, schema bool) (map[string]any, error) {
			if schema {
				t.Error("unexpected schema")
			}
			return map[string]any{"mode": "direct", "issue_count": 2}, nil
		},
		OSSVersionStatus: func(context.Context) (uow.VersionStatus, error) {
			return uow.VersionStatus{Branch: "main", Commit: "abc12345"}, nil
		},
		OSSDiff: func(_ context.Context, from, to string) ([]*storage.DiffEntry, error) {
			calls++
			if from != "feature/test" || to != "HEAD" {
				t.Errorf("unexpected refs %q %q", from, to)
			}
			return nil, nil
		},
	}))
	for _, tc := range []struct{ id, args, want string }{
		{"302", `{}`, `{"mode":"direct","issue_count":2}`},
		{"300", `{}`, `{"branch":"main","commit":"abc12345"}`},
		{"301", `{"fromRef":"feature/test","toRef":"HEAD"}`, `[]`},
		{"301", `{"fromRef":"main'","toRef":"HEAD"}`, ""},
		{"301", `{"fromRef":"main","toRef":""}`, ""},
		{"301", `{"fromRef":"main"}`, ""},
	} {
		code, _, raw := ts.bdpSend(t, "POST", "/actions/"+tc.id+"/-/call", `{"arguments":`+tc.args+"}", nil)
		if tc.want == "" {
			if code != 400 {
				t.Fatalf("%s: %d %s", tc.args, code, raw)
			}
			continue
		}
		expected := bdpJSON(t, []byte(`{"kind":"success","value":`+tc.want+"}"))
		if code != 200 || !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], expected) {
			t.Fatal(string(raw))
		}
	}
	if calls != 1 {
		t.Fatalf("diff called %d times", calls)
	}
	missing := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
	}))
	for _, tc := range []struct{ id, args string }{{"300", `{}`}, {"301", `{"fromRef":"main","toRef":"HEAD"}`}} {
		code, _, raw := missing.bdpSend(t, "POST", "/actions/"+tc.id+"/-/call", `{"arguments":`+tc.args+"}", nil)
		if code == 200 || !strings.Contains(string(raw), "capability-not-supported") {
			t.Fatalf("%d %s", code, raw)
		}
	}
}

func TestOSSFederationListPeers(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	const allowed = "file:///srv/archive"
	for _, tc := range []struct {
		name, remote, approved string
		code                   int
	}{
		{"empty", "", "", 200},
		{"configured", allowed, allowed, 200},
		{"not allowed", allowed, "", 403},
		{"credentials", "https://user:password@example.invalid/repo", "https://user:password@example.invalid/repo", 403},
		{"query", "file:///srv/archive?secret=abc", "file:///srv/archive?secret=abc", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newBDPMemStore(bdpSampleIssues()...)
			ts := newTestServer(t, rolesConfig(Config{
				Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
				ProvenanceByRef:  func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
				OSSAllowedRemote: tc.approved,
				OSSRemoteList: func(context.Context) ([]storage.RemoteInfo, error) {
					if tc.remote == "" {
						return nil, nil
					}
					return []storage.RemoteInfo{{Name: "archive", URL: tc.remote}}, nil
				},
			}))
			code, _, raw := ts.bdpSend(t, "POST", "/actions/303/-/call", `{"arguments":{}}`, nil)
			if code != tc.code {
				t.Fatalf("got %d want %d: %s", code, tc.code, raw)
			}
			if code != 200 {
				if strings.Contains(string(raw), tc.remote) || strings.Contains(string(raw), "archive") {
					t.Fatal("disclosed remote")
				}
				return
			}
			want := []any{}
			if tc.remote != "" {
				want = append(want, map[string]any{"Name": "archive", "URL": allowed})
			}
			if !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], map[string]any{"kind": "success", "value": want}) {
				t.Fatalf("unexpected reply %s", raw)
			}
		})
	}
}

func TestOSSGateMoleculeInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	lc := &roleLifecycle{closeResult: issueops.CloseResult{Issue: &types.Issue{ID: "bd-4", IssueType: types.TypeGate, Status: types.StatusClosed, CloseReason: "approved"}, Changed: true}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: lc, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
		OSSResolveIssue: func(_ context.Context, v string) (string, error) {
			if v != "1" {
				t.Error(v)
			}
			return "bd-1", nil
		},
		OSSMoleculeVariables: func(g *issueops.MoleculeGraph) []string {
			if g.Root.ID != "bd-1" {
				t.Error(g.Root)
			}
			return []string{"subject"}
		},
	}))
	for _, parallel := range []bool{true, false} {
		code, _, body := ts.bdpSend(t, "POST", "/actions/101/-/call", fmt.Sprintf(`{"arguments":{"moleculeId":"1","parallel":%t}}`, parallel), nil)
		value := bdpSuccessValue(t, code, bdpJSON(t, body)).(map[string]any)
		if (value["parallel"] != nil) != parallel || !reflect.DeepEqual(value["variables"], []any{"subject"}) || len(value["issues"].([]any)) != 1 {
			t.Fatal(value)
		}
	}
	const path = "/actions/100/-/call"
	const call = `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":{"gateId":"bd-4","reason":"approved"}}`
	for _, bad := range []string{strings.Replace(call, "bd-4", "bd-1", 1), `{"arguments":{"gateId":"bd-4"}}`} {
		code, _, body := ts.bdpSend(t, "POST", path, bad, nil)
		if code != 400 || len(lc.closeRequests()) != 0 {
			t.Fatal(code, string(body))
		}
	}
	code, _, body := ts.bdpSend(t, "POST", path, call, nil)
	if bdpSuccessValue(t, code, bdpJSON(t, body)) != nil {
		t.Fatal(string(body))
	}
	reqs := lc.closeRequests()
	if len(reqs) != 1 || reqs[0].IssueID != "bd-4" || reqs[0].ExpectedVersion == nil || reqs[0].Reason != "approved" || reqs[0].Actor != "pilot" {
		t.Fatal(reqs)
	}
}

func TestOSSConflictInspection(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	a, b, hidden, kind := "before", "after", "internal-content", "task"
	snap := uow.ConflictSnapshot{
		Tables: []storage.Conflict{{Field: "issues", Count: 1}},
		Rows: []storage.ConflictRow{{Table: "issues", Key: "bd-1", Fields: []storage.ConflictFieldValue{
			{Name: "issue_type", Base: &kind, Ours: &kind, Theirs: &kind},
			{Name: "title", Ours: &a, Theirs: &b},
			{Name: "metadata", Ours: &hidden, Theirs: &hidden},
		}}},
		Blockers: storage.MergeBlockers{Merging: true},
	}
	check := func(action, args string, status int, contains string) {
		t.Helper()
		ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
			ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
			OSSConflicts:    func(context.Context, bool) (uow.ConflictSnapshot, error) { return snap, nil },
		}))
		code, _, raw := ts.bdpSend(t, "POST", "/actions/"+action+"/-/call", `{"arguments":`+args+"}", nil)
		if code != status || strings.Contains(string(raw), hidden) || !strings.Contains(string(raw), contains) {
			t.Fatalf("%d %s", code, raw)
		}
	}
	check("304", `{}`, 200, "bd-1")
	check("305", `{"issueId":"bd-1","table":"issues"}`, 200, "before")
	check("305", `{"issueId":"bd-2"}`, 200, `"conflicts":0`)
	check("305", `{"allFields":true}`, 403, "forbidden")
	check("305", `{"table":"config"}`, 403, "forbidden")
	kind = "bdp"
	check("304", `{}`, 403, "forbidden")
	check("305", `{}`, 403, "forbidden")
	snap.Tables = []storage.Conflict{{Field: "config", Count: 1}}
	snap.Rows = nil
	check("304", `{}`, 403, "forbidden")
	check("305", `{}`, 403, "forbidden")
}

func TestOSSWorkflowLabelInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	calls := 0
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},

		OSSLabelPropagate: func(_ context.Context, id, label, actor string) ([]string, error) {
			calls++
			if id != "p" || label != "green" || actor != "pilot" {
				t.Error(id, label, actor)
			}
			return []string{"p.1", "p.2"}, nil
		},
		OSSLabelRename: func(_ context.Context, oldLabel, newLabel, actor string, dry bool) (any, error) {
			calls++
			if oldLabel != "old" || newLabel != "new" || actor != "pilot" {
				t.Error(oldLabel, newLabel, actor)
			}
			return map[string]any{"old_label": oldLabel, "new_label": newLabel, "dry_run": dry, "merged": 0}, nil
		},
	}))
	invoke := func(id, args string, want int) any {
		t.Helper()
		code, _, body := ts.bdpSend(t, "POST", "/actions/"+id+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+args+"}", nil)
		if code != want {
			t.Fatal(id, args, code, string(body))
		}
		if code == 200 {
			return bdpSuccessValue(t, code, bdpJSON(t, body))
		}
		return nil
	}

	invoke("102", `{"parentId":"p","label":" provides:token"}`, 400)
	invoke("103", `{"oldLabel":"provides:token","newLabel":"new"}`, 400)
	invoke("103", `{"oldLabel":"old","newLabel":" old "}`, 400)
	if calls != 0 {
		t.Fatal(calls)
	}
	values := invoke("102", `{"parentId":"p","label":" green "}`, 200).([]any)
	if len(values) != 2 || values[1].(map[string]any)["issue_id"] != "p.2" {
		t.Fatal(values)
	}
	for _, dry := range []bool{true, false} {
		value := invoke("103", fmt.Sprintf(`{"oldLabel":"old","newLabel":"new","dryRun":%t}`, dry), 200).(map[string]any)
		if value["dry_run"] != dry {
			t.Fatal(value)
		}
	}
	if calls != 3 {
		t.Fatal(calls)
	}

}

func TestOSSHumanAnswersInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	var calls [][]string
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},

		OSSAnswerHuman: func(_ context.Context, id, comment, reason, actor string) error {
			calls = append(calls, []string{id, comment, reason, actor})
			return nil
		},
	}))
	invoke := func(id, args string, want int) any {
		t.Helper()
		code, _, body := ts.bdpSend(t, "POST", "/actions/"+id+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+args+"}", nil)
		if code != want {
			t.Fatal(id, args, code, string(body))
		}
		if code == 200 {
			return bdpSuccessValue(t, code, bdpJSON(t, body))
		}
		return nil
	}

	invoke("105", `{"issueId":"id","response":" "}`, 400)
	invoke("104", `{"issueId":" "}`, 400)
	if len(calls) != 0 {
		t.Fatal(calls)
	}
	invoke("105", `{"issueId":"id","response":"yes"}`, 200)
	invoke("104", `{"issueId":"other","reason":"  done "}`, 200)
	invoke("104", `{"issueId":"last"}`, 200)
	want := [][]string{{"id", "Response: yes", "Responded", "pilot"}, {"other", "", "Dismissed: done", "pilot"}, {"last", "", "Dismissed", "pilot"}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatal(calls)
	}

}

func TestOSSTodoWritesInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	lc := &roleLifecycle{closeResult: issueops.CloseResult{Issue: &types.Issue{ID: "bd-1", Status: types.StatusClosed, CloseReason: "Completed"}, Changed: true}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: ossTodoLifecycle{m, lc}, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
	}))
	invoke := func(id, args string, want int) any {
		t.Helper()
		code, _, body := ts.bdpSend(t, "POST", "/actions/"+id+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+args+"}", nil)
		if code != want {
			t.Fatal(id, args, code, string(body))
		}
		if code == 200 {
			return bdpSuccessValue(t, code, bdpJSON(t, body))
		}
		return nil
	}

	invoke("106", `{"title":" "}`, 400)
	invoke("106", `{"title":"a","priority":5}`, 400)
	invoke("107", `{"ids":["bd-1"," "]}`, 400)
	if len(m.creates) != 0 || len(lc.closeRequests()) != 0 {
		t.Fatal("invalid input mutated storage")
	}
	created := invoke("106", `{"title":"new","description":"details","priority":0}`, 200).(map[string]any)
	if created["title"] != "new" || created["status"] != "open" || created["issue_type"] != "task" || created["assignee"] != "pilot" || created["description"] != "details" || m.creates[0].DefaultPriority {
		t.Fatal(created)
	}
	invoke("106", `{"title":"default"}`, 200)
	if !m.creates[1].DefaultPriority {
		t.Fatal("missing default")
	}
	result := invoke("107", `{"ids":["bd-missing","bd-1"]}`, 200).(map[string]any)
	rows := lc.closeRequests()
	if !reflect.DeepEqual(result["closed"], []any{"bd-1"}) || result["reason"] != "Completed" || len(rows) != 1 || rows[0].IssueID != "bd-1" || rows[0].Actor != "pilot" || rows[0].Reason != "Completed" || rows[0].ExpectedVersion == nil {
		t.Fatal(rows, result)
	}

}

type ossTodoLifecycle struct {
	*bdpMemStore
	closeRole *roleLifecycle
}

func (l ossTodoLifecycle) Close(ctx context.Context, req issueops.CloseRequest) (issueops.CloseResult, error) {
	return l.closeRole.Close(ctx, req)
}

func TestOSSReplacementInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	apply := &roleBatchApplier{result: issueops.ApplyBatchResult{Items: []issueops.ItemResult{{Kind: issueops.ItemClose, IssueID: "bd-1", Changed: true}, {Kind: issueops.ItemDepAdd, IssueID: "bd-1", DependsOnID: "bd-2", Changed: true}}}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},

		BatchApplier: apply,
		OSSResolveIssue: func(_ context.Context, v string) (string, error) {
			if v == "short" {
				return "bd-1", nil
			}
			return v, nil
		},
	}))
	invoke := func(id, args string, want int) any {
		t.Helper()
		code, _, body := ts.bdpSend(t, "POST", "/actions/"+id+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+args+"}", nil)
		if code != want {
			t.Fatal(id, args, code, string(body))
		}
		if code == 200 {
			return bdpSuccessValue(t, code, bdpJSON(t, body))
		}
		return nil
	}

	invoke("108", `{"id":"short","of":"bd-1"}`, 400)
	invoke("109", `{"id":" ","replacement":"bd-2"}`, 400)
	if len(apply.requests()) != 0 {
		t.Fatal("invalid mutation")
	}
	for _, tc := range []struct {
		action, args, src, dst string
		kind                   types.DependencyType
	}{
		{"108", `{"id":"short","of":"bd-2"}`, "duplicate", "canonical", types.DepDuplicates},
		{"109", `{"id":"bd-1","replacement":"bd-2"}`, "superseded", "replacement", types.DepSupersedes},
	} {
		value := invoke(tc.action, tc.args, 200)
		if !reflect.DeepEqual(value, map[string]any{tc.src: "bd-1", tc.dst: "bd-2", "status": "closed"}) {
			t.Fatal(value)
		}
		requests := apply.requests()
		req := requests[len(requests)-1]
		if req.Actor != "pilot" || len(req.Items) != 2 {
			t.Fatal(req)
		}
		closeItem, edge := req.Items[0].Close, req.Items[1].DepAdd
		if closeItem == nil || closeItem.Target.ID != "bd-1" || closeItem.Force || closeItem.ExpectedVersion == nil || edge == nil || edge.Source.ID != "bd-1" || edge.Target.ID != "bd-2" || edge.Type != tc.kind {
			t.Fatal(req)
		}
	}
	if len(apply.requests()) != 2 {
		t.Fatal(apply.requests())
	}

}

func TestOSSSlotWritesInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)

	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
		Settings: &roleSettings{value: "space-"},
	}))
	invoke := func(id, args string, want int) any {
		t.Helper()
		code, _, body := ts.bdpSend(t, "POST", "/actions/"+id+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+args+"}", nil)
		if code != want {
			t.Fatal(id, args, code, string(body))
		}
		if code == 200 {
			return bdpSuccessValue(t, code, bdpJSON(t, body))
		}
		return nil
	}

	for i := 0; i < 2; i++ {
		out := invoke("110", `{}`, 200).(map[string]any)
		if out["id"] != "space-merge-slot" || out["status"] != "open" {
			t.Fatal(out)
		}
	}
	if len(m.creates) != 1 || !reflect.DeepEqual(m.creates[0].Issue.Labels, []string{"gt:slot"}) {
		t.Fatal(m.creates)
	}
	a := invoke("111", `{}`, 200).(map[string]any)
	if a["acquired"] != true || a["holder"] != "pilot" {
		t.Fatal(a)
	}
	b := invoke("111", `{"holder":"other"}`, 200).(map[string]any)
	if b["acquired"] != false || b["holder"] != "pilot" {
		t.Fatal(b)
	}
	for i := 0; i < 2; i++ {
		wait := invoke("111", `{"holder":"other","wait":true}`, 200).(map[string]any)
		if wait["waiting"] != true || fmt.Sprint(wait["position"]) != "1" {
			t.Fatal(wait)
		}
	}
	invoke("112", `{"holder":"other"}`, 412)
	out := invoke("112", `{"holder":"pilot"}`, 200).(map[string]any)
	if out["released"] != true || len(m.updates) != 3 {
		t.Fatal(out, m.updates)
	}
	for _, req := range m.updates {
		if req.ExpectedVersion == nil || req.ExpectedStatus == nil || req.Actor != "pilot" {
			t.Fatal(req)
		}
	}
	row := m.get("space-merge-slot")
	if row.Status != types.StatusOpen || string(row.Metadata) != `{"waiters":["other"]}` {
		t.Fatal(row)
	}

}

func TestOSSShipInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	m = newBDPMemStore(&types.Issue{ID: "bd-1", Title: "Exporter", Status: types.StatusOpen, IssueType: types.TypeTask, Labels: []string{"export:ready"}})
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},
	}))
	invoke := func(id, args string, want int) any {
		t.Helper()
		code, _, body := ts.bdpSend(t, "POST", "/actions/"+id+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+args+"}", nil)
		if code != want {
			t.Fatal(id, args, code, string(body))
		}
		if code == 200 {
			return bdpSuccessValue(t, code, bdpJSON(t, body))
		}
		return nil
	}

	invoke("113", `{"capability":"a,b"}`, 400)
	invoke("113", `{"capability":"missing","force":true}`, 412)
	invoke("113", `{"capability":"ready"}`, 412)
	if got := invoke("113", `{"capability":"ready","force":true,"dryRun":true}`, 200).(map[string]any); got["would_add"] != "provides:ready" || got["status"] != "dry_run" {
		t.Fatal(got)
	}
	if len(m.updates) != 0 {
		t.Fatal(m.updates)
	}
	result := invoke("113", `{"capability":"ready","force":true}`, 200).(map[string]any)
	if result["label"] != "provides:ready" || result["status"] != "shipped" || len(m.updates) != 1 {
		t.Fatal(result)
	}
	req := m.updates[0]
	if req.ExpectedVersion == nil || req.ExpectedStatus == nil || req.Actor != "pilot" || req.IssueID != "bd-1" || !reflect.DeepEqual(req.Patch.Labels.Add, []string{"provides:ready"}) {
		t.Fatal(req)
	}
	if !reflect.DeepEqual(m.lists[0].Labels, []string{"export:missing"}) || !m.lists[0].IncludeAllTypes || m.lists[0].Status != "all" {
		t.Fatal(m.lists)
	}

}

func TestOSSRepoList(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	for _, denied := range []bool{false, true} {
		m := newBDPMemStore(bdpSampleIssues()...)
		ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
			ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
			OSSRepoList: func() (string, []string, error) {
				if denied {
					return "", nil, fmt.Errorf("private location")
				}
				return ".", []string{"archive"}, nil
			},
		}))
		code, _, raw := ts.bdpSend(t, "POST", "/actions/306/-/call", `{"arguments":{}}`, nil)
		if denied {
			if code != 403 || strings.Contains(string(raw), "private location") {
				t.Fatalf("%d %s", code, raw)
			}
			continue
		}
		expected := bdpJSON(t, []byte(`{"kind":"success","value":{"primary":".","additional":["archive"]}}`))
		if code != 200 || !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], expected) {
			t.Fatal(string(raw))
		}
	}
}

func TestOSSOptionalWorkspaceReads(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	for _, enabled := range []bool{false, true} {
		m := newBDPMemStore(bdpSampleIssues()...)
		cfg := Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
			ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil }}
		if enabled {
			cfg.OSSBackupStatus = func(context.Context) (any, error) {
				return map[string]any{"backup": nil, "dolt": map[string]any{"configured": false}, "size_cap": map[string]any{"enabled": false}}, nil
			}
		}
		ts := newTestServer(t, rolesConfig(cfg))
		status, _, raw := ts.bdpSend(t, "GET", "/-/operations", "", nil)
		if status != 200 || strings.Contains(string(raw), "actions/306") || strings.Contains(string(raw), "actions/307") != enabled {
			t.Fatalf("unexpected workspace operation discovery (enabled=%v)", enabled)
		}
		code, _, raw := ts.bdpSend(t, "POST", "/actions/307/-/call", `{"arguments":{}}`, nil)
		if !enabled {
			if code == 200 {
				t.Fatal("disabled status was callable")
			}
			continue
		}
		expected := bdpJSON(t, []byte(`{"kind":"success","value":{"backup":null,"dolt":{"configured":false},"size_cap":{"enabled":false}}}`))
		if code != 200 || !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], expected) {
			t.Fatalf("%d %s", code, raw)
		}
	}
}

func TestOSSPublicConfig(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
		OSSConfigShow:   true, Settings: &roleSettings{settings: map[string]string{
			"issue_prefix": "demo", "types.custom": "buglet,review", "kv.memory.item": "withheld", "dolt_data_dir": "/withheld", "sample.token": "withheld", "status.custom": "https://withheld.invalid", "x-plugin": "withheld",
		}},
	}))
	for _, tc := range []struct{ source, want string }{
		{"database", `[{"key":"issue_prefix","source":"database","value":"demo"},{"key":"types.custom","source":"database","value":"buglet,review"}]`},
		{"env", `[]`},
	} {
		code, _, raw := ts.bdpSend(t, "POST", "/actions/308/-/call", `{"arguments":{"source":"`+tc.source+`"}}`, nil)
		expected := bdpJSON(t, []byte(`{"kind":"success","value":`+tc.want+"}"))
		if code != 200 || !reflect.DeepEqual(bdpJSON(t, raw)["outcome"], expected) {
			t.Fatalf("%d %s", code, raw)
		}
	}
}

func TestOSSSwarmCreateInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	apply := &roleBatchApplier{result: issueops.ApplyBatchResult{Keys: map[string]string{"wrapper": "bd-e", "swarm": "bd-s"}}}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
			t.Error("wrong reader")
			return nil, nil
		},

		BatchApplier:    apply,
		OSSResolveIssue: func(_ context.Context, id string) (string, error) { return id, nil },
		OSSWorkflow: &OSSWorkflowReads{SwarmPlan: func(_ context.Context, id string, force bool) (*OSSSwarmPlan, error) {
			if !force {
				return &OSSSwarmPlan{Refusal: "exists"}, nil
			}
			epic := &types.Issue{ID: "bd-e", Title: "Wrapper", IssueType: types.TypeEpic, Status: types.StatusOpen}
			analysis := map[string]any{"epic_id": "bd-e", "epic_title": "Wrapper", "total_issues": 1, "closed_issues": 0, "ready_fronts": nil, "max_parallelism": 1, "estimated_sessions": 1, "warnings": nil, "errors": nil, "swarmable": true}
			return &OSSSwarmPlan{Source: m.get(id), Epic: epic, Analysis: analysis}, nil
		}},
	}))
	invoke := func(id, args string, want int) any {
		t.Helper()
		code, _, body := ts.bdpSend(t, "POST", "/actions/"+id+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+args+"}", nil)
		if code != want {
			t.Fatal(id, args, code, string(body))
		}
		if code == 200 {
			return bdpSuccessValue(t, code, bdpJSON(t, body))
		}
		return nil
	}

	invoke("114", `{"epicId":" "}`, 400)
	invoke("114", `{"epicId":"bd-1"}`, 412)
	if len(apply.requests()) != 0 {
		t.Fatal("refusal wrote rows")
	}
	result := invoke("114", `{"epicId":"bd-1","coordinator":"coord","force":true}`, 200).(map[string]any)
	if result["swarm_id"] != "bd-s" || result["epic_id"] != "bd-e" || result["coordinator"] != "coord" {
		t.Fatal(result)
	}
	rows := apply.requests()
	if len(rows) != 1 || rows[0].Actor != "pilot" || len(rows[0].Items) != 5 {
		t.Fatal(rows)
	}
	items := rows[0].Items
	if items[0].Update.ExpectedVersion == nil || items[0].Update.Target.ID != "bd-1" || items[1].Create.Issue.ID != "bd-e" || items[2].DepAdd.Source.ID != "bd-1" || items[2].DepAdd.Target.Key != "wrapper" || items[2].DepAdd.Type != types.DepParentChild {
		t.Fatal(items)
	}
	swarm := items[3].Create.Issue
	if swarm.MolType != types.MolTypeSwarm || swarm.Assignee != "coord" || swarm.CreatedBy != "pilot" || items[4].DepAdd.Source.Key != "swarm" || items[4].DepAdd.Target.Key != "wrapper" || items[4].DepAdd.Type != types.DepRelatesTo {
		t.Fatal(items)
	}

}

func TestOSSSetManyInstalled(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	var applied [][]config.PublicSetting
	cfg := Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil }}
	disabled := newTestServer(t, rolesConfig(cfg))
	const call = "/actions/309/-/call"
	const prefix = `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":{"pairs":`
	const valid = prefix + `["types.custom=pilot","status.custom=triage"]}}`
	if code, _, _ := disabled.bdpSend(t, "POST", call, valid, nil); code != 404 {
		t.Fatalf("disabled %d", code)
	}
	cfg.OSSSetPublicConfig = func(_ context.Context, actor string, rows []config.PublicSetting) error {
		if actor == "" {
			t.Fatal("empty principal")
		}
		applied = append(applied, rows)
		return nil
	}
	ts := newTestServer(t, rolesConfig(cfg))
	for _, other := range []string{"jira.token=sensitive", "plugin.unknown=sensitive", "issue_prefix=changed", "versioned-history.enabled=false", "types.custom=again", "status.custom=BDP", "status.custom=open", "status.custom=0invalid", "status.custom=bad/name", "status.custom=one,One", "status.custom="} {
		code, _, body := ts.bdpSend(t, "POST", call, prefix+`["types.custom=pilot","`+other+`"]}}`, nil)
		if code != 400 || strings.Contains(string(body), "sensitive") {
			t.Fatalf("refusal %d %s", code, body)
		}
	}
	if code, _, _ := ts.bdpSend(t, "POST", call, `{"arguments":{"pairs":["types.custom=pilot"]}}`, nil); code != 400 || len(applied) > 0 {
		t.Fatalf("missing actor %d writes %d", code, len(applied))
	}
	code, _, body := ts.bdpSend(t, "POST", call, valid, nil)
	if code != 200 || len(applied) != 1 || len(applied[0]) != 2 || applied[0][0].Key != "types.custom" || applied[0][1].Value != "triage" {
		t.Fatalf("batch %d %s", code, body)
	}
	got, _ := json.Marshal(bdpSuccessValue(t, code, bdpJSON(t, body)))
	if string(got) != `[{"key":"types.custom","location":"database","value":"pilot"},{"key":"status.custom","location":"database","value":"triage"}]` {
		t.Fatal(string(got))
	}
}

func TestOSSBranchInstalled(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	cfg := Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil }}
	disabled := newTestServer(t, rolesConfig(cfg))
	const call = "/actions/310/-/call"
	const prefix = `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`
	if code, _, _ := disabled.bdpSend(t, "POST", call, prefix+`{}}`, nil); code != 404 {
		t.Fatalf("disabled %d", code)
	}
	current := "main"
	names := []string{"main"}
	writes := 0
	frozen := false
	cfg.OSSWriteFrozen = func() bool { return frozen }
	cfg.OSSBranchPolicy = []string{"main", "review"}
	cfg.OSSBranchState = func(context.Context) (string, []string, error) { return current, names, nil }
	cfg.OSSBranchCreate = func(_ context.Context, name string) error { writes++; names = append(names, name); return nil }
	ts := newTestServer(t, rolesConfig(cfg))
	invoke := func(args string, want int) string {
		t.Helper()
		code, _, body := ts.bdpSend(t, "POST", call, prefix+args+"}", nil)
		if code != want || strings.Contains(string(body), "private-branch") {
			t.Fatalf("branch %d %s", code, body)
		}
		if code == 200 {
			v, _ := json.Marshal(bdpSuccessValue(t, code, bdpJSON(t, body)))
			return string(v)
		}
		return ""
	}
	if code, _, _ := ts.bdpSend(t, "POST", call, `{"arguments":{"name":"review"}}`, nil); code != 400 {
		t.Fatal(code)
	}
	frozen = true
	invoke(`{"name":"review"}`, 403)
	if writes != 0 {
		t.Fatal("wrote while frozen")
	}
	frozen = false
	invoke(`{"name":"-D"}`, 403)
	invoke(`{"name":"main"}`, 403)
	invoke(`{"name":"other"}`, 403)
	invoke(`{"name":""}`, 400)
	current = "review"
	invoke(`{"name":"review"}`, 403)
	current = "main"
	names = append(names, "private-branch")
	invoke(`{}`, 403)
	invoke(`{"name":"review"}`, 403)
	names = names[:1]
	if got := invoke(`{}`, 200); got != `{"branches":["main"],"current":"main"}` || writes != 0 {
		t.Fatal(got, writes)
	}
	if got := invoke(`{"name":"review"}`, 200); got != `{"created":"review"}` {
		t.Fatal(got)
	}
	invoke(`{"name":"review"}`, 412)
	if got := invoke(`{}`, 200); got != `{"branches":["main","review"],"current":"main"}` || writes != 1 {
		t.Fatal(got, writes)
	}
}

// This checks routing, including conditional installation. Service effect tests
// use actual implementations separately.
func TestOSSCompleteInstallation(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	s := &Server{}
	cfg := &s.cfg
	cfg.OSSBranchPolicy = []string{"main", "next"}
	cfg.OSSBranchState = func(context.Context) (string, []string, error) { panic("unexpected branch read") }
	cfg.OSSBranchCreate = func(context.Context, string) error { panic("unexpected branch write") }
	cfg.OSSRepoList = func() (string, []string, error) { panic("unexpected repo read") }
	cfg.OSSBackupStatus = func(context.Context) (any, error) { panic("unexpected backup read") }
	cfg.OSSSetPublicConfig = func(context.Context, string, []config.PublicSetting) error { panic("unexpected config write") }
	cfg.OSSConfigShow = true
	cfg.OSSTrackerReads = map[string]func(context.Context) (any, error){}
	cfg.OSSTrackerWrites = map[string]func(context.Context, map[string]json.RawMessage, string) (any, error){}
	cfg.OSSMaintenance = map[string]func(context.Context, map[string]json.RawMessage, string) (any, error){}
	cfg.OSSWorkflowOps = map[string]OSSWorkflowOp{}
	cfg.OSSAdministration = map[string]OSSAdministrationCall{}
	unused := func(context.Context, map[string]json.RawMessage, string) (any, error) { panic("unexpected call") }
	var paths []string
	for _, op := range bdpCatalog().Ops() {
		member, ok := strings.CutPrefix(op.Path, "beads-oss/")
		if !ok {
			continue
		}
		paths = append(paths, op.Path)
		_, admin := s.ossAdministrationInstalled(op.Path)
		switch {
		case admin:
			cfg.OSSAdministration[op.Path] = func(context.Context, OSSAdministrationArgs) (any, error) { panic("unexpected admin call") }
		case s.isOSSWorkflowOp(op.Path):
			cfg.OSSWorkflowOps[member] = func(context.Context, string, json.RawMessage) (any, error) { panic("unexpected workflow call") }
		case maintenanceMember(op.Path):
			cfg.OSSMaintenance[member] = unused
		case strings.HasPrefix(member, "synchronization/"):
			key := strings.TrimPrefix(member, "synchronization/")
			if op.Safe {
				cfg.OSSTrackerReads[key] = func(context.Context) (any, error) { panic("unexpected read") }
			} else {
				cfg.OSSTrackerWrites[key] = unused
			}
		}
	}
	if len(paths) != 119 || len(cfg.OSSTrackerWrites) != 20 || len(cfg.OSSWorkflowOps) != 11 || len(cfg.OSSMaintenance) != 15 || len(cfg.OSSAdministration) != 19 {
		t.Fatalf("paths=%d tracker=%d workflow=%d maintenance=%d admin=%d", len(paths), len(cfg.OSSTrackerWrites), len(cfg.OSSWorkflowOps), len(cfg.OSSMaintenance), len(cfg.OSSAdministration))
	}
	ops := s.bdpPackageOps()
	for _, path := range paths {
		if !s.ossTrackerInstalled(path) || ops[path] == nil {
			t.Errorf("no handler for %s", path)
		}
	}
}
