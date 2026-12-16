package httpapi

import (
	"net/http"
	"reflect"
	"testing"
)

func TestBDPCoreWriteCalls(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	m := newBDPMemStore()
	ts := bdpCoreServer(t, m)
	call := func(verb, key, args string, want int) map[string]any {
		t.Helper()
		status, reply := ts.bdpPkgCallRaw(t, "core/"+verb, `{"idempotencyKey":"`+key+`","arguments":`+args+`}`)
		if status != want {
			t.Fatalf("%s: got %d want %d: %v", key, status, want, reply)
		}
		outcome, ok := reply["outcome"].(map[string]any)
		if want == http.StatusOK && (!ok || outcome["kind"] != "success") {
			t.Fatalf("%s: %v", key, reply)
		}
		return reply
	}
	value := func(reply map[string]any) map[string]any {
		t.Helper()
		outcome, _ := reply["outcome"].(map[string]any)
		v, ok := outcome["value"].(map[string]any)
		if !ok {
			t.Fatalf("missing result: %v", reply)
		}
		return v
	}
	const create = `{"type":"issue/task","requestedId":{"kind":"exact","value":"bd-1"},"body":{"title":"Initial"}}`
	before := call("create", "new", create, http.StatusOK)
	if v := value(before); v["type"] != "issue/task" || m.get("bd-1").Title != "Initial" {
		t.Fatalf("wrong create: %v", v)
	}
	const target = `"target":{"id":"bd-1"}`
	const guard = `"precondition":[{"kind":"compare","field":["body","title"],"op":"eq","value":"Initial"}]`
	edit := `{` + target + `,` + guard + `,"body":{"kind":"merge","value":{"title":"Edited"}}}`
	updated := value(call("update", "edit", edit, http.StatusOK))
	body, _ := updated["body"].(map[string]any)
	if body["title"] != "Edited" || body["status"] != "open" || body["priority"] != float64(2) {
		t.Fatalf("wrong post-state: %v", updated)
	}
	if replay := call("create", "new", create, http.StatusOK); !reflect.DeepEqual(before, replay) || len(m.creates) != 1 {
		t.Fatalf("create not replayed: %v", replay)
	}
	call("update", "loser", edit, http.StatusPreconditionFailed)
	call("update", "invalid", `{`+target+`,"body":{"kind":"merge","value":{"title":"lost"}},"metadata":{"kind":"jsonpatch","operations":[{"op":"remove","path":"/missing"}]}}`, http.StatusBadRequest)
	if len(m.updates) != 1 || m.get("bd-1").Title != "Edited" || m.updates[0].ExpectedVersion == nil {
		t.Fatal("guard or invalid second edit bypassed")
	}
	call("update", "patch", `{`+target+`,"body":{"kind":"jsonpatch","operations":[{"op":"add","path":"/title","value":"Final"}]}}`, http.StatusOK)
	if m.get("bd-1").Title != "Final" {
		t.Fatal("relative patch did not persist")
	}
	preview := value(call("delete", "preview", `{`+target+`,"dryRun":true}`, http.StatusOK))
	if preview["dryRun"] != true || preview["cascadeRequired"] != false || m.get("bd-1") == nil {
		t.Fatalf("bad preview %v", preview)
	}
	call("delete", "stale", `{`+target+`,`+guard+`}`, http.StatusPreconditionFailed)
	if m.get("bd-1") == nil || len(m.deletes) != 1 {
		t.Fatal("stale delete mutated state")
	}
	applied := value(call("delete", "commit", `{`+target+`,"cascade":true,"dryRun":false}`, http.StatusOK))
	if applied["dryRun"] != false || m.get("bd-1") != nil || !reflect.DeepEqual(applied["affected"], []any{map[string]any{"id": "bd-1"}}) {
		t.Fatalf("bad delete %v", applied)
	}
	if req := m.deletes[1]; req.ExpectedVersion == nil || req.Cascade || req.Force {
		t.Fatalf("unsafe issue delete: %+v", req)
	}
	call("delete", "gone", `{`+target+`}`, http.StatusNotFound)
	call("update", "upsert", `{`+target+`,"type":"issue/task","upsert":true,"body":{"kind":"replace","value":{"title":"Fresh"}}}`, http.StatusOK)
	if len(m.creates) != 2 || m.get("bd-1").Title != "Fresh" {
		t.Fatal("upsert did not take the create path")
	}
}

func TestBDPCoreWriteOwners(t *testing.T) {
	label := func(owner string) bdpCoreHandler {
		return func(*Server, *http.Request, bdpCoreMutation) (any, error) { return owner, nil }
	}
	owners := bdpCoreOwners{
		"issue/issue": {"create": label("base"), "update": label("base"), "delete": label("base")},
		"issue/task":  {"update": label("task")},
		"issue/bug":   {"delete": nil},
	}
	for verb, want := range map[string]string{"create": "base", "update": "task", "delete": "base"} {
		h, err := owners.selectHandler("issue/task", verb)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := h(nil, nil, bdpCoreMutation{}); err != nil || got != want {
			t.Fatalf("%s: %v %v", verb, got, err)
		}
	}
	if _, err := owners.selectHandler("issue/bug", "delete"); err == nil {
		t.Fatal("missing override fell back to base")
	}
}

func TestBDPCoreWriteRefusals(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := bdpCoreServer(t, m)
	for name, tc := range map[string]struct{ verb, args string }{
		"foreign":       {"delete", `{"target":{"scope":"https://elsewhere.test/","id":"bd-1"}}`},
		"pinned":        {"delete", `{"target":{"id":"bd-1","rev":"v1"}}`},
		"unversioned":   {"update", `{"target":{"id":"bd-1"},"ifRevision":"r1"}`},
		"computed":      {"update", `{"target":{"id":"bd-1"},"body":{"kind":"merge","value":{"isBlocked":true}}}`},
		"null-type":     {"update", `{"target":{"id":"bd-1"},"type":null}`},
		"no-type":       {"update", `{"target":{"id":"bd-missing"},"upsert":true,"body":{"kind":"merge","value":{"title":"new"}}}`},
		"patch-missing": {"update", `{"target":{"id":"bd-missing"},"upsert":true,"type":"issue/task","body":{"kind":"jsonpatch","operations":[{"op":"add","path":"/title","value":"new"}]}}`},
		"non-issue":     {"create", `{"type":"other/task","body":{"title":"new"}}`},
		"scalar":        {"create", `{"type":"issue/task","body":"wrong"}`},
	} {
		status, reply := ts.bdpPkgCallRaw(t, "core/"+tc.verb, `{"idempotencyKey":"`+name+`","arguments":`+tc.args+`}`)
		if status != http.StatusBadRequest {
			t.Errorf("%s got %d: %v", name, status, reply)
		}
	}
	if len(m.creates)+len(m.updates)+len(m.deletes) != 0 {
		t.Fatal("provider wrote after refusal")
	}
}
