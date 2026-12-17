package httpapi

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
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
	status, reply = ts.bdpPkgCall(t, "core/list", "where", `[{"kind":"is-type","type":{"type":"capabilities","authority":{"scope":"uri","id":"https://pkg.gastownhall.dev/core","rev":"71e0cc743517af5233f83bbafad309e82c92ad11"}}}]`)
	rows = bdpSuccessValue(t, status, reply).([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"].(map[string]any)["id"] != "sys/capabilities" {
		t.Fatalf("capabilities missing: %.500v", rows)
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
	for _, args := range [][]string{nil, {"limit", "0"}, {"limit", "1001"}, {"limit", "-1"}, {"select", `{"expand":["links"]}`}} {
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
