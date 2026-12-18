package httpapi

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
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
			call := "/sys/packages/core/" + kind + "/-/call"
			code, _, reply := ts.bdpSend(t, "POST", call, `{"arguments":{}}`, nil)
			var answer struct {
				CallID  string
				Outcome struct {
					Kind  string
					Value []map[string]any
				}
			}
			if code != 200 || json.Unmarshal(reply, &answer) != nil || answer.CallID == "" || answer.Outcome.Kind != "success" || !reflect.DeepEqual(answer.Outcome.Value, rows) {
				t.Fatalf("discovery call differs from GET: %d %s", code, reply)
			}
			if code, _, _ := ts.bdpSend(t, "POST", call, `{"arguments":{"scope":null}}`, nil); code != 400 {
				t.Fatalf("scope: %d", code)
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
			code, _, body = ts.bdpSend(t, "POST", "/sys/packages/core/"+kind+"/-/call", `{"arguments":{}}`, nil)
			var reply struct {
				Outcome struct {
					Kind  string
					Value json.RawMessage
				}
			}
			if code != 200 || json.Unmarshal(body, &reply) != nil || reply.Outcome.Kind != "success" || string(reply.Outcome.Value) != "[]" {
				t.Fatalf("Call: %d %s", code, body)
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
		"core/list":   `{}`, "core/types": `{}`, "core/operations": `{}`,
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
