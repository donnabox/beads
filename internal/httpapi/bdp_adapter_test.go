//go:build cgo

package httpapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/testutil"
)

func TestEmbeddedGenericHTTP(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	ctx := t.Context()
	db, err := embeddeddolt.Open(ctx, filepath.Join(t.TempDir(), ".beads"), "bd", "main")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SetConfig(ctx, "issue_prefix", "bd"); err != nil {
		t.Fatal(err)
	}
	typ := bdpbead.TypeRef{Authority: "urn:example:work", Type: "review/Card"}
	parent := bdpbead.TypeRef{Authority: "urn:example:parent", Type: "Document"}
	note := bdpbead.TypeRef{Authority: typ.Authority, Type: "Note"}
	reg, err := bdpbead.Compile([]bdpbead.Definition{{TypeRef: note, Closure: "fixture", Validate: func(bdpbead.Object) error { return nil }}, {TypeRef: parent, Closure: "base", Abstract: true}, {TypeRef: typ, Parent: parent, Closure: "fixture", Fields: []bdpbead.Field{{Name: "text", Text: true, Stored: true, Body: true}}, Validate: func(bdpbead.Object) error { return nil }}})
	if err != nil {
		t.Fatal(err)
	}
	reg, err = reg.Bind(map[string]bdpbead.TypeRef{"actions/42": typ, "/sys/packages/docs/review/Card": typ, "parents/8": parent, "notes/1": note}, map[string]string{"docs": typ.Authority})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := bdpbead.Open(ctx, db, reg, true)
	if err != nil {
		t.Fatal(err)
	}
	b := bdpbead.Bead{ID: "policy/build", TypeRef: typ, Body: bdpbead.Object{"text": json.RawMessage(`"hello"`), "n": json.RawMessage("9007199254740993")}, Metadata: bdpbead.Object{"public": json.RawMessage("true")}}
	if err := ws.Create(ctx, "bd-private", "tester", b); err != nil {
		t.Fatal(err)
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, GenericReads: ws, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m}))
	for _, path := range []string{"/policy/build", "/-/list"} {
		status, _, raw := ts.bdpSend(t, "GET", path, "", nil)
		if status != 200 || strings.Contains(string(raw), "bd-private") || strings.Contains(string(raw), "$bdp") {
			t.Fatalf("%s %d %.400s", path, status, raw)
		}
		for _, want := range []string{"policy/build", "review/Card", "urn:example:work", "9007199254740993", "hello", `"public":true`} {
			if !strings.Contains(string(raw), want) {
				t.Fatalf("%s missing %s %.500s", path, want, raw)
			}
		}
	}
	status, headers, markdown := ts.bdpSend(t, "GET", "/policy/build", "", map[string]string{"Accept": "text/markdown"})
	if status != 200 || string(markdown) != "---\n{\"n\":9007199254740993}\n---\nhello" || !strings.HasPrefix(headers.Get("Content-Type"), "text/markdown") {
		t.Fatalf("Markdown: %d %s", status, markdown)
	}
	etag := headers.Get("ETag")
	if etag == "" {
		t.Fatal("no Markdown validator")
	}
	for _, tc := range []struct {
		accept string
		want   int
	}{{"text/markdown", 304}, {"application/json", 200}, {"text/html", 406}} {
		code, _, _ := ts.bdpSend(t, "GET", "/policy/build", "", map[string]string{"Accept": tc.accept, "If-None-Match": etag})
		if code != tc.want {
			t.Fatalf("%s returned %d", tc.accept, code)
		}
	}
	if code, _, out := ts.bdpSend(t, "GET", "/policy/build?select=%7B%22omit%22%3A%5B%22%2Fbody%2Ftext%22%5D%7D", "", map[string]string{"Accept": "text/markdown"}); code != 200 || strings.Contains(string(out), "hello") {
		t.Fatalf("selector leaked body: %d %s", code, out)
	}
	for path, want := range map[string]int{"/bd-private": 404, "/bd-2": 404, "/policy%2Fbuild": 404, "/policy/build?revision=old": 400} {
		if status, _, raw := ts.bdpSend(t, "GET", path, "", nil); status != want {
			t.Fatalf("%s %d %.300s", path, status, raw)
		}
	}
	status, reply := ts.bdpPkgCall(t, "core/list", "where", `[{"kind":"has","field":["body","text"]}]`)
	rows := bdpSuccessValue(t, status, reply).([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"].(map[string]any)["id"] != b.ID {
		t.Fatal(rows)
	}
	if status, reply := ts.bdpPkgCall(t, "core/delete", "target", `{"id":"bd-private"}`); status != 501 {
		t.Fatalf("delete %d %v", status, reply)
	}

	writable := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, GenericReads: ws, GenericWrites: true, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m}))
	call := func(verb, args string, want int) {
		t.Helper()
		status, reply := writable.bdpPkgCallRaw(t, "core/"+verb, `{"arguments":`+args+`}`)
		if status != want {
			t.Fatalf("%s got %d expected %d %v", verb, status, want, reply)
		}
		if want == 200 {
			bdpSuccessValue(t, status, reply)
		}
	}
	const create = `{"type":"review/Card","requestedId":{"kind":"exact","value":"policy/ship"},"body":{"text":"draft"},"metadata":{"public":true}}`
	// Wrong case, informal authority, lossy legacy references and a
	// supplied authority with only a suffix must all fail without writing.
	for _, bad := range []string{`"authority":"urn:example:WORK","type":"review/Card"`, `"authority":"urn:example:work","type":"Card"`, `"authority":null,"type":"review/Card"`, `"authority":{"scope":"uri","id":"urn:example:work","rev":"v1"},"type":"review/Card"`, `"type":"docs/Card"`} {
		call("create", strings.Replace(create, `"type":"review/Card"`, bad, 1), 400)
	}
	call("create", strings.Replace(create, `"type":`, `"authority":"urn:example:work","type":`, 1), 200)
	call("update", `{"target":{"id":"policy/ship"},"authority":"urn:example:work","type":"review/Card"}`, 200)
	call("update", `{"target":{"id":"policy/ship"},"authority":"urn:example:WORK"}`, 400)
	call("update", `{"target":{"id":"policy/ship"},"authority":null}`, 400)
	call("update", `{"target":{"id":"policy/ship"},"type":null}`, 400)
	call("update", `{"target":{"id":"policy/ship"},"type":"actions/42","precondition":[{"kind":"is-type","type":{"authority":"urn:example:parent","type":"Document"}}]}`, 200)
	for _, name := range []string{"actions/42", "Card", "review/Card", "docs/review/Card", "/sys/packages/docs/review/Card"} {
		status, reply := writable.bdpPkgCall(t, "core/list", "where", `[{"kind":"is-type","type":{"type":"`+name+`"},"match":"exact"}]`)
		if rows := bdpSuccessValue(t, status, reply).([]any); len(rows) != 2 {
			t.Fatal(name, rows)
		}
	}
	call("list", `{"where":[{"kind":"is-type","type":{"authority":"urn:example:work","type":"Card"}}]}`, 400)
	call("update", `{"target":{"id":"policy/ship"},"type":"docs/Note"}`, 200)
	call("update", `{"target":{"id":"policy/ship"},"type":"review/Card","precondition":[{"kind":"is-type","type":{"type":"Document"}}]}`, 412)
	if changed, err := ws.Read(ctx, "policy/ship", ""); err != nil || changed.TypeRef != note || string(changed.Body["text"]) != `"draft"` {
		t.Fatal(changed, err)
	}
	call("update", `{"target":{"id":"policy/ship"},"type":"Card"}`, 200)
	call("create", create, 409)
	const edit = `{"target":{"id":"policy/ship"},"precondition":[{"kind":"is-type","type":{"type":"Document"}},{"kind":"compare","field":["body","text"],"op":"eq","value":"draft"}],"body":{"kind":"replace","value":{"text":"approved"}}}`
	call("update", edit, 200)
	call("update", edit, 412)
	call("update", `{"target":{"id":"policy/ship"},"metadata":{"kind":"replace","value":{"$bdp":{}}}}`, 400)
	status, reply = writable.bdpPkgCall(t, "core/list", "where", `[{"kind":"is-type","type":{"type":"Document"}}]`)
	if rows := bdpSuccessValue(t, status, reply).([]any); len(rows) != 2 {
		t.Fatal(rows)
	}
	got, err := ws.Read(ctx, "policy/ship", "")
	if err != nil || got.TypeRef != typ || string(got.Body["text"]) != `"approved"` || string(got.Metadata["public"]) != "true" {
		t.Fatal(got, err)
	}

	const target = `{"target":{"id":"policy/ship"},`
	call("update", target+`"body":{"kind":"merge","value":{"text":"rejected"}},"metadata":{"kind":"jsonpatch","operations":[{"op":"test","path":"/public","value":false}]}}`, 412)
	call("update", target+`"body":{"kind":"jsonpatch","operations":[{"op":"test","path":"/text","value":"approved"},{"op":"replace","path":"/text","value":"patched"}]},"metadata":{"kind":"merge","value":{"x":9007199254740993}}}`, 200)
	got, err = ws.Read(ctx, "policy/ship", "")
	if err != nil || string(got.Body["text"]) != `"patched"` || string(got.Metadata["x"]) != "9007199254740993" || string(got.Metadata["public"]) != "true" {
		t.Fatal(got, err)
	}
	call("update", target+`"body":{"kind":"merge","value":{"text":"approved"}},"metadata":{"kind":"jsonpatch","operations":[{"op":"remove","path":"/x"}]}}`, 200)
	got, err = ws.Read(ctx, "policy/ship", "")
	if err != nil || len(got.Metadata) != 1 || string(got.Metadata["public"]) != "true" {
		t.Fatal(got, err)
	}
	const del = `{"target":{"id":"policy/ship"},"precondition":[{"kind":"compare","field":["body","text"],"op":"eq","value":"approved"}],`
	call("delete", del+`"dryRun":true}`, 200)
	call("delete", strings.Replace(del, "approved", "draft", 1)+`"dryRun":false}`, 412)
	call("delete", del+`"dryRun":false}`, 200)
	call("delete", del+`"dryRun":false}`, 404)
	if status, _, _ := writable.bdpSend(t, "GET", "/policy/ship", "", nil); status != 404 {
		t.Fatalf("GET after delete: %d", status)
	}
}

func TestEmbeddedRC7Memory(t *testing.T) { runRC7Memory(t, false) }
func TestGraphServerMemory(t *testing.T) { runRC7Memory(t, true) }
func runRC7Memory(t *testing.T, index bool) {
	t.Run("installed", func(t *testing.T) { runMemoryProfile(t, index, false) })
	t.Run("legacy", func(t *testing.T) { runMemoryProfile(t, index, true) })
}
func runMemoryProfile(t *testing.T, index, legacy bool) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var db bdpbead.Store
	if index {
		testutil.RequireDoltBinary(t)
		port := testutil.StartDoltSQLServer(t, t.TempDir())
		dir := t.TempDir()
		live, err := dolt.New(ctx, &dolt.Config{Path: filepath.Join(dir, "dolt"), BeadsDir: dir, Database: "rc7", ServerMode: true, ServerHost: "127.0.0.1", ServerPort: port, ServerUser: "root", CreateIfMissing: true, MaxOpenConns: 3})
		must(err)
		defer live.Close()
		must(live.SetConfig(ctx, "issue_prefix", "bd"))
		db = live
	} else {
		embedded, err := embeddeddolt.Open(ctx, filepath.Join(t.TempDir(), ".beads"), "bd", "main")
		must(err)
		defer embedded.Close()
		must(embedded.SetConfig(ctx, "issue_prefix", "bd"))
		db = embedded
	}
	files, pin, err := RC7Snapshot()
	must(err)
	if legacy {
		files, pin = os.DirFS("testdata/rc7-legacy"), combinedPin
	}
	registry, err := LoadGenericRegistry(files, pin, nil)
	must(err)
	ws, err := bdpbead.OpenPinned(ctx, db, registry, true, pin)
	must(err)
	if index {
		must(ws.EnableLocalIndex(ctx))
		defer ws.CloseIndex()
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	cfg := rolesConfig(Config{Protocol: ServeProtocolBDP, GenericReads: ws, GenericWrites: true, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m})
	must(cfg.InstallRC7Operations(files, pin, true))
	if pin == combinedPin && len(cfg.domainOps) != 29 || pin == annotationProfilePin && len(cfg.domainOps) != 53 {
		t.Fatal("unexpected profile bindings", pin, len(cfg.domainOps))
	}
	ts := newTestServer(t, cfg)
	call := func(path, args string, want int) string {
		t.Helper()
		code, _, raw := ts.bdpSend(t, "POST", "/sys/packages/"+path+"/-/call", `{"arguments":`+args+`}`, map[string]string{"Content-Type": "application/json"})
		if code != want {
			t.Fatalf("%s %d %.400s", path, code, raw)
		}
		return string(raw)
	}
	receipt := func(id, raw string) {
		t.Helper()
		var result struct {
			Outcome struct{ Value json.RawMessage }
		}
		code, _, body := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
		var got, want any
		if code != 200 || json.Unmarshal([]byte(raw), &result) != nil || json.Unmarshal(result.Outcome.Value, &got) != nil || json.Unmarshal(body, &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatal(id, raw, string(body))
		}
	}
	for _, id := range []string{"first", "next"} {
		receipt(id, call("core/create", `{"type":"Memory","authority":"`+testDomainAuthority(t, cfg, "Memory")+`","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"body":"content","title":"Memo"}}`, 200))
	}

	create := func(id, extra string, want int) {
		raw := call("core/create", `{"type":"Policy","authority":"`+testDomainAuthority(t, cfg, "Memory")+`","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"body":"content","title":"Policy",`+extra+`}}`, want)
		if want == 200 {
			receipt(id, raw)
		}
	}
	if legacy {
		create("policy/a", `"references":[{"id":"first","scope":"https://other.invalid","rev":"r0"},{"id":"first"}]`, 200)
	} else {
		create("policy/a", `"references":[{"id":"first","scope":"https://other.invalid","rev":"r0"},{"id":"first"}]`, 405)
		if code, _, _ := ts.bdpSend(t, "GET", "/policy/a", "", nil); code != 404 {
			t.Fatal("refused reference left a row", code)
		}
		create("policy/a", `"references":[{"id":"first"}]`, 200)
	}
	checkConstraint := func(expected string) {
		t.Helper()
		code, _, raw := ts.bdpSend(t, "GET", "/policy/a", "", map[string]string{"Accept": "application/json"})
		if code != 200 {
			t.Fatal(code)
		}
		for _, field := range []string{"requiredBy", "subrequirements"} {
			if !strings.Contains(string(raw), `"`+field+`":`+expected) {
				t.Fatal(field, string(raw))
			}
		}
	}
	if !legacy {
		checkConstraint("[]")
	}
	for _, id := range []string{"first", "policy/a"} {
		receipt(id, call("core/update", `{"target":{"id":"`+id+`"},"metadata":{"kind":"merge","value":{"receipt":true}}}`, 200))
	}
	create("policy/b", `"subjectTo":[{"id":"policy/a"}]`, 200)
	create("policy/c", `"references":[{"id":"first","scope":null},{"id":"first"}]`, 400)
	create("policy/c", `"externalSources":[{"id":"first"}]`, 400)
	create("policy/c", `"references":[{"id":"missing"}]`, 400)
	create("policy/c", `"references":[{"id":"policy/c"}]`, 400)
	create("policy/c", `"subjectTo":[{"id":"first"}]`, 400)
	create("policy/c", `"subjectTo":[{"id":"policy/a","rev":"r1"}]`, 400)
	call("memory/remember", `{"title":"Record","key":{"id":"note"},"body":"hello"}`, 200)
	call("memory/remember", `{"title":"New","key":{"id":"note"}}`, 200)
	if raw := call("memory/recall", `{"key":{"id":"note"}}`, 200); !strings.Contains(raw, `"body":"hello"`) || !strings.Contains(raw, `"title":"New"`) {
		t.Fatal(raw)
	}
	call("memory/memories", `{"searchText":"hello"}`, 200)
	receipt("first", call("memory/reference", `{"source":{"id":"first"},"referent":{"id":"next"}}`, 200))
	call("memory/references", `{"root":{"id":"first"}}`, 200)
	call("memory/referenced-by", `{"root":{"id":"next"}}`, 200)
	receipt("policy/a", call("memory/requires", `{"dependent":{"id":"policy/a"},"dependency":{"id":"policy/b"}}`, 200))
	receipt("policy/b", call("memory/requires", `{"dependent":{"id":"policy/b"},"dependency":{"id":"policy/a"}}`, 200))
	receipt("policy/b", call("memory/requires", `{"dependent":{"id":"policy/b"},"dependency":{"id":"policy/a"}}`, 200))
	receipt("policy/b", call("memory/subrequirement", `{"parent":{"id":"policy/a"},"child":{"id":"policy/b"}}`, 200))
	call("memory/subrequirement", `{"parent":{"id":"policy/b"},"child":{"id":"policy/a"}}`, 409)
	if !legacy {
		checkConstraint(`[{"id":"policy/b"}]`)
		call("core/update", `{"target":{"id":"policy/a"},"precondition":[{"kind":"missing","field":["body","requiredBy"]}],"body":{"kind":"merge","value":{"body":"wrong"}}}`, 412)
		receipt("policy/a", call("core/update", `{"target":{"id":"policy/a"},"precondition":[{"kind":"compare","field":["body","isSuperseded"],"op":"eq","value":false}],"body":{"kind":"merge","value":{"body":"content changed"}}}`, 200))
		checkConstraint(`[{"id":"policy/b"}]`)
	}
	receipt("first", call("memory/subject-to", `{"subject":{"id":"first"},"constraint":{"id":"policy/a"}}`, 200))
	call("memory/requirements", `{"root":{"id":"policy/a"}}`, 200)
	call("memory/required-by", `{"root":{"id":"policy/b"}}`, 200)
	call("memory/subrequirements", `{"root":{"id":"policy/a"}}`, 200)
	call("memory/parent", `{"root":{"id":"policy/b"}}`, 200)
	if raw := call("memory/constraints", `{"subject":{"id":"first"}}`, 200); strings.Count(raw, `"ref":`) != 2 || !strings.Contains(raw, "policy/a") || !strings.Contains(raw, "policy/b") {
		t.Fatal(raw)
	}
	if raw := call("memory/requirements", `{"root":{"id":"policy/a"},"depth":0}`, 200); !strings.Contains(raw, `"value":[]`) {
		t.Fatal(raw)
	}
	if raw := call("memory/requirements", `{"root":{"id":"policy/a"}}`, 200); strings.Count(raw, `"ref":`) != 1 || !strings.Contains(raw, "policy/b") {
		t.Fatal(raw)
	}
	call("memory/subrequirement", `{"parent":{"id":"policy/a"},"child":{"id":"policy/b"}}`, 409)
	call("memory/reference", `{"source":{"id":"first"},"referent":{"id":"first"}}`, 409)
	call("memory/subjects", `{"constraint":{"id":"policy/a"}}`, 200)
	args := `{"old":{"id":"first"},"new":{"id":"next"}}`
	receipt("first", call("memory/supersede", args, 200))
	call("memory/supersede", args, 409)
	call("memory/supersede", `{"old":{"id":"next"},"new":{"id":"first"}}`, 409)
	call("memory/successor", `{"root":{"id":"first"}}`, 200)
	call("memory/supersedes", `{"root":{"id":"next"}}`, 200)
	code, _, raw := ts.bdpSend(t, "GET", "/first", "", map[string]string{"Accept": "application/json"})
	if code != 200 || !strings.Contains(string(raw), `"current":{"id":"next"}`) {
		t.Fatal(string(raw))
	}
	for _, tc := range []struct{ id, flag, inverse string }{
		{"first", "true", "[]"}, {"next", "false", `[{"id":"first"}]`}, {"policy/a", "false", "[]"},
	} {
		code, _, raw := ts.bdpSend(t, "GET", "/"+tc.id, "", map[string]string{"Accept": "application/json"})
		if code != 200 || !strings.Contains(string(raw), `"isSuperseded":`+tc.flag) || !strings.Contains(string(raw), `"supersedes":`+tc.inverse) {
			t.Fatalf("%s: %s", tc.id, raw)
		}
	}
	for _, dry := range []string{"true", "false"} {
		raw := call("core/delete", `{"target":{"id":"next"},"dryRun":`+dry+`}`, 409)
		if !strings.Contains(raw, "referential-integrity") {
			t.Fatal(raw)
		}
	}
	create("policy/c", `"references":[{"id":"first"}]`, 200)
	receipt("first", call("memory/reference", `{"source":{"id":"first"},"referent":{"id":"policy/c"}}`, 200))
	for _, dry := range []string{"true", "false"} {
		call("core/delete", `{"target":{"id":"policy/c"},"dryRun":`+dry+`,"precondition":[{"kind":"missing","field":["body","isSuperseded"]}]}`, 412)
	}
	call("core/delete", `{"target":{"id":"policy/c"},"dryRun":true}`, 200)
	call("core/delete", `{"target":{"id":"policy/c"},"dryRun":false}`, 200)
	if b, err := ws.Read(ctx, "first", ""); err != nil || !strings.Contains(string(b.Body["references"]), "policy/c") {
		t.Fatal("lost ordinary reference", b, err)
	}
	if raw := call("memory/references", `{"root":{"id":"first"}}`, 200); strings.Contains(raw, "policy/c") || !strings.Contains(raw, "next") {
		t.Fatal(raw)
	}

	// Include a product ID sorting after the system namespace.
	call("core/create", `{"type":"Memory","authority":"`+testDomainAuthority(t, cfg, "Memory")+`","requestedId":{"kind":"exact","value":"zzz"},"body":{"body":"last","title":"Late"}}`, 200)
	values := func(args string) []json.RawMessage {
		t.Helper()
		var reply struct {
			Outcome struct{ Value []json.RawMessage }
		}
		must(json.Unmarshal([]byte(call("core/list", args, 200)), &reply))
		return reply.Outcome.Value
	}
	all := values("{}")
	if len(all) < 6 || !strings.Contains(string(all[5]), "sys/") || !strings.Contains(string(all[len(all)-1]), "zzz") {
		t.Fatal("expected mixed inventory")
	}
	for _, n := range []int{2, 2, 1, 6, 6} {
		limit, err := json.Marshal(n)
		must(err)
		got := values(`{"limit":` + string(limit) + `}`)
		if len(got) != n {
			t.Fatal("prefix size", len(got))
		}
		for i, item := range got {
			if string(item) != string(all[i]) {
				t.Fatalf("row %d differs from full scan", i)
			}
		}
	}
	desc := values(`{"limit":1,"sort":[{"field":["id","id"],"direction":"desc"}]}`)
	if len(desc) != 1 || string(desc[0]) != string(all[len(all)-1]) {
		t.Fatal("custom sort truncated")
	}
	if !legacy {
		t.Run("annotation-target", func(t *testing.T) {
			create("policy/thread", `"references":[]`, 200)
			accept := func(b bdpbead.Bead) error { return nil }
			if ws.AppendIssueComment(ctx, "alice", "policy/thread", "legacy", "", accept) == nil ||
				ws.AppendComment(ctx, "alice", "policy/absent", "missing", "", accept) == nil ||
				ws.AppendComment(ctx, "alice", "policy/thread", "forged", "bob", accept) == nil ||
				ws.AppendComment(ctx, "alice", "policy/thread", "rollback", "", func(b bdpbead.Bead) error { return bdpbead.ErrInvalidValue }) == nil {
				t.Fatal("accepted invalid comment")
			}
			for _, text := range []string{"first", "second"} {
				must(ws.AppendComment(ctx, "alice", "policy/thread", text, "", accept))
			}
			rows, err := ws.Comments(ctx, "policy/thread")
			must(err)
			var target map[string]string
			if len(rows) != 2 || string(rows[0].Body["body"]) != `"first"` || string(rows[1].Body["body"]) != `"second"` || json.Unmarshal(rows[0].Body["target"], &target) != nil || !reflect.DeepEqual(target, map[string]string{"id": "policy/thread"}) {
				t.Fatalf("unexpected timeline %#v", rows)
			}
		})
		t.Run("annotation-comment", func(t *testing.T) {
			create("policy/discussion", `"references":[]`, 200)
			call("annotation/comment", `{"issue":{"id":"policy/discussion"},"body":"old"}`, 400)
			call("annotation/comment", `{"target":{"id":"policy/discussion"},"author":"other","body":"forged"}`, 403)
			raw := call("annotation/comment", `{"target":{"id":"policy/discussion"},"body":"policy text"}`, 200)
			var result struct {
				Outcome struct{ Value json.RawMessage }
			}
			if json.Unmarshal([]byte(raw), &result) != nil {
				t.Fatal(raw)
			}
			var row struct {
				ID   bdpRef
				Body struct {
					Target bdpRef
					Body   string
				}
			}
			if json.Unmarshal(result.Outcome.Value, &row) != nil || row.ID.ID == "" || row.Body.Target.ID != "policy/discussion" || row.Body.Body != "policy text" {
				t.Fatal(raw)
			}
			receipt(row.ID.ID, raw)
			timeline := call("annotation/comments", `{"ref":{"id":"policy/discussion"}}`, 200)
			var list struct {
				Outcome struct{ Value []json.RawMessage }
			}
			if json.Unmarshal([]byte(timeline), &list) != nil || len(list.Outcome.Value) != 1 || string(list.Outcome.Value[0]) != string(result.Outcome.Value) {
				t.Fatal(timeline)
			}
			call("memory/forget", `{"target":{"id":"policy/discussion"}}`, 409)
			call("memory/forget", `{"target":{"id":"policy/discussion"},"cascade":true}`, 200)
			if code, _, _ := ts.bdpSend(t, "GET", "/"+row.ID.ID, "", nil); code != 404 {
				t.Fatal("comment survived retirement", code)
			}
		})
		t.Run("typed-retirement", func(t *testing.T) {
			read := func(id string, want int) string {
				t.Helper()
				code, _, raw := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
				if code != want {
					t.Fatalf("%s got %d %s", id, code, raw)
				}
				return string(raw)
			}
			original, successor := read("first", 200), read("next", 200)
			call("memory/forget", `{"key":{"id":"first"}}`, 400)
			call("memory/forget", `{"target":{"id":"first","rev":"r0"}}`, 400)
			call("memory/forget", `{"target":{"id":"first","scope":"https://elsewhere.invalid/"}}`, 400)
			call("memory/forget", `{"target":{"id":"first"},"ifRevision":"r0"}`, 405)
			call("memory/forget", `{"target":{"id":"first"},"precondition":[{"kind":"missing","field":["body","isSuperseded"]}]}`, 412)
			call("memory/forget", `{"target":{"id":"next"},"cascade":true}`, 409)
			check := func(args, id string, preview bool) {
				t.Helper()
				raw := call("memory/forget", args, 200)
				var r struct{ Outcome struct{ Value any } }
				if json.Unmarshal([]byte(raw), &r) != nil || !reflect.DeepEqual(r.Outcome.Value, map[string]any{
					"affected": []any{map[string]any{"id": id}}, "dryRun": preview, "cascadeRequired": false,
				}) {
					t.Fatal(raw)
				}
			}
			check(`{"target":{"id":"first"},"dryRun":true}`, "first", true)
			if read("first", 200) != original || read("next", 200) != successor {
				t.Fatal("preview or refusal changed succession")
			}
			create("policy/forget", `"references":[]`, 200)
			check(`{"target":{"id":"policy/forget"},"cascade":false,"dryRun":false}`, "policy/forget", false)
			read("policy/forget", 404)
			check(`{"target":{"id":"first"}}`, "first", false)
			read("first", 404)
			read("next", 200)
			call("memory/forget", `{"target":{"id":"first"}}`, 404)
		})
	}

}
func TestEmbeddedRC7Dependencies(t *testing.T) { runRC7Dependencies(t, false) }
func TestGraphServerDependencies(t *testing.T) { runRC7Dependencies(t, true) }
func rc7DependencyConfig(t *testing.T, index bool) (Config, bdpbead.Store) {
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var db bdpbead.Store
	if index {
		testutil.RequireDoltBinary(t)
		port := testutil.StartDoltSQLServer(t, t.TempDir())
		dir := t.TempDir()
		live, err := dolt.New(ctx, &dolt.Config{Path: filepath.Join(dir, "dolt"), BeadsDir: dir, Database: "rc7", ServerMode: true, ServerHost: "127.0.0.1", ServerPort: port, ServerUser: "root", CreateIfMissing: true, MaxOpenConns: 3})
		must(err)
		t.Cleanup(func() { live.Close() })
		must(live.SetConfig(ctx, "issue_prefix", "bd"))
		db = live
	} else {
		embedded, err := embeddeddolt.Open(ctx, filepath.Join(t.TempDir(), ".beads"), "bd", "main")
		must(err)
		t.Cleanup(func() { embedded.Close() })
		must(embedded.SetConfig(ctx, "issue_prefix", "bd"))
		db = embedded
	}
	files, pin, err := RC7Snapshot()
	must(err)
	registry, err := LoadGenericRegistry(files, pin, nil)
	must(err)
	ws, err := bdpbead.OpenPinned(ctx, db, registry, true, pin)
	must(err)
	if index {
		must(ws.EnableLocalIndex(ctx))
		t.Cleanup(func() { ws.CloseIndex() })
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	cfg := rolesConfig(Config{Protocol: ServeProtocolBDP, GenericReads: ws, GenericWrites: true, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m})
	must(cfg.InstallRC7Operations(files, pin, true))
	if pin == combinedPin && len(cfg.domainOps) != 29 || pin == annotationProfilePin && len(cfg.domainOps) != 53 {
		t.Fatal("unexpected profile bindings", pin, len(cfg.domainOps))
	}
	return cfg, db
}
func testDomainAuthority(t *testing.T, cfg Config, name string) string {
	t.Helper()
	for _, op := range cfg.domainOps {
		if op.base.Type == name && op.base.Authority != "" {
			return op.base.Authority
		}
	}
	t.Fatalf("missing authority for %s", name)
	return ""
}

func runRC7Dependencies(t *testing.T, index bool) {
	cfg, db := rc7DependencyConfig(t, index)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	files, _, err := RC7Snapshot()
	must(err)
	ts := newTestServer(t, cfg)
	send := func(t *testing.T, path, args string, want int) string {
		t.Helper()
		code, _, raw := ts.bdpSend(t, "POST", "/sys/packages/"+path+"/-/call", `{"arguments":`+args+`}`, map[string]string{"Content-Type": "application/json"})
		if code != want {
			t.Fatalf("%s %d %.400s", path, code, raw)
		}
		return string(raw)
	}
	call := func(path, args string, want int) string { t.Helper(); return send(t, path, args, want) }
	t.Run("installed-package", func(t *testing.T) {
		const path = "sys/packages/annotation"
		raw, err := files.Open("annotation.members.json")
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		var expected []map[string]any
		if err := json.NewDecoder(raw).Decode(&expected); err != nil {
			t.Fatal(err)
		}
		code, _, point := ts.bdpSend(t, "GET", "/"+path, "", nil)
		var got map[string]any
		if code != 200 || json.Unmarshal(point, &got) != nil || !reflect.DeepEqual(got, expected[0]) {
			t.Fatalf("package GET %d %.300s", code, point)
		}
		if status, _, _ := ts.bdpSend(t, "GET", "/sys/packages/issue", "", nil); status != 404 {
			t.Errorf("incomplete Issue package returned %d", status)
		}
		// Forget completes the Memory installation. Check the binding map
		// against the independently generated package and every point read.
		f, err := files.Open("memory.members.json")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var memory []map[string]any
		if err := json.NewDecoder(f).Decode(&memory); err != nil || len(memory) != 26 {
			t.Fatal(err, len(memory))
		}
		status, _, doc := ts.bdpSend(t, "GET", "/sys/packages/memory", "", nil)
		var installed map[string]any
		if status != 200 || json.Unmarshal(doc, &installed) != nil || !reflect.DeepEqual(installed, memory[0]) {
			t.Fatalf("Memory package GET %d %.200s", status, doc)
		}
		var binding struct {
			Body struct{ Members map[string]bdpRef }
		}
		if json.Unmarshal(doc, &binding) != nil || len(binding.Body.Members) != 25 {
			t.Fatal("incomplete Memory package")
		}
		for name, ref := range binding.Body.Members {
			code, _, data := ts.bdpSend(t, "GET", "/"+ref.ID, "", nil)
			var rep struct {
				ID   bdpRef
				Body struct{ MemberName, PackageAuthority string }
			}
			if code != 200 || json.Unmarshal(data, &rep) != nil || rep.ID.ID != ref.ID || rep.Body.MemberName != name || rep.Body.PackageAuthority != testDomainAuthority(t, cfg, "Memory") {
				t.Fatalf("mismatched Memory member %s at %s", name, ref.ID)
			}
		}
		for _, action := range []string{"list?limit=100", "types", "operations"} {
			status, _, data := ts.bdpSend(t, "GET", "/-/"+action, "", map[string]string{"Accept": "application/json"})
			var items []map[string]any
			if status != 200 || json.Unmarshal(data, &items) != nil {
				t.Fatalf("%s %d %.200s", action, status, data)
			}
			found := 0
			for _, entry := range items {
				if reflect.DeepEqual(entry, got) {
					found++
				}
			}
			if action == "list?limit=100" && found != 1 || action != "list?limit=100" && found != 0 {
				t.Errorf("%s has %d package copies", action, found)
			}
		}
		var list struct {
			Outcome struct{ Value []map[string]any }
		}
		if err := json.Unmarshal([]byte(send(t, "core/list", "{}", 200)), &list); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, entry := range list.Outcome.Value {
			if reflect.DeepEqual(entry, got) {
				count++
			}
		}
		if count != 1 {
			t.Errorf("Core list has %d package copies", count)
		}
	})
	t.Run("installed-types", func(t *testing.T) {
		status, _, raw := ts.bdpSend(t, "GET", "/-/types", "", map[string]string{"Accept": "application/json"})
		var collection []json.RawMessage
		if status != 200 || json.Unmarshal(raw, &collection) != nil || len(collection) != 23+5+2 {
			t.Fatalf("types got %d with %d items", status, len(collection))
		}
		seen := map[string]bool{}
		model, common := 0, 0
		for _, item := range collection {
			var typ struct {
				ID   struct{ ID string }
				Type string
			}
			if json.Unmarshal(item, &typ) != nil || typ.Type != "BeadType" || seen[typ.ID.ID] {
				t.Fatalf("invalid type %.120s", item)
			}
			seen[typ.ID.ID] = true
			switch {
			case typ.ID.ID == "sys/packages/core/Capabilities" || typ.ID.ID == "sys/packages/core/Alias":
				// Both distinct Core members are required in addition to Model.
			case strings.HasPrefix(typ.ID.ID, "sys/packages/model/"):
				model++
			case strings.HasPrefix(typ.ID.ID, "sys/packages/annotation/"), strings.HasPrefix(typ.ID.ID, "sys/packages/issue/"), strings.HasPrefix(typ.ID.ID, "sys/packages/memory/"):
				common++
			default:
				t.Fatalf("unexpected type %s", typ.ID.ID)
			}
			code, _, point := ts.bdpSend(t, "GET", "/"+typ.ID.ID, "", nil)
			var got, want any
			if code != 200 || json.Unmarshal(point, &got) != nil || json.Unmarshal(item, &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("descriptor %s disagrees with point GET (%d)", typ.ID.ID, code)
			}
		}
		if common != 23 || model != 5 {
			t.Errorf("types: %d Common, %d Model", common, model)
		}
	})
	assertReceipt := func(t *testing.T, id, raw string) {
		t.Helper()
		var result struct {
			Outcome struct{ Value json.RawMessage }
		}
		var got, want map[string]json.RawMessage
		code, _, body := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
		if code != 200 || json.Unmarshal([]byte(raw), &result) != nil || json.Unmarshal(result.Outcome.Value, &got) != nil || json.Unmarshal(body, &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("receipt differs from GET %s: %s vs %s", id, raw, body)
		}
	}
	checkExport := func(t *testing.T, query string, ids ...string) {
		t.Helper()
		code, h, raw := ts.bdpSend(t, "GET", "/-/export"+query, "", map[string]string{"Accept": "application/jsonl"})
		lines := strings.Split(string(raw), "\n")
		if code != 200 || h.Get("Content-Type") != "application/jsonl" || len(lines) != len(ids)+3 || lines[len(lines)-1] != "" || strings.Contains(string(raw), "$bdp") || strings.Contains(string(raw), "changeOrdinal") {
			t.Fatalf("invalid snapshot %d %.300s", code, raw)
		}
		backup, err := ParseRC7Backup(raw)
		if err != nil || backup.History || len(backup.Records) != len(ids) {
			t.Fatalf("backup admission failed: %v", err)
		}
		var begin bdpExportBegin
		var end bdpExportEnd
		if json.Unmarshal([]byte(lines[0]), &begin) != nil || begin.Kind != "export-begin" || begin.Scope != ts.base+BDPMountPath || begin.Cursor == "" || begin.Filtered || json.Unmarshal([]byte(lines[len(ids)+1]), &end) != nil || end.Kind != "export-end" || end.Count != len(ids) {
			t.Fatalf("invalid frames %s %s", lines[0], lines[len(ids)+1])
		}
		for i, id := range ids {
			status, _, body := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
			var got, want any
			if status != 200 || json.Unmarshal(body, &want) != nil || json.Unmarshal([]byte(lines[i+1]), &got) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("snapshot row %d differs from GET %s: %s vs %s", i, id, lines[i+1], body)
			}
		}
	}
	t.Run("capabilities-identity", func(t *testing.T) {
		code, _, raw := ts.bdpSend(t, "GET", "/sys/capabilities", "", map[string]string{"Accept": "application/json"})
		var cap struct {
			Authority, Type, StorageClass string
			Body                          struct {
				Scope struct{ StorageClasses []string }
			}
		}
		if code != 200 || json.Unmarshal(raw, &cap) != nil || cap.Type != "Capabilities" || cap.StorageClass != "intrinsic" || !reflect.DeepEqual(cap.Body.Scope.StorageClasses, []string{"durable"}) {
			t.Fatal(string(raw))
		}
		accept := map[string]string{"Accept": "text/markdown"}
		status, headers, summary := ts.bdpSend(t, "GET", "/sys/capabilities", "", accept)
		if status != 200 || !strings.HasPrefix(headers.Get("Content-Type"), "text/markdown") {
			t.Fatal(string(summary))
		}
		for _, offer := range []string{"show", "types", "operations", "call"} {
			if !strings.Contains(string(summary), "**"+offer+":** supported") {
				t.Errorf("missing %s in %s", offer, summary)
			}
		}
		status, _, partial := ts.bdpSend(t, "GET", "/sys/capabilities?select=%7B%22include%22%3A%5B%22%2Fbody%2Fbasis%2Fshow%22%5D%7D", "", accept)
		if status != 200 || !strings.Contains(string(partial), "**show:** supported") || strings.Count(string(partial), "supported") != 1 || strings.Contains(string(partial), "maxLimit") {
			t.Fatal(string(partial))
		}
		code, _, desc := ts.bdpSend(t, "GET", "/sys/packages/core/Capabilities", "", nil)
		var typ struct {
			Body struct{ PackageAuthority, MemberName string }
		}
		if code != 200 || json.Unmarshal(desc, &typ) != nil || typ.Body.MemberName != cap.Type || typ.Body.PackageAuthority != cap.Authority || cap.Authority == "" {
			t.Fatal("incorrect Core identity")
		}
		var want any
		if json.Unmarshal(raw, &want) != nil {
			t.Fatal(string(raw))
		}
		for _, name := range []string{"core/list", "stdlib/query"} {
			cond := `{"kind":"is-type","type":{"type":"Capabilities","authority":"` + cap.Authority + `"},"match":"exact"}`
			where := "[" + cond + "]"
			if name == "stdlib/query" {
				where = `{"kind":"cond","condition":` + cond + "}"
			}
			result := send(t, name, `{"where":`+where+"}", 200)
			var reply struct{ Outcome struct{ Value []any } }
			if json.Unmarshal([]byte(result), &reply) != nil || !reflect.DeepEqual(reply.Outcome.Value, []any{want}) {
				t.Fatal(result)
			}
		}
	})
	t.Run("export-empty", func(t *testing.T) {
		if status, _, _ := ts.bdpSend(t, "GET", "/"+importMemberID, "", nil); status != 404 {
			t.Fatalf("import unexpectedly available: %d", status)
		}
		code, _, raw := ts.bdpSend(t, "GET", "/sys/capabilities", "", map[string]string{"Accept": "application/json"})
		var caps struct {
			Body struct {
				Basis struct{ Export *bdpBasisExport }
			}
		}
		if code != 200 || json.Unmarshal(raw, &caps) != nil || caps.Body.Basis.Export == nil || caps.Body.Basis.Export.History {
			t.Fatalf("capabilities %d %.500s", code, raw)
		}
		status, _, descriptor := ts.bdpSend(t, "GET", "/"+exportMemberID, "", nil)
		if status != 200 || !VerifiedRC7Operation(exportMemberID, descriptor) || VerifiedRC7Operation(exportMemberID, json.RawMessage(strings.Replace(string(descriptor), "history", "revisions", 1))) {
			t.Fatalf("incorrect export binding %d %.300s", status, descriptor)
		}
		status, _, fault := ts.bdpSend(t, "POST", "/"+exportMemberID+"/-/call", `{"arguments":{}}`, nil)
		bdpExpect(t, "export Call", status, fault, 405, "capability-not-supported")
		checkExport(t, "?history=false")
		for _, q := range []string{"history=true", "history=no", "history=false&history=false", "limit=1", "after=abc", "where=x", "select=x", "bad=%ZZ"} {
			if status, _, _ := ts.bdpSend(t, "GET", "/-/export?"+q, "", nil); status != 400 {
				t.Errorf("%s got %d", q, status)
			}
		}
		if status, _, _ := ts.bdpSend(t, "GET", "/-/export", "", map[string]string{"Accept": "application/json"}); status != 406 {
			t.Errorf("JSON got %d", status)
		}
		if status, _, _ := ts.bdpSend(t, "POST", "/-/import", "", nil); status != 501 {
			t.Errorf("import got %d", status)
		}
	})
	for _, id := range []string{"bd-aaa", "bd-bbb", "bd-ccc"} {
		assertReceipt(t, id, call("core/create", `{"type":"Task","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"title":"Work"}}`, 200))
	}
	t.Run("computed-guards", func(t *testing.T) {
		const id = "bd-guard"
		const target = `{"target":{"id":"bd-guard"},"precondition":[`
		const missing = `{"kind":"missing","field":["body","blockedByCount"]}`
		const exact = `{"kind":"compare","field":["body","blockedByCount"],"op":"eq","value":2},{"kind":"compare","field":["body","isBlocked"],"op":"eq","value":true},{"kind":"compare","field":["body","ready"],"op":"eq","value":false}`
		const edit = `],"body":{"kind":"merge","value":{"title":"after"}}}`
		const preview = `],"dryRun":true}`
		const commit = `],"dryRun":false}`
		get := func() string {
			t.Helper()
			status, _, raw := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
			if status != 200 || !strings.Contains(string(raw), `"blockedByCount":2`) {
				t.Fatalf("expected two blockers, got %d %s", status, raw)
			}
			return string(raw)
		}
		send(t, "core/create", `{"type":"issue/Task","requestedId":{"kind":"exact","value":"bd-guard"},"body":{"title":"before"}}`, 200)
		for _, blocker := range []string{"bd-aaa", "bd-bbb"} {
			send(t, "issue/dep/add", `{"source":{"id":"bd-guard"},"target":{"id":"`+blocker+`"},"type":"blocks"}`, 200)
		}
		before := get()
		for _, tc := range []struct{ op, suffix string }{{"core/update", edit}, {"core/delete", preview}, {"core/delete", commit}} {
			raw := send(t, tc.op, target+missing+tc.suffix, 412)
			if !strings.Contains(raw, "precondition-failed") || get() != before {
				t.Fatalf("%s failed to preserve state on guard refusal: %s", tc.op, raw)
			}
		}
		send(t, "core/delete", target+exact+preview, 200)
		if get() != before {
			t.Fatal("preview changed the issue")
		}
		send(t, "core/update", target+exact+edit, 200)
		if !strings.Contains(get(), `"title":"after"`) {
			t.Fatal("guarded edit did not persist")
		}
		send(t, "core/delete", target+exact+commit, 200)
		if status, _, _ := ts.bdpSend(t, "GET", "/"+id, "", nil); status != 404 {
			t.Fatalf("after guarded retirement got %d", status)
		}
	})
	call("memory/remember", `{"key":{"id":"notes/one"},"title":"Notes"}`, 200)
	assertReceipt(t, "notes/one", call("memory/reference", `{"source":{"id":"bd-aaa"},"referent":{"id":"notes/one"}}`, 200))
	t.Run("export-current", func(t *testing.T) { checkExport(t, "", "bd-aaa", "bd-bbb", "bd-ccc", "notes/one") })
	if raw := call("memory/references", `{"root":{"id":"bd-aaa"}}`, 200); !strings.Contains(raw, "notes/one") {
		t.Fatal(raw)
	}
	if raw := call("memory/referenced-by", `{"root":{"id":"notes/one"}}`, 200); !strings.Contains(raw, "bd-aaa") {
		t.Fatal(raw)
	}
	if raw := call("issue/dep/count", "{}", 200); !strings.Contains(raw, `"value":0`) {
		t.Fatal(raw)
	}
	pair := `{"source":{"id":"bd-aaa"},"target":{"id":"bd-bbb"}`
	for _, tag := range strings.Fields("blocks conditional-blocks parent-child waits-for related discovered-from replies-to relates-to duplicates supersedes authored-by assigned-to approved-by attests tracks until caused-by validates delegated-from") {
		t.Run(tag, func(t *testing.T) {
			call := func(path, args string, want int) string { t.Helper(); return send(t, path, args, want) }
			assertReceipt(t, "bd-aaa", call("issue/dep/add", pair+`,"type":"`+tag+`"}`, 200))
			var result struct {
				Outcome struct {
					Value []struct {
						Source     struct{ ID string }
						Dependency map[string]any
					}
				}
			}
			if err := json.Unmarshal([]byte(call("issue/dep/edges", "{}", 200)), &result); err != nil {
				t.Fatal(err)
			}
			edges := result.Outcome.Value
			if len(edges) == 0 || edges[0].Source.ID != "bd-aaa" || edges[0].Dependency["kind"] != tag || edges[0].Dependency["source"] != nil || edges[0].Dependency["Class"] != nil {
				t.Fatalf("unexpected projection %v", edges)
			}
			assertReceipt(t, "bd-aaa", call("issue/dep/remove", pair+"}", 200))
			if raw := call("issue/dep/count", "{}", 200); !strings.Contains(raw, `"value":0`) {
				t.Fatal(raw)
			}
		})
	}
	call("issue/dep/add", pair+"}", 200)
	call("issue/dep/add", pair+"}", 200)
	call("issue/dep/add", pair+`,"type":"related"}`, 409)
	call("issue/dep/add", `{"source":{"id":"bd-bbb"},"target":{"id":"bd-ccc"},"type":"parent-child"}`, 200)
	call("issue/dep/add", `{"source":{"id":"bd-ccc"},"target":{"id":"bd-aaa"},"type":"conditional-blocks"}`, 409)
	call("issue/dep/add", `{"source":{"id":"bd-aaa"},"target":{"id":"bd-aaa"}}`, 409)
	call("issue/dep/add", `{"source":{"id":"bd-aaa"},"target":{"id":"bd-bbb","rev":"r0"}}`, 400)
	call("issue/dep/add", `{"source":{"id":"bd-aaa"},"target":{"id":"bd-bbb","scope":"https://other.invalid"}}`, 400)
	check := func(s, needle string) {
		t.Helper()
		if !strings.Contains(s, needle) {
			t.Fatalf("missing %s in %.400s", needle, s)
		}
	}
	t.Run("work-queue", func(t *testing.T) {
		send(t, "core/create", `{"type":"Task","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-child"},"body":{"title":"Child"}}`, 200)
		check := func(s, needle string) {
			t.Helper()
			if !strings.Contains(s, needle) {
				t.Fatalf("missing %s in %.400s", needle, s)
			}
		}
		send(t, "issue/dep/add", `{"source":{"id":"bd-ccc"},"target":{"id":"bd-child"},"type":"waits-for","metadata":{"gate":"invalid"}}`, 400)
		send(t, "issue/dep/add", `{"source":{"id":"bd-child"},"target":{"id":"bd-aaa"},"type":"parent-child"}`, 200)
		check(send(t, "issue/ready-count", `{"type":"Issue"}`, 200), `"value":2`)
		check(send(t, "issue/ready-count", `{"excludeType":"Task"}`, 200), `"value":0`)
		check(send(t, "issue/ready", `{"assignee":"nobody"}`, 200), `"value":[]`)
		checkRows := func(raw string, expected ...string) {
			t.Helper()
			var result struct {
				Outcome struct{ Value []json.RawMessage }
			}
			if err := json.Unmarshal([]byte(raw), &result); err != nil || len(result.Outcome.Value) != len(expected) {
				t.Fatal(expected, raw)
			}
			for i, id := range expected {
				code, _, body := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
				var got, want any
				if code != 200 || json.Unmarshal(result.Outcome.Value[i], &got) != nil || json.Unmarshal(body, &want) != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("queue row %d disagrees with GET %s: %s vs %s", i, id, result.Outcome.Value[i], body)
				}
			}
		}
		ready := send(t, "issue/ready", `{"type":"Task","limit":1}`, 200)
		check(ready, `"id":"bd-bbb"`)
		checkRows(ready, "bd-bbb")
		send(t, "issue/ready", `{"type":"Memory"}`, 400)
		send(t, "issue/ready", `{"limit":-1}`, 400)
		blocked := send(t, "issue/blocked", `{"type":"Task"}`, 200)
		check(blocked, `"id":"bd-aaa"`)
		check(blocked, `"id":"bd-child"`)
		checkRows(blocked, "bd-aaa", "bd-child")
		stats := send(t, "issue/stats", `{}`, 200)
		for _, field := range []string{`"total":4`, `"ready":2`, `"blocked":2`, `"storageClass":"ephemeral"`, `"id":"sys/issue/getStats"`} {
			check(stats, field)
		}
		if strings.Contains(stats, `"issues":`) {
			t.Fatal(stats)
		}
		check(send(t, "issue/context", `{"assignee":"absent"}`, 200), `"issues":[]`)
		var envelope struct {
			Outcome struct {
				Value struct {
					Body struct{ Issues json.RawMessage }
				}
			}
		}
		rawContext := send(t, "issue/context", `{}`, 200)
		must(json.Unmarshal([]byte(rawContext), &envelope))
		checkRows(`{"outcome":{"value":`+string(envelope.Outcome.Value.Body.Issues)+`}}`, "bd-aaa", "bd-bbb", "bd-ccc", "bd-child")
		check(send(t, "issue/listBlockingDependencies", `{"issue":{"id":"bd-child"}}`, 200), `"value":[]`)
		check(send(t, "issue/listBlockingDependencies", `{"issue":{"id":"bd-aaa"}}`, 200), `"kind":"blocks"`)
		for id, fields := range map[string][]string{
			"bd-aaa":   {`"blockedBy":[{"id":"bd-bbb"}]`, `"blockedByCount":1`, `"isBlocked":true`, `"ready":false`, `"children":[{"id":"bd-child"}]`},
			"bd-child": {`"blockedBy":[]`, `"blockedByCount":0`, `"isBlocked":true`, `"ready":false`},
			"bd-bbb":   {`"blocks":[{"id":"bd-aaa"}]`, `"dependents":[{"id":"bd-aaa"}]`, `"isBlocked":false`, `"ready":true`},
		} {
			code, _, raw := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
			if code != 200 {
				t.Fatalf("GET %s: %d %s", id, code, raw)
			}
			for _, field := range fields {
				check(string(raw), field)
			}
		}
		for _, args := range []string{"{}", `{"limit":2}`, `{"limit":2}`} {
			list := send(t, "core/list", args, 200)
			check(list, `"blockedBy":[{"id":"bd-bbb"}]`)
			check(list, `"blocks":[{"id":"bd-aaa"}]`)
		}
		send(t, "issue/dep/remove", `{"source":{"id":"bd-child"},"target":{"id":"bd-aaa"}}`, 200)
	})
	t.Run("issue-fields", func(t *testing.T) {
		create := `{"type":"Task","authority":"` + testDomainAuthority(t, cfg, "Issue") + `","requestedId":{"kind":"exact","value":"bd-fields"},"metadata":{"a":"one"},"body":{"title":"Checks","priority":0,"owner":"alice","assignee":"bob","design":"design","notes":"notes","specId":"spec","acceptanceCriteria":"tests","pinned":false,"estimatedMinutes":0,"sourceSystem":"fixture","externalRef":"ext-01","dueAt":"2027-03-01T00:00:00Z"}}`
		send(t, "core/create", create, 200)
		get := func() string {
			t.Helper()
			code, _, raw := ts.bdpSend(t, "GET", "/bd-fields", "", map[string]string{"Accept": "application/json"})
			if code != 200 {
				t.Fatal(code, string(raw))
			}
			return string(raw)
		}
		cas := func(key, tail string, status int) string {
			t.Helper()
			return send(t, "issue/metadata/compare-and-set", `{"issue":{"id":"bd-fields"},"key":"`+key+`",`+tail+`}`, status)
		}
		assertReceipt(t, "bd-fields", cas("marker", `"value":null`, 200))
		saved := get()
		if raw := cas("marker", `"value":true`, 409); !strings.Contains(raw, "expectation-mismatch") {
			t.Fatal(raw)
		}
		cas("$bdp", `"value":{}`, 400)
		if saved != get() {
			t.Fatal("failed compare changed owner")
		}
		cas("marker", `"expected":null,"value":9007199254740993`, 200)
		cas("marker", `"expected":9007199254740992,"value":1`, 409)
		if !strings.Contains(get(), `"marker":9007199254740993`) {
			t.Fatal(get())
		}
		for i, literal := range []string{`1.0`, `0.0`, `[1.0]`, `{"a":1.0}`} {
			key := []string{"one", "zero", "array", "object"}[i]
			assertReceipt(t, "bd-fields", cas(key, `"value":`+literal, 200))
			var stored struct{ Metadata map[string]json.RawMessage }
			if err := json.Unmarshal([]byte(get()), &stored); err != nil {
				t.Fatal(err)
			}
			assertReceipt(t, "bd-fields", cas(key, `"expected":`+string(stored.Metadata[key])+`,"value":false`, 200))
			assertReceipt(t, "bd-fields", send(t, "core/update", `{"target":{"id":"bd-fields"},"metadata":{"kind":"merge","value":{"nested":`+literal+`}}}`, 200))
		}
		first := get()
		for _, field := range []string{`"estimatedMinutes":0`, `"pinned":false`, `"priority":0`, `"owner":"alice"`, `"sourceSystem":"fixture"`, `"a":"one"`, `"externalRef":"ext-01"`, `"design":"design"`, `"notes":"notes"`, `"specId":"spec"`, `"acceptanceCriteria":"tests"`, `"dueAt":"2027-03-01T00:00:00Z"`} {
			if !strings.Contains(first, field) {
				t.Fatal(field, first)
			}
		}
		update := func(body string, want int) {
			t.Helper()
			raw := send(t, "core/update", `{"target":{"id":"bd-fields"},`+body+`}`, want)
			if want == 200 {
				assertReceipt(t, "bd-fields", raw)
			}
		}
		update(`"metadata":{"kind":"merge","value":{"$bdp":{"id":"forged"}}}`, 400)
		update(`"body":{"kind":"merge","value":{"owner":"`+strings.Repeat("x", 256)+`"}}`, 400)
		if get() != first {
			t.Fatal("refused edit changed issue")
		}
		update(`"body":{"kind":"merge","value":{"owner":"carol","sourceSystem":"tracker","notes":"edited","estimatedMinutes":5,"pinned":true,"externalRef":"ext-02","dueAt":"2027-04-01T00:00:00Z"}},"metadata":{"kind":"merge","value":{"a":"two"}}`, 200)
		second := get()
		for _, field := range []string{`"owner":"carol"`, `"sourceSystem":"tracker"`, `"notes":"edited"`, `"estimatedMinutes":5`, `"pinned":true`, `"externalRef":"ext-02"`, `"dueAt":"2027-04-01T00:00:00Z"`, `"a":"two"`} {
			if !strings.Contains(second, field) {
				t.Fatal(field, second)
			}
		}
		update(`"body":{"kind":"merge","value":{"pinned":false,"estimatedMinutes":0}}`, 200)
		update(`"body":{"kind":"merge","value":{"status":"in_progress"}}`, 200)
		if !strings.Contains(get(), `"status":"in_progress"`) {
			t.Fatal(get())
		}
		active := get()
		update(`"body":{"kind":"merge","value":{"status":"closed","closedAt":null}}`, 400)
		if active != get() {
			t.Fatal("invalid close changed issue")
		}
		update(`"body":{"kind":"merge","value":{"status":"closed"}}`, 200)
		if raw := get(); !strings.Contains(raw, `"closedAt":"`) || !strings.Contains(raw, `"status":"closed"`) {
			t.Fatal(raw)
		}
		update(`"body":{"kind":"merge","value":{"status":"open"}}`, 200)
		if raw := get(); strings.Contains(raw, `"closedAt":`) || strings.Contains(raw, `"assignee":`) || !strings.Contains(raw, `"status":"open"`) {
			t.Fatal(raw)
		}
	})
	t.Run("reclaim", func(t *testing.T) {
		invoke := func(path, args string, want int) string {
			t.Helper()
			code, _, raw := ts.bdpSend(t, "POST", "/sys/packages/issue/"+path+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:amy"}]},"arguments":`+args+`}`, map[string]string{"Content-Type": "application/json"})
			if code != want {
				t.Fatalf("%s got %d want %d %.600s", path, code, want, raw)
			}
			return string(raw)
		}
		leases := map[string]string{}
		for _, item := range []struct{ id, kind string }{{"bd-reap-a", "Task"}, {"bd-reap-b", "Bug"}, {"bd-reap-live", "Task"}, {"bd-reap-other", "Task"}} {
			send(t, "core/create", `{"type":"issue/`+item.kind+`","requestedId":{"kind":"exact","value":"`+item.id+`"},"body":{"title":"Reclaim"}}`, 200)
			leases[item.id] = invoke("claim", `{"issue":{"id":"`+item.id+`"}}`, 200)
			assertReceipt(t, item.id, leases[item.id])
		}
		check := func(args string, ids ...string) {
			t.Helper()
			var reply struct {
				Outcome struct{ Value []json.RawMessage }
			}
			raw := invoke("reclaim", args, 200)
			if json.Unmarshal([]byte(raw), &reply) != nil || reply.Outcome.Value == nil || len(reply.Outcome.Value) != len(ids) {
				t.Fatal(raw)
			}
			for i, id := range ids {
				value := string(reply.Outcome.Value[i])
				assertReceipt(t, id, `{"outcome":{"value":`+value+`}}`)
				if strings.Contains(value, `"leaseExpiresAt"`) || strings.Contains(value, `"assignee"`) || !strings.Contains(value, `"ready":true`) {
					t.Fatal(value)
				}
			}
		}
		check(`{}`)
		for id, receipt := range leases {
			assertReceipt(t, id, receipt)
		}
		if !index {
			return
		}
		sql := db.(*dolt.DoltStore).DB()
		_, err := sql.ExecContext(ctx, `UPDATE leases SET lease_expires_at=UTC_TIMESTAMP()-INTERVAL 1 HOUR WHERE issue_id IN ('bd-reap-a','bd-reap-b','bd-reap-other')`)
		must(err)
		_, err = sql.ExecContext(ctx, `UPDATE leases SET granted_node='another-replica' WHERE issue_id='bd-reap-other'`)
		must(err)
		invoke("reclaim", `{"where":[{"kind":"is-type","type":{"type":"UnknownType"}}]}`, 400)
		check(`{"where":[{"kind":"is-type","type":{"type":"Epic"}}]}`)
		check(`{"where":[{"kind":"is-type","type":{"type":"Task"}}]}`, "bd-reap-a")
		check(`{}`, "bd-reap-b")
		check(`{}`)
		assertReceipt(t, "bd-reap-live", leases["bd-reap-live"])
		_, _, raw := ts.bdpSend(t, "GET", "/bd-reap-other", "", map[string]string{"Accept": "application/json"})
		if !strings.Contains(string(raw), `"leaseGrantedNode":"another-replica"`) {
			t.Fatal(string(raw))
		}
	})
	t.Run("allocated-identity", func(t *testing.T) {
		seen := map[string]bool{}
		for _, prefix := range []string{"", "", "", "bd-lane-"} {
			requested := ""
			if prefix != "" {
				requested = `,"requestedId":{"kind":"prefix","value":"` + prefix + `"}`
			}
			raw := send(t, "core/create", `{"type":"issue/Task","body":{"title":"work literal","priority":2,"status":"open"}`+requested+`}`, 200)
			var result struct {
				Outcome struct {
					Value struct{ ID struct{ ID string } }
				}
			}
			if err := json.Unmarshal([]byte(raw), &result); err != nil {
				t.Fatal(err)
			}
			id := result.Outcome.Value.ID.ID
			if !strings.HasPrefix(id, "bd-") || !strings.HasPrefix(id, prefix) || seen[id] {
				t.Fatal(id)
			}
			seen[id] = true
			assertReceipt(t, id, raw)
			send(t, "core/create", `{"type":"issue/Task","body":{"title":"collision"},"requestedId":{"kind":"exact","value":"`+id+`"}}`, 409)
			assertReceipt(t, id, raw)
		}
		send(t, "core/create", `{"type":"issue/Task","body":{"title":"foreign prefix"},"requestedId":{"kind":"prefix","value":"other-"}}`, 400)
	})
	t.Run("claim-unassigned", func(t *testing.T) {
		for _, initial := range []string{"open", "in_progress"} {
			id := "bd-claim-" + strings.ReplaceAll(initial, "_", "-")
			args := `{"issue":{"id":"` + id + `"}}`
			send(t, "core/create", `{"type":"issue/Task","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"title":"Unowned","status":"`+initial+`"}}`, 200)
			if initial == "open" {
				send(t, "core/update", `{"target":{"id":"`+id+`"},"body":{"kind":"merge","value":{"status":"in_progress"}}}`, 200)
			}
			claim := func(actor string, want int) string {
				t.Helper()
				status, _, raw := ts.bdpSend(t, "POST", "/sys/packages/issue/claim/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:`+actor+`"}]},"arguments":`+args+`}`, map[string]string{"Content-Type": "application/json"})
				if status != want {
					t.Fatalf("%s claim status %d %.400s", id, status, raw)
				}
				return string(raw)
			}
			claimed := claim("amy", 200)
			if !strings.Contains(claimed, `"assignee":"amy"`) || !strings.Contains(claimed, `"leaseExpiresAt"`) {
				t.Fatal(claimed)
			}
			assertReceipt(t, id, claimed)
			claim("ben", 409)
			assertReceipt(t, id, claimed)
			assertReceipt(t, id, claim("amy", 200))
			assertReceipt(t, id, claimed)
		}
	})
	t.Run("claim-workflow", func(t *testing.T) {
		const id = "bd-claims"
		const args = `{"issue":{"id":"bd-claims"}}`
		send(t, "core/create", `{"type":"Decision","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-claims"},"body":{"title":"Claim"}}`, 200)
		invoke := func(actor, path, arguments string, want int) string {
			t.Helper()
			code, _, body := ts.bdpSend(t, "POST", "/sys/packages/"+path+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:`+actor+`"}]},"arguments":`+arguments+`}`, map[string]string{"Content-Type": "application/json"})
			if code != want {
				t.Fatalf("%s got %d want %d %.600s", path, code, want, body)
			}
			if code == 200 {
				assertReceipt(t, id, string(body))
			}
			return string(body)
		}
		send(t, "issue/claim", args, 400)
		invoke("amy", "issue/unclaim", args, 409)
		claimed := invoke("amy", "issue/claim", args, 200)
		if !strings.Contains(claimed, `"leaseExpiresAt"`) || !strings.Contains(claimed, `"assignee":"amy"`) {
			t.Fatal(claimed)
		}
		invoke("ben", "issue/claim", args, 409)
		invoke("ben", "issue/heartbeat", args, 409)
		const matches = `{"issue":{"id":"bd-claims"},"ifAssignee":"amy"}`
		stale := invoke("amy", "issue/unclaim", `{"issue":{"id":"bd-claims"},"ifAssignee":"ben"}`, 412)
		if !strings.Contains(stale, `"kind":"fault"`) || !strings.Contains(stale, `"code":"precondition-failed"`) {
			t.Fatal(stale)
		}
		assertReceipt(t, id, claimed)
		forbidden := invoke("ben", "issue/unclaim", matches, 409)
		if !strings.Contains(forbidden, `"kind":"failure"`) || !strings.Contains(forbidden, `"kind":"not-owner"`) {
			t.Fatal(forbidden)
		}
		assertReceipt(t, id, claimed)
		invoke("ben", "issue/defer", args, 412)
		const edit = `{"target":{"id":"bd-claims"},"body":{"kind":"merge","value":{"deferUntil":"2035-01-01T00:00:00Z"}}}`
		invoke("ben", "core/update", edit, 412)
		assertReceipt(t, id, claimed)
		invoke("amy", "issue/heartbeat", args, 200)
		invoke("amy", "issue/unclaim", matches, 200)
		invoke("amy", "issue/claim-next", `{"type":"Decision"}`, 200)
		invoke("ben", "issue/claim-next", `{"type":"Decision"}`, 409)
		checkRelease := func(raw string) {
			t.Helper()
			for _, key := range []string{"assignee", "leaseExpiresAt", "leaseGrantedNode", "heartbeatAt"} {
				if strings.Contains(raw, `"`+key+`":`) {
					t.Fatal(raw)
				}
			}
		}
		checkRelease(invoke("amy", "core/update", edit, 200))
		invoke("ben", "issue/claim-next", `{"type":"Decision"}`, 409)
		invoke("amy", "core/update", `{"target":{"id":"bd-claims"},"body":{"kind":"jsonpatch","operations":[{"op":"remove","path":"/deferUntil"}]}}`, 200)
		invoke("amy", "issue/claim", args, 200)
		checkRelease(invoke("amy", "issue/defer", args, 200))
	})
	t.Run("lifecycle", func(t *testing.T) {
		const id = "bd-lifecycle"
		send(t, "core/create", `{"type":"Task","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-lifecycle"},"body":{"title":"Life","assignee":"amy"}}`, 200)
		const args = `{"issue":{"id":"bd-lifecycle"}}`
		if raw := send(t, "issue/reopen", args, 409); !strings.Contains(raw, `"not-closed"`) {
			t.Fatal(raw)
		}
		send(t, "issue/close", `{"issue":{"id":"bd-lifecycle"},"force":true}`, 405)
		raw := send(t, "issue/close", `{"issue":{"id":"bd-lifecycle"},"closeReason":"shipped"}`, 200)
		assertReceipt(t, id, raw)
		if !strings.Contains(raw, `"closeReason":"shipped"`) || !strings.Contains(raw, `"closedAt":"`) {
			t.Fatal(raw)
		}
		if raw := send(t, "issue/close", args, 409); !strings.Contains(raw, `"already-closed"`) {
			t.Fatal(raw)
		}
		raw = send(t, "issue/reopen", `{"issue":{"id":"bd-lifecycle"},"reason":"regression"}`, 200)
		assertReceipt(t, id, raw)
		if strings.Contains(raw, `"closedAt":`) || strings.Contains(raw, `"assignee":`) || !strings.Contains(raw, `"status":"open"`) {
			t.Fatal(raw)
		}
	})
	t.Run("gate-fields", func(t *testing.T) {
		const id = "bd-gate-fields"
		check := func(raw string, fields ...string) {
			t.Helper()
			assertReceipt(t, id, raw)
			if strings.Contains(raw, "$bdp") {
				t.Fatal("private Gate data leaked")
			}
			for _, field := range fields {
				if !strings.Contains(raw, field) {
					t.Fatal(field, raw)
				}
			}
		}
		raw := send(t, "core/create", `{"type":"Gate","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-gate-fields"},"body":{"title":"Gate fields","status":"closed","closedAt":"2026-01-01T00:00:00Z","awaitType":"human","awaitId":"","waiters":[],"timeout":"PT15M","sourceFormula":"recipe","sourceLocation":"steps[0]"}}`, 200)
		check(raw, `"awaitId":""`, `"waiters":[]`, `"sourceFormula":"recipe"`, `"sourceLocation":"steps[0]"`, `"timeout":"PT15M"`)
		raw = send(t, "core/update", `{"target":{"id":"bd-gate-fields"},"body":{"kind":"merge","value":{"awaitType":"timer","awaitId":"new","timeout":"P1D","sourceLocation":"steps[1]","waiters":["bob"]}}}`, 200)
		check(raw, `"awaitType":"timer"`, `"waiters":["bob"]`, `"timeout":"P1D"`, `"sourceLocation":"steps[1]"`)
		raw = send(t, "core/update", `{"target":{"id":"bd-gate-fields"},"metadata":{"kind":"merge","value":{"ticket":"abc"}}}`, 200)
		check(raw, `"ticket":"abc"`, `"sourceFormula":"recipe"`, `"timeout":"P1D"`)
		for _, bad := range []string{"P1M", "PT9223372036.854775808S", "PT"} {
			send(t, "core/update", `{"target":{"id":"bd-gate-fields"},"body":{"kind":"merge","value":{"timeout":"`+bad+`","sourceFormula":"other"}}}`, 400)
			assertReceipt(t, id, raw)
		}
		raw = send(t, "core/update", `{"target":{"id":"bd-gate-fields"},"body":{"kind":"merge","value":{"awaitType":"","awaitId":"","waiters":[],"timeout":"PT0S","sourceLocation":""}}}`, 200)
		check(raw, `"awaitType":""`, `"awaitId":""`, `"waiters":[]`, `"sourceLocation":""`, `"timeout":"PT0S"`, `"ticket":"abc"`)
		raw = send(t, "core/update", `{"target":{"id":"bd-gate-fields"},"body":{"kind":"jsonpatch","operations":[{"op":"remove","path":"/timeout"},{"op":"remove","path":"/waiters"},{"op":"remove","path":"/awaitId"},{"op":"remove","path":"/sourceFormula"}]}}`, 200)
		check(raw, `"ticket":"abc"`)
		for _, field := range []string{"timeout", "waiters", "awaitId", "sourceFormula"} {
			if strings.Contains(raw, `"`+field+`"`) {
				t.Fatal(field, raw)
			}
		}
	})
	t.Run("special-issues", func(t *testing.T) {
		for typ, fields := range map[string]string{
			"Message":   `"sender":"worker"`,
			"Gate":      `"awaitType":"timer","awaitId":"alarm","waiters":["alice"]`,
			"Event":     `"eventKind":"sample","actor":"worker","payload":"{}"`,
			"Molecule":  `"molType":"patrol","workType":"mutex","isTemplate":false`,
			"Milestone": `"priority":2`,
		} {
			id := "bd-special-" + strings.ToLower(typ)
			raw := send(t, "core/create", `{"type":"`+typ+`","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"title":"Special",`+fields+`}}`, 200)
			assertReceipt(t, id, raw)
			var want map[string]json.RawMessage
			if err := json.Unmarshal([]byte("{"+fields+"}"), &want); err != nil {
				t.Fatal(err)
			}
			if typ == "Milestone" {
				want["closeable"] = json.RawMessage("true")
			}
			for key, value := range want {
				if !strings.Contains(raw, `"`+key+`":`+string(value)) {
					t.Fatal(key, raw)
				}
			}
		}
		_, _, prior := ts.bdpSend(t, "GET", "/bd-special-gate", "", map[string]string{"Accept": "application/json"})
		for _, bad := range []string{`"awaitType":"` + strings.Repeat("é", 33) + `"`, `"awaitId":"` + strings.Repeat("é", 256) + `"`, `"waiters":["` + strings.Repeat("w", 65532) + `"]`} {
			send(t, "core/create", `{"type":"Gate","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-overflow"},"body":{"title":"Oversize",`+bad+`}}`, 400)
			send(t, "core/update", `{"target":{"id":"bd-special-gate"},"body":{"kind":"merge","value":{`+bad+`}}}`, 400)
			if code, _, got := ts.bdpSend(t, "GET", "/bd-special-gate", "", map[string]string{"Accept": "application/json"}); code != 200 || string(got) != string(prior) {
				t.Fatal("invalid Gate edit changed stored value")
			}
			if code, _, _ := ts.bdpSend(t, "GET", "/bd-overflow", "", nil); code != 404 {
				t.Fatal("oversized Gate persisted")
			}
		}
		raw := send(t, "core/update", `{"target":{"id":"bd-special-gate"},"body":{"kind":"merge","value":{"awaitId":"replacement","waiters":["alice","bob"]}}}`, 200)
		assertReceipt(t, "bd-special-gate", raw)
		if !strings.Contains(raw, `"waiters":["alice","bob"]`) || !strings.Contains(raw, `"awaitId":"replacement"`) {
			t.Fatal(raw)
		}
		send(t, "core/update", `{"target":{"id":"bd-fields"},"body":{"kind":"merge","value":{"sender":"worker"}}}`, 400)
		for _, tag := range []string{"tracks", "parent-child", "blocks"} {
			owner, target := "bd-special-gate", "bd-special-milestone"
			if tag == "blocks" {
				owner, target = target, owner
			}
			pair := `{"source":{"id":"` + owner + `"},"target":{"id":"` + target + `"}`
			send(t, "issue/dep/add", pair+`,"type":"`+tag+`"}`, 200)
			get := func(id string) string {
				code, _, body := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
				if code != 200 {
					t.Fatal(code)
				}
				return string(body)
			}
			before, peer := get("bd-special-milestone"), get("bd-special-gate")
			if tag != "blocks" && !strings.Contains(before, `"closeable":false`) {
				t.Fatal(before)
			}
			if tag != "tracks" {
				raw := send(t, "issue/close", `{"issue":{"id":"bd-special-milestone"}}`, 409)
				if tag == "blocks" && (!strings.Contains(raw, `"direct-blockers"`) || !strings.Contains(raw, `"bd-special-gate"`)) || tag == "parent-child" && !strings.Contains(raw, `"openChildren":1`) {
					t.Fatal(raw)
				}
				send(t, "core/update", `{"target":{"id":"bd-special-milestone"},"body":{"kind":"merge","value":{"status":"closed","title":"override","closedAt":"2026-01-01T00:00:00Z"}}}`, 412)
				if before != get("bd-special-milestone") || peer != get("bd-special-gate") {
					t.Fatal("refusal changed endpoint")
				}
			}
			send(t, "issue/dep/remove", pair+"}", 200)
		}
	})
	t.Run("native-epic", func(t *testing.T) {
		raw := send(t, "core/create", `{"type":"Epic","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-epic"},"body":{"title":"Group"}}`, 200)
		assertReceipt(t, "bd-epic", raw)
		for _, field := range []string{`"labels":[]`, `"comments":[]`, `"createdBy":`, `"updatedAt":`, `"totalChildren":0`, `"closedChildren":0`, `"closeable":true`} {
			if !strings.Contains(raw, field) {
				t.Fatal(field, raw)
			}
		}
		send(t, "core/create", `{"type":"Task","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-leaf"},"body":{"title":"Leaf"}}`, 200)
		raw = send(t, "issue/dep/add", `{"source":{"id":"bd-leaf"},"target":{"id":"bd-epic"},"type":"parent-child"}`, 200)
		assertReceipt(t, "bd-leaf", raw)
		code, _, got := ts.bdpSend(t, "GET", "/bd-epic", "", map[string]string{"Accept": "application/json"})
		if code != 200 || !strings.Contains(string(got), `"totalChildren":1`) || !strings.Contains(string(got), `"closeable":false`) {
			t.Fatal(code, string(got))
		}
		raw = send(t, "issue/dep/remove", `{"source":{"id":"bd-leaf"},"target":{"id":"bd-epic"}}`, 200)
		assertReceipt(t, "bd-leaf", raw)
		code, _, got = ts.bdpSend(t, "GET", "/bd-epic", "", map[string]string{"Accept": "application/json"})
		if code != 200 || !strings.Contains(string(got), `"totalChildren":0`) || !strings.Contains(string(got), `"closeable":true`) {
			t.Fatal(code, string(got))
		}
	})
	t.Run("title-width", func(t *testing.T) {
		args := func(n int) string {
			return `{"type":"Task","authority":"` + testDomainAuthority(t, cfg, "Issue") + `","requestedId":{"kind":"exact","value":"bd-width"},"body":{"title":"` + strings.Repeat("x", n) + `"}}`
		}
		send(t, "core/create", args(256), 400)
		if code, _, _ := ts.bdpSend(t, "GET", "/bd-width", "", nil); code != 404 {
			t.Fatalf("rejected title left a row, GET %d", code)
		}
		send(t, "core/create", args(255), 200)
		wide := strings.Repeat("語", 255)
		send(t, "core/create", strings.NewReplacer("bd-width", "bd-wide", strings.Repeat("x", 255), wide).Replace(args(255)), 200)
		edit := func(title string, want int) {
			t.Helper()
			send(t, "core/update", `{"target":{"id":"bd-wide"},"body":{"kind":"merge","value":{"title":"`+title+`"}}}`, want)
		}
		checkTitle := func(title string) {
			t.Helper()
			code, _, raw := ts.bdpSend(t, "GET", "/bd-wide", "", map[string]string{"Accept": "application/json"})
			if code != 200 || !strings.Contains(string(raw), `"title":"`+title+`"`) {
				t.Fatalf("width read: %d %.150s", code, raw)
			}
		}
		checkTitle(wide)
		edit(wide+"語", 400)
		checkTitle(wide)
		next := strings.Repeat("λ", 255)
		edit(next, 200)
		checkTitle(next)
	})
	check(call("issue/dep/count", "{}", 200), `"value":2`)
	check(call("issue/dep/edges", "{}", 200), `"kind":"parent-child"`)
	check(call("issue/dep/list", `{"source":{"id":"bd-aaa"}}`, 200), "bd-bbb")
	check(call("issue/dep/tree", `{"root":{"id":"bd-aaa"}}`, 200), "bd-ccc")
	check(call("issue/dep/cycles", "{}", 200), `"value":[]`)
	call("issue/dep/remove", pair+"}", 200)
	call("issue/dep/add", pair+`,"type":"relates-to"}`, 200)
	check(call("issue/dep/count", "{}", 200), `"value":3`)
	call("issue/dep/remove", pair+"}", 200)
	check(call("issue/dep/count", "{}", 200), `"value":1`)
	code, _, raw := ts.bdpSend(t, "GET", "/bd-bbb", "", map[string]string{"Accept": "application/json"})
	if code != 200 {
		t.Fatal(string(raw))
	}
	check(string(raw), `"parent":{"id":"bd-ccc"}`)
	check(string(raw), `"dependencies":[]`)

	edit := func(value string, want int) {
		call("core/update", `{"target":{"id":"bd-bbb"},"body":{"kind":"merge","value":`+value+`}}`, want)
	}
	edit(`{"dependencies":[]}`, 400)
	edit(`{"title":"Edited","parent":{"id":"bd-aaa"}}`, 200)
	call("issue/dep/add", `{"source":{"id":"bd-ccc"},"target":{"id":"bd-bbb"}}`, 200)
	edit(`{"parent":{"id":"bd-ccc"}}`, 412)
	_, _, raw = ts.bdpSend(t, "GET", "/bd-bbb", "", map[string]string{"Accept": "application/json"})
	check(string(raw), `"parent":{"id":"bd-aaa"}`)
	check(string(raw), `"title":"Edited"`)
	call("issue/dep/add", `{"source":{"id":"bd-bbb"},"target":{"id":"bd-ccc"},"type":"parent-child"}`, 409)
	t.Run("label-applications", func(t *testing.T) {
		send(t, "core/create", `{"type":"Task","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-tags"},"body":{"title":"Tags"}}`, 200)
		const add = `{"refs":[{"id":"bd-tags"}],"labels":["red","blue"]}`
		values := func(method, body string) json.RawMessage {
			t.Helper()
			raw := send(t, "annotation/label/"+method, body, 200)
			var result struct {
				Outcome struct{ Value json.RawMessage }
			}
			if json.Unmarshal([]byte(raw), &result) != nil || len(result.Outcome.Value) == 0 {
				t.Fatal(raw)
			}
			return result.Outcome.Value
		}
		var pair []struct{ ID bdpRef }
		data := values("add", add)
		if json.Unmarshal(data, &pair) != nil || len(pair) != 2 || pair[0].ID.ID == "" || pair[1].ID.ID == pair[0].ID.ID || string(data) != string(values("add", add)) {
			t.Fatal(string(data))
		}
		read := func() string {
			code, _, raw := ts.bdpSend(t, "GET", "/bd-tags", "", map[string]string{"Accept": "application/json"})
			if code != 200 {
				t.Fatal(code)
			}
			return string(raw)
		}
		before := read()
		for _, label := range pair {
			if !strings.Contains(before, label.ID.ID) {
				t.Fatal(before)
			}
		}
		send(t, "annotation/label/add", `{"refs":[{"id":"bd-tags"},{"id":"bd-missing"}],"labels":["extra"]}`, 404)
		send(t, "annotation/label/remove", `{"refs":[{"id":"bd-tags"}],"labels":["red"],"prefix":"r"}`, 400)
		preview := values("rename", `{"oldLabel":"red","newLabel":"blue","dryRun":true}`)
		if !strings.Contains(string(preview), `"merged":1`) || read() != before {
			t.Fatal(string(preview))
		}
		values("rename", `{"oldLabel":"red","newLabel":"blue"}`)
		after := read()
		if strings.Contains(after, pair[0].ID.ID) || !strings.Contains(after, pair[1].ID.ID) {
			t.Fatal(after)
		}
		const remove = `{"refs":[{"id":"bd-tags"}],"prefix":"bl"}`
		if !strings.Contains(string(values("removeByPrefix", remove)), pair[1].ID.ID) || string(values("removeByPrefix", remove)) != "[]" {
			t.Fatal("wrong retirement")
		}
		if !strings.Contains(read(), `"labels":[]`) {
			t.Fatal(read())
		}
		if strings.Contains(string(values("add", add)), pair[0].ID.ID) {
			t.Fatal("retired ID reused")
		}
	})
	t.Run("annotation-timeline", func(t *testing.T) {
		send(t, "core/create", `{"type":"Task","authority":"`+testDomainAuthority(t, cfg, "Issue")+`","requestedId":{"kind":"exact","value":"bd-talk"},"body":{"title":"Discuss"}}`, 200)
		values := func(path, args string) json.RawMessage {
			t.Helper()
			raw := send(t, path, args, 200)
			var result struct {
				Outcome struct{ Value json.RawMessage }
			}
			if json.Unmarshal([]byte(raw), &result) != nil || len(result.Outcome.Value) == 0 {
				t.Fatalf("%s: %s", path, raw)
			}
			return result.Outcome.Value
		}
		const timeline = `{"ref":{"id":"bd-talk"}}`
		const payload = `{"target":{"id":"bd-talk"},"body":"same"}`
		send(t, "annotation/comment", `{"target":{"id":"bd-talk"},"body":"test","author":"someone-else"}`, 403)
		send(t, "annotation/comment", `{"target":{"id":"bd-absent"},"body":"test"}`, 404)
		if string(values("annotation/comments", timeline)) != "[]" {
			t.Fatal("unexpected initial timeline")
		}
		var ids []string
		for i := 0; i < 2; i++ {
			raw := values("annotation/comment", payload)
			var comment struct {
				ID   struct{ ID string }
				Body struct{ Body, Author string }
			}
			if json.Unmarshal(raw, &comment) != nil || comment.Body.Author == "" || comment.Body.Body != "same" || comment.ID.ID == "" {
				t.Fatal(string(raw))
			}
			ids = append(ids, comment.ID.ID)
			var a, b any
			status, _, got := ts.bdpSend(t, "GET", "/"+comment.ID.ID, "", map[string]string{"Accept": "application/json"})
			if status != 200 || json.Unmarshal(got, &a) != nil || json.Unmarshal(raw, &b) != nil || !reflect.DeepEqual(a, b) {
				t.Fatal("receipt differs from GET")
			}
		}
		if ids[0] == ids[1] {
			t.Fatal("collapsed duplicate content")
		}
		var timelineRows []struct{ ID struct{ ID string } }
		if json.Unmarshal(values("annotation/comments", timeline), &timelineRows) != nil || len(timelineRows) != 2 || timelineRows[0].ID.ID != ids[0] || timelineRows[1].ID.ID != ids[1] {
			t.Fatal(timelineRows)
		}
		var owner struct {
			Body struct{ Comments []struct{ ID string } }
		}
		status, _, got := ts.bdpSend(t, "GET", "/bd-talk", "", map[string]string{"Accept": "application/json"})
		if status != 200 || json.Unmarshal(got, &owner) != nil || len(owner.Body.Comments) != 2 || owner.Body.Comments[0].ID != ids[0] || owner.Body.Comments[1].ID != ids[1] {
			t.Fatal(string(got))
		}
	})

	t.Run("timestamp-instant", func(t *testing.T) {
		for _, key := range []string{"dueAt", "deferUntil", "startedAt"} {
			id := "bd-precise-" + strings.ToLower(key)
			check := func(raw, instant string) {
				t.Helper()
				assertReceipt(t, id, raw)
				var answer struct {
					Outcome struct {
						Value struct {
							Body     map[string]any
							Metadata map[string]any
						}
					}
				}
				if err := json.Unmarshal([]byte(raw), &answer); err != nil {
					t.Fatal(err)
				}
				value := answer.Outcome.Value
				if value.Body[key] != instant || value.Metadata[key] != "public" || strings.Contains(raw, "$bdp") {
					t.Fatalf("%s got %v metadata %v", key, value.Body[key], value.Metadata)
				}
			}
			raw := send(t, "core/create", `{"type":"issue/Task","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"title":"initial","`+key+`":"2099-03-04T05:06:07.123456+05:30"},"metadata":{"`+key+`":"public"}}`, 200)
			check(raw, "2099-03-03T23:36:07.123456Z")
			prefix := `{"target":{"id":"` + id + `"},"body":{"kind":"merge","value":{"` + key + `":"`
			for _, instant := range []string{"2099-03-04T05:06:08.987654321Z", "2099-03-04T05:06:08.000000001Z", "2099-03-04T05:06:08Z"} {
				raw = send(t, "core/update", prefix+instant+`"}},"metadata":{"kind":"merge","value":{"edit":true}}}`, 200)
				check(raw, instant)
				send(t, "core/update", prefix+`2099-02-29T12:00:00Z","title":"bad"}}}`, 400)
				assertReceipt(t, id, raw)
			}
		}
	})
	t.Run("upsert-absence", func(t *testing.T) {
		const base = `"target":{"id":"bd-upsert"}`
		const makeState = `,"type":"issue/Task","body":{"kind":"merge","value":{"title":"New","status":"open","priority":1}},"metadata":{"kind":"replace","value":{"attempt":1}}`
		const guard = `,"upsert":true,"ifAbsent":true`
		update := func(args string, code int) string {
			t.Helper()
			return send(t, "core/update", "{"+base+args+"}", code)
		}
		checkMissing := func() {
			t.Helper()
			if code, _, _ := ts.bdpSend(t, "GET", "/bd-upsert", "", nil); code != 404 {
				t.Errorf("unexpected target %d", code)
			}
		}
		for _, bad := range []string{`,"ifAbsent":true`, `,"upsert":false,"ifAbsent":true`, guard + `,"precondition":[]`, guard + `,"ifRevision":"r1"`, `,"ifAbsent":null`, `,"ifAbsent":"true"`} {
			raw := update(makeState+bad, 400)
			if strings.Contains(raw, `"outcome"`) || strings.Contains(raw, `"callId"`) || !strings.Contains(raw, "invalid-parameter") {
				t.Fatalf("not a bare problem %s", raw)
			}
			checkMissing()
		}
		update(makeState+`,"upsert":false`, 404)
		update(makeState+`,"upsert":true,"precondition":[]`, 404)
		update(guard+`,"body":{"kind":"merge","value":{"title":"no type"}}`, 400)
		update(guard+`,"type":"issue/Task","body":{"kind":"jsonpatch","operations":[{"op":"add","path":"/title","value":"no"}]}`, 400)
		checkMissing()
		first := update(makeState+guard, 200)
		assertReceipt(t, "bd-upsert", first)
		if !strings.Contains(first, `"attempt":1`) {
			t.Fatal(first)
		}
		for _, arg := range []string{guard, guard + strings.ReplaceAll(makeState, "New", "Wrong")} {
			rejected := update(arg, 412)
			if !strings.Contains(rejected, "precondition-failed") || !strings.Contains(rejected, `"outcome"`) {
				t.Fatal(rejected)
			}
			assertReceipt(t, "bd-upsert", first)
		}
		edit := update(`,"ifAbsent":false,"body":{"kind":"merge","value":{"title":"Edited"}}`, 200)
		assertReceipt(t, "bd-upsert", edit)
		if !strings.Contains(edit, `"title":"Edited"`) {
			t.Fatal(edit)
		}
		assertReceipt(t, "bd-upsert", update(`,"upsert":true,"body":{"kind":"merge","value":{"title":"Live"}}`, 200))
		memory := `{"target":{"id":"notes/upsert"},"type":"memory/Memory","upsert":true,"body":{"kind":"replace","value":{"title":"Fresh","body":"data"}}}`
		assertReceipt(t, "notes/upsert", send(t, "core/update", memory, 200))
	})
	t.Run("issue-retirement", func(t *testing.T) {
		for _, id := range []string{"bd-source", "bd-destination"} {
			send(t, "core/create", `{"type":"issue/Task","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"title":"retirement"}}`, 200)
		}
		const pair = `{"source":{"id":"bd-source"},"target":{"id":"bd-destination"}`
		const target = `{"target":{"id":"bd-destination"}`
		get := func(id string, want int) string {
			t.Helper()
			code, _, body := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
			if code != want {
				t.Fatalf("GET %s: %d %.300s", id, code, body)
			}
			return string(body)
		}
		for _, kind := range []string{"related", "blocks", "parent-child"} {
			send(t, "core/delete", target+`,"dryRun":true}`, 200)
			send(t, "issue/dep/add", pair+`,"type":"`+kind+`"}`, 200)
			source, dest := get("bd-source", 200), get("bd-destination", 200)
			for _, flags := range []string{"", `,"dryRun":true`, `,"cascade":true`, `,"cascade":true,"dryRun":true`} {
				raw := send(t, "core/delete", target+flags+"}", 409)
				if !strings.Contains(raw, "referential-integrity") || source != get("bd-source", 200) || dest != get("bd-destination", 200) {
					t.Fatal(raw)
				}
			}
			send(t, "issue/dep/remove", pair+"}", 200)
		}
		send(t, "issue/dep/add", pair+"}", 200)
		send(t, "annotation/label/add", `{"refs":[{"id":"bd-source"}],"labels":["attached"]}`, 200)
		const owner = `{"target":{"id":"bd-source"}`
		check := func(flags string, n int, dry bool) {
			t.Helper()
			var reply struct {
				Outcome struct {
					Value struct {
						Affected                []bdpRef
						CascadeRequired, DryRun bool
					}
				}
			}
			raw := send(t, "core/delete", owner+flags+"}", 200)
			if err := json.Unmarshal([]byte(raw), &reply); err != nil {
				t.Fatal(err)
			}
			v := reply.Outcome.Value
			if len(v.Affected) != n || v.Affected[0].ID != "bd-source" || !v.CascadeRequired || v.DryRun != dry {
				t.Fatal(raw)
			}
			seen := map[string]bool{}
			for _, ref := range v.Affected {
				if seen[ref.ID] || ref.Rev != "" || ref.ID == "bd-destination" {
					t.Fatal(raw)
				}
				seen[ref.ID] = true
				if dry {
					get(ref.ID, 200)
				} else {
					get(ref.ID, 404)
				}
			}
		}
		check(`,"dryRun":true`, 2, true)
		send(t, "annotation/comment", `{"target":{"id":"bd-source"},"body":"late attachment"}`, 200)
		send(t, "core/delete", owner+"}", 409)
		check(`,"dryRun":true,"cascade":true`, 3, true)
		check(`,"cascade":true`, 3, false)
		if strings.Contains(get("bd-destination", 200), "bd-source") {
			t.Fatal("retired source still visible in inverse")
		}
		if !strings.Contains(send(t, "core/delete", target+"}", 200), `"cascadeRequired":false`) {
			t.Fatal("unexpected cascade")
		}
		get("bd-destination", 404)
	})
	t.Run("domain-reads", func(t *testing.T) {
		for _, id := range []string{"bd-first", "bd-second"} {
			send(t, "core/create", `{"type":"issue/Task","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"title":"needle `+id+`"}}`, 200)
		}
		const where = `"where":{"kind":"all","of":[{"kind":"cond","condition":{"kind":"is-type","type":{"type":"issue/Issue"}}},{"kind":"cond","condition":{"kind":"matches","field":["body","title"],"pattern":"needle","using":"substring"}}]}`
		if raw := send(t, "stdlib/count", "{"+where+"}", 200); !strings.Contains(raw, `"value":2`) {
			t.Fatal(raw)
		}
		send(t, "memory/forget", `{"target":{"id":"bd-first"}}`, 400)
		if got := send(t, "stdlib/groupCount", "{"+where+`,"by":["body","ready"]}`, 200); !strings.Contains(got, `"value":[{"key":true,"count":2}]`) {
			t.Fatal(got)
		}
		if got := send(t, "stdlib/groupCount", "{"+where+`,"by":["body","absent"]}`, 200); !strings.Contains(got, `"value":[{"key":null,"count":2}]`) {
			t.Fatal(got)
		}
		send(t, "stdlib/groupCount", `{"by":["body"]}`, 400)
		send(t, "stdlib/groupCount", `{"by":[]}`, 400)
		send(t, "stdlib/count", `{"by":["type"]}`, 400)
		raw := send(t, "stdlib/query", "{"+where+`,"sort":[{"field":["id","id"],"direction":"desc"}],"limit":1}`, 200)
		if !strings.Contains(raw, "bd-second") || strings.Contains(raw, "bd-first") {
			t.Fatal(raw)
		}
		raw = send(t, "stdlib/search", "{"+where+`,"text":"NEEDLE","limit":1}`, 200)
		if !strings.Contains(raw, "bd-first") || strings.Contains(raw, "bd-second") {
			t.Fatal(raw)
		}
		send(t, "stdlib/query", "{"+where+`,"limit":0}`, 400)
		send(t, "stdlib/count", `{"scope":null}`, 400)
		for _, tc := range []struct{ name, args, reason string }{
			{"search", `{"text":"needle","mode":"semantic"}`, "search-mode-unsupported"},
			{"count", `{"where":{"kind":"any","of":[{"kind":"all","of":[]},{"kind":"via","edge":"parent"}]}}`, "query-capability-unsupported"},
			{"query", `{"where":{"kind":"cond","condition":{"kind":"matches","field":["body","title"],"pattern":"needle","using":"regex"}}}`, "match-mode-unsupported"},
			{"query", `{"where":{"kind":"cond"}}`, "malformed-query"},
		} {
			raw := send(t, "stdlib/"+tc.name, tc.args, 400)
			var problem struct {
				Code, StdlibReason, CallID string
				Outcome                    json.RawMessage
			}
			if json.Unmarshal([]byte(raw), &problem) != nil || problem.Code != "invalid-parameter" || problem.StdlibReason != tc.reason || problem.CallID != "" || problem.Outcome != nil {
				t.Fatal(raw)
			}
		}
		if raw := send(t, "stdlib/count", `{"where":{"kind":"all","of":[{"kind":"cond","condition":{"kind":"compare","op":"eq","field":["storageClass"],"value":"durable"}},{"kind":"cond","condition":{"kind":"matches","field":["body","title"],"pattern":"needle","using":"substring"}}]}}`, 200); !strings.Contains(raw, `"value":2`) {
			t.Fatal(raw)
		}
	})
	t.Run("domain-graph", func(t *testing.T) {
		for _, id := range []string{"bd-root", "bd-parent", "bd-other"} {
			send(t, "core/create", `{"type":"issue/Task","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"title":"node"}}`, 200)
		}
		send(t, "issue/dep/add", `{"source":{"id":"bd-root"},"target":{"id":"bd-parent"},"type":"parent-child"}`, 200)
		send(t, "issue/dep/add", `{"source":{"id":"bd-root"},"target":{"id":"bd-other"},"type":"related"}`, 200)
		const prefix = `{"roots":[{"id":"bd-root"}]`
		check := func(args string, n int, ptr string) {
			t.Helper()
			raw := send(t, "stdlib/graph", args, 200)
			var got struct {
				Outcome struct {
					Value struct {
						Nodes []struct {
							Resource bdpRepID
							Depth    int
						}
						Edges []domainEdge
					}
				}
			}
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatal(err)
			}
			v := got.Outcome.Value
			if len(v.Nodes) != n || len(v.Edges) != n-1 || v.Nodes[0].Depth != 0 || !strings.Contains(raw, ptr) {
				t.Fatal(raw)
			}
			for _, e := range v.Edges {
				if e.Source.ID != "bd-root" || (e.Target.ID == "bd-parent" && e.Pointer != "/parent") || (e.Target.ID == "bd-other" && e.Type != "dependencies/target") {
					t.Fatal(raw)
				}
			}
		}
		check(prefix+"}", 3, "/dependencies/0/target")
		check(prefix+`,"depth":0}`, 1, "bd-root")
		check(prefix+`,"edgeTypes":["parent"]}`, 2, "/parent")
		check(`{"roots":[{"id":"bd-parent"}],"direction":"in","edgeTypes":["parent"]}`, 2, "bd-root")
		check(`{"roots":[{"id":"bd-root"},{"id":"bd-other"}],"direction":"both","depth":2}`, 3, "bd-parent")
		selected := send(t, "stdlib/graph", prefix+`,"select":{"include":["/body/title"]},"rootSelect":{}}`, 200)
		if strings.Count(selected, `"representation":`) != 3 || strings.Count(selected, `"title":"node"`) != 3 || strings.Count(selected, `"dependencies":`) != 1 {
			t.Fatal(selected)
		}
		for _, more := range []string{`"select":{"expand":["/parent"]}`, `"edgeTypes":["kind"]`, `"depth":-1`} {
			if raw := send(t, "stdlib/graph", prefix+","+more+"}", 400); strings.Contains(raw, `"outcome"`) {
				t.Fatal(raw)
			}
		}
		send(t, "stdlib/graph", `{"roots":[{"id":"bd-nonexistent"}]}`, 404)
	})
	t.Run("citation-projection", func(t *testing.T) {
		send(t, "core/create", `{"type":"issue/Task","requestedId":{"kind":"exact","value":"bd-cited"},"body":{"title":"target"}}`, 200)
		send(t, "core/create", `{"type":"memory/Memory","requestedId":{"kind":"exact","value":"citation"},"body":{"title":"source","body":"text"}}`, 200)
		check := func(path, root, id string) {
			t.Helper()
			raw := send(t, "memory/"+path, `{"root":{"id":"`+root+`"}}`, 200)
			var result struct{ Outcome struct{ Value []any } }
			var get any
			status, _, data := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
			if json.Unmarshal([]byte(raw), &result) != nil || status != 200 || json.Unmarshal(data, &get) != nil || !reflect.DeepEqual(result.Outcome.Value, []any{get}) {
				t.Fatalf("list %s GET %s", raw, data)
			}
		}
		for _, pair := range [][2]string{{"citation", "bd-cited"}, {"bd-cited", "citation"}} {
			send(t, "memory/reference", `{"source":{"id":"`+pair[0]+`"},"referent":{"id":"`+pair[1]+`"}}`, 200)
			check("references", pair[0], pair[1])
			check("referenced-by", pair[1], pair[0])
		}
		send(t, "core/delete", `{"target":{"id":"bd-cited"}}`, 200)
		for _, path := range []string{"references", "referenced-by"} {
			raw := send(t, "memory/"+path, `{"root":{"id":"citation"}}`, 200)
			if !strings.Contains(raw, `"value":[]`) {
				t.Fatal(raw)
			}
		}
	})
}

func TestEmbeddedRC7Restore(t *testing.T) { runRC7Restore(t, false) }
func TestGraphServerRestore(t *testing.T) { runRC7Restore(t, true) }

func runRC7Restore(t *testing.T, index bool) {
	cfg, _ := rc7DependencyConfig(t, index)
	cfg.GenericImport = true
	ts := newTestServer(t, cfg)
	t.Run("binding", func(t *testing.T) {
		status, _, raw := ts.bdpSend(t, "GET", "/"+importMemberID, "", nil)
		if status != 200 || !VerifiedRC7Operation(importMemberID, raw) || VerifiedRC7Operation(importMemberID, json.RawMessage(strings.Replace(string(raw), "dryRun", "apply", 1))) {
			t.Fatalf("unexpected import operation %d %.300s", status, raw)
		}
		status, _, fault := ts.bdpSend(t, "POST", "/"+importMemberID+"/-/call", `{"arguments":{}}`, nil)
		bdpExpect(t, "import Call", status, fault, 405, "capability-not-supported")
	})
	const begin = `{"kind":"export-begin","scope":"https://source.invalid/","cursor":"cut"}` + "\n"
	const end = `{"kind":"export-end","count":4}` + "\n"
	issue := testDomainAuthority(t, cfg, "Issue")
	memory := testDomainAuthority(t, cfg, "Memory")
	task := func(id, title, deps string) string {
		return `{"id":{"id":"` + id + `"},"authority":"` + issue + `","type":"Task","body":{"title":"` + title + `","pinned":false,"priority":2,"status":"open","ready":true,"dependencies":` + deps + `}}` + "\n"
	}
	a := task("bd-source", "before", `[{"kind":"blocks","target":{"id":"bd-target"}}]`)
	b := task("bd-target", "target", "[]")
	m := `{"id":{"id":"notes/a"},"authority":"` + memory + `","type":"Memory","metadata":{"n":9007199254740993},"body":{"body":"a","title":"first","supersededBy":{"id":"notes/b"},"current":{"id":"wrong"}}}` + "\n"
	n := `{"id":{"id":"notes/b"},"authority":"` + memory + `","type":"Memory","body":{"body":"b","title":"last"}}` + "\n"
	data := begin + a + m + b + n + end
	send := func(query, body string, status int) bdpbead.RestoreReport {
		t.Helper()
		code, _, raw := ts.bdpSend(t, "POST", "/-/import"+query, body, map[string]string{"Content-Type": "application/jsonl"})
		if code != status {
			t.Fatalf("import %s got %d want %d: %.300s", query, code, status, raw)
		}
		var report bdpbead.RestoreReport
		if status == 200 && (ValidateImportReport(raw) != nil || json.Unmarshal(raw, &report) != nil) {
			t.Fatal(string(raw))
		}
		return report
	}
	get := func(id string, want int) string {
		t.Helper()
		code, _, raw := ts.bdpSend(t, "GET", "/"+id, "", map[string]string{"Accept": "application/json"})
		if code != want {
			t.Fatalf("%s got %d want %d %.300s", id, code, want, raw)
		}
		return string(raw)
	}
	var caps struct {
		Body struct {
			Basis struct {
				Import struct{ History, Atomic *bool }
			}
		}
	}
	rawCaps := get("sys/capabilities", 200)
	if json.Unmarshal([]byte(rawCaps), &caps) != nil || caps.Body.Basis.Import.Atomic == nil || !*caps.Body.Basis.Import.Atomic || caps.Body.Basis.Import.History == nil || *caps.Body.Basis.Import.History {
		t.Fatal(rawCaps)
	}
	send("", begin+a, 400)
	send("", strings.Replace(data, `"cursor":"cut"`, `"cursor":"cut","history":true`, 1), 501)
	send("?dryRun=1", data, 400)
	send("?conflict=skip&conflict=replace", data, 400)
	send("", begin+a+m+task("bd-target", "target", `[{"kind":"blocks","target":{"id":"bd-source"}}]`)+n+end, 412)
	send("", strings.Replace(data, `"title":"last"`, `"title":"last","supersededBy":{"id":"notes/a"}`, 1), 409)
	if r := send("?dryRun=true", data, 200); r.Created != 4 || r.Imported != 4 {
		t.Fatal(r)
	}
	for _, id := range []string{"bd-source", "bd-target", "notes/a", "notes/b"} {
		get(id, 404)
	}
	if r := send("?dryRun=false", data, 200); r.Created != 4 || r.Imported != 4 {
		t.Fatal(r)
	}
	first := get("bd-source", 200)
	if !strings.Contains(first, `"ready":false`) || !strings.Contains(first, `"blockedByCount":1`) {
		t.Fatal(first)
	}
	saved := get("notes/a", 200)
	if !strings.Contains(saved, `"current":{"id":"notes/b"}`) || !strings.Contains(saved, `9007199254740993`) {
		t.Fatal(saved)
	}
	if r := send("", data, 200); r.Unchanged != 4 || r.Imported != 0 {
		t.Fatal(r)
	}
	code, _, raw := ts.bdpSend(t, "GET", "/-/export", "", map[string]string{"Accept": "application/jsonl"})
	if code != 200 {
		t.Fatal(code)
	}
	if r := send("", string(raw), 200); r.Unchanged != 4 {
		t.Fatal(r)
	}
	changed := strings.Replace(data, "before", "after", 1)
	if r := send("", changed, 200); len(r.Conflicts) != 1 || r.Conflicts[0].Ordinal != 1 || r.Imported != 0 {
		t.Fatal(r)
	}
	if r := send("?conflict=skip", changed, 200); r.Skipped != 1 || r.Unchanged != 3 {
		t.Fatal(r)
	}
	if r := send("?conflict=replace&dryRun=true", changed, 200); r.Updated != 1 || r.Unchanged != 3 {
		t.Fatal(r)
	}
	if get("bd-source", 200) != first {
		t.Fatal("preview changed source")
	}
	if r := send("?conflict=replace", changed, 200); r.Updated != 1 || r.Unchanged != 3 {
		t.Fatal(r)
	}
	if got := get("bd-source", 200); !strings.Contains(got, `"title":"after"`) {
		t.Fatal(got)
	}

	t.Run("annotation-relationships", func(t *testing.T) {
		comment := func(id, owner, parent string) string {
			reply := ""
			if parent != "" {
				reply = `,"inReplyTo":{"id":"` + parent + `"}`
			}
			return `{"id":{"id":"` + id + `"},"authority":"` + annotationProfileAuthority + `","type":"Comment","body":{"target":{"id":"` + owner + `"},"author":"amy","body":"reply"` + reply + `}}` + "\n"
		}
		label := `{"id":{"id":"label-a"},"authority":"` + annotationProfileAuthority + `","type":"Label","body":{"target":{"id":"notes/a"},"name":"red"}}` + "\n"
		sendAs := func(rows []string, query string, want int) {
			t.Helper()
			input := begin + strings.Join(rows, "") + fmt.Sprintf("{\"kind\":\"export-end\",\"count\":%d}\n", len(rows))
			got, _, raw := ts.bdpSend(t, "POST", "/-/import"+query, input, map[string]string{"Content-Type": "application/jsonl", "BDP-Provenance": `{"principals":[{"id":"amy"}]}`})
			if got != want {
				t.Fatalf("import got %d want %d: %.300s", got, want, raw)
			}
		}
		root := comment("reply-z", "bd-source", "")
		child := comment("reply-a", "bd-source", "reply-z")
		initial := get("bd-source", 200)
		for _, bad := range [][]string{
			{comment("wrong", "bd-target", "reply-z"), root},
			{comment("wrong", "bd-source", "wrong")},
			{comment("wrong", "bd-source", "missing")},
			{comment("wrong", "bd-source", "notes/a")},
			{comment("wrong", "bd-source", "loop"), comment("loop", "bd-source", "wrong")},
		} {
			sendAs(append([]string{label}, bad...), "", 409)
			for _, id := range []string{"wrong", "loop", "label-a", "reply-z"} {
				get(id, 404)
			}
			if get("bd-source", 200) != initial {
				t.Fatal("failed restore changed comment owner")
			}
		}
		good := []string{child, comment("reply-to-label", "label-a", ""), comment("reply-note", "notes/a", ""), label, root}
		sendAs(good, "?dryRun=true", 200)
		get("label-a", 404)
		get("reply-z", 404)
		sendAs(good, "", 200)
		sendAs(good, "", 200)
		if got := get("bd-source", 200); !strings.Contains(got, `"comments":[{"id":"reply-z"},{"id":"reply-a"}]`) {
			t.Fatal(got)
		}
		for id, target := range map[string]string{"reply-note": "notes/a", "reply-to-label": "label-a"} {
			if got := get(id, 200); !strings.Contains(got, `"target":{"id":"`+target+`"}`) {
				t.Fatal(got)
			}
		}
		if got := get("label-a", 200); !strings.Contains(got, `"target":{"id":"notes/a"}`) {
			t.Fatal(got)
		}
	})
}

func TestEmbeddedRC7CallMedia(t *testing.T) {
	cfg, _ := rc7DependencyConfig(t, false)
	ts := newTestServer(t, cfg)
	const js = "application/json"
	const jl = "application/jsonl"
	const sse = "text/event-stream"
	const md = "text/markdown"
	send := func(path, args, media, accept string, want int) string {
		t.Helper()
		headers := map[string]string{"Accept": accept}
		if media != "" {
			headers["Content-Type"] = media
		}
		status, h, raw := ts.bdpSend(t, "POST", "/sys/packages/"+path+"/-/call", `{"causedBy":"seed","arguments":`+args+`}`, headers)
		if status != want {
			t.Fatalf("%s %s %s got %d want %d %.250s", path, media, accept, status, want, raw)
		}
		if want == 200 {
			if !strings.HasPrefix(h.Get("Content-Type"), accept) || !strings.Contains(strings.Join(h.Values("Vary"), ","), "Accept") {
				t.Fatalf("headers %v", h)
			}
		} else if want == 406 || want == 415 {
			obj := bdpJSON(t, raw)
			if obj["outcome"] != nil || obj["callId"] != nil || obj["code"] != map[int]string{415: "unsupported-media-type", 406: "not-acceptable"}[want] {
				t.Fatal(string(raw))
			}
		}
		return string(raw)
	}
	get := func() string {
		code, _, raw := ts.bdpSend(t, "GET", "/bd-media", "", map[string]string{"Accept": js})
		if code == 404 {
			return ""
		}
		if code != 200 {
			t.Fatal(code, string(raw))
		}
		return string(raw)
	}
	writes := []struct{ op, args string }{
		{"core/create", `{"type":"issue/Task","requestedId":{"kind":"exact","value":"bd-media"},"body":{"title":"A*B","priority":2,"status":"open"}}`},
		{"core/update", `{"target":{"id":"bd-media"},"body":{"kind":"merge","value":{"title":"second"}}}`},
		{"core/delete", `{"target":{"id":"bd-media"},"dryRun":false,"cascade":false}`},
	}
	for _, write := range writes {
		before := get()
		for _, media := range []string{"", "text/plain", jl} {
			for _, accept := range []string{js, "image/png"} {
				send(write.op, write.args, media, accept, 415)
				if get() != before {
					t.Fatal("write despite unsupported media", write.op)
				}
			}
		}
		send(write.op, write.args, js, "image/png", 406)
		if get() != before {
			t.Fatal("write despite unacceptable response")
		}
		send(write.op, write.args, "application/json; charset=UTF-8", js, 200)
		if after := get(); after == before || (after == "") != (write.op == "core/delete") {
			t.Fatal(write.op, after)
		}
		if write.op != "core/create" {
			continue
		}
		query := `{"where":{"kind":"cond","condition":{"kind":"is-type","type":{"type":"Task","authority":"` + testDomainAuthority(t, cfg, "Issue") + `"}}}}`
		if got := send("stdlib/count", query, js, md, 200); strings.TrimSpace(got) != "1" {
			t.Fatal(got)
		}
		for _, format := range []string{jl, sse} {
			send("stdlib/count", query, js, format, 406)
		}
		for op, args := range map[string]string{"stdlib/query": query, "core/list": "{}"} {
			send(op, args, "text/plain", "image/png", 415)
			doc := send(op, args, js, md, 200)
			if !strings.Contains(doc, "- [A\\*B]("+ts.base+BDPMountPath+"/bd-media)") || strings.Contains(doc, "callId") {
				t.Fatalf("%.200s", doc)
			}
			var result struct {
				Outcome struct{ Value []json.RawMessage }
			}
			if json.Unmarshal([]byte(send(op, args, js, js, 200)), &result) != nil || len(result.Outcome.Value) == 0 {
				t.Fatal("missing result")
			}
			for _, format := range []string{jl, sse} {
				raw := send(op, args, js, format, 200)
				records := strings.Split(raw, "\n")
				if format == sse {
					if !strings.HasSuffix(raw, "\n\n") {
						t.Fatal("missing final event delimiter")
					}
					records = strings.Split(strings.TrimSuffix(raw, "\n\n"), "\n\n")
					for i, rec := range records {
						prefix := "data: "
						if i == 0 {
							prefix = "event: start\n" + prefix
						} else if i == len(records)-1 {
							prefix = "event: reply\n" + prefix
						}
						if !strings.HasPrefix(rec, prefix) {
							t.Fatal(rec)
						}
						records[i] = strings.TrimPrefix(rec, prefix)
					}
				}
				if len(records) != len(result.Outcome.Value)+2 {
					t.Fatal("framing", len(records))
				}
				for i, row := range result.Outcome.Value {
					if !reflect.DeepEqual(bdpJSON(t, []byte(records[i+1])), bdpJSON(t, row)) {
						t.Fatal("row mismatch", i)
					}
				}
				var id string
				for _, control := range []string{records[0], records[len(records)-1]} {
					var message struct {
						CallID, Cause string
						Outcome       bdpSuccess
					}
					if json.Unmarshal([]byte(control), &message) != nil || message.CallID == "" || id != "" && id != message.CallID || message.Cause != "seed" || message.Outcome.Kind != "success" || string(message.Outcome.Value) != "null" {
						t.Fatal(control)
					}
					id = message.CallID
				}
			}
		}
	}
}

func TestEmbeddedRC7ShowMedia(t *testing.T) {
	cfg, _ := rc7DependencyConfig(t, false)
	ts := newTestServer(t, cfg)
	for _, fixture := range []struct{ id, typ, body string }{
		{"bd-task", "issue/Task", `{"title":"Visible","description":"Details","status":"open","priority":2}`},
		{"note", "memory/Memory", `{"title":"Visible","body":"Details"}`},
	} {
		data := fmt.Sprintf(`{"arguments":{"requestedId":{"kind":"exact","value":%q},"type":%q,"body":%s}}`, fixture.id, fixture.typ, fixture.body)
		if status, _, raw := ts.bdpSend(t, "POST", "/sys/packages/core/create/-/call", data, map[string]string{"Content-Type": "application/json"}); status != 200 {
			t.Fatalf("%d %s", status, raw)
		}
		for _, selector := range []string{"", "include", "omit"} {
			path := "/" + fixture.id
			if selector != "" {
				path += "?select=%7B%22" + selector + "%22%3A%5B%22%2Fbody%2Ftitle%22%5D%7D"
			}
			get := func(accept, media string) (string, string) {
				t.Helper()
				hdr := map[string]string{}
				if accept != "" {
					hdr["Accept"] = accept
				}
				code, h, raw := ts.bdpSend(t, "GET", path, "", hdr)
				if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), media) || !strings.Contains(strings.Join(h.Values("Vary"), ","), "Accept") || h.Get("ETag") == "" {
					t.Fatalf("%s %s %d %v", path, accept, code, h)
				}
				return string(raw), h.Get("ETag")
			}
			doc, dt := get("", "text/markdown")
			explicit, et := get("text/markdown", "text/markdown")
			machine, mt := get("application/json", "application/json")
			wildcard, wt := get("*/*", "application/json")
			if doc != explicit || dt != et || machine != wildcard || mt != wt || dt == mt || !json.Valid([]byte(machine)) || strings.Contains(doc, "Visible") != (selector != "omit") || strings.Contains(doc, "Details") != (selector != "include") {
				t.Fatal(path, doc, machine)
			}
			if status, _, _ := ts.bdpSend(t, "GET", path, "", map[string]string{"Accept": "application/json;q=0,text/markdown;q=0"}); status != 406 {
				t.Fatal("unacceptable", status)
			}
			if status, _, _ := ts.bdpSend(t, "GET", path, "", map[string]string{"If-None-Match": dt}); status != 304 {
				t.Fatal("validator", status)
			}
			if status, _, _ := ts.bdpSend(t, "GET", path, "", map[string]string{"If-None-Match": mt}); status != 200 {
				t.Fatal("cross format validator", status)
			}
		}
	}
}

func TestEmbeddedRC7DiscoveryMedia(t *testing.T) {
	cfg, _ := rc7DependencyConfig(t, false)
	ts := newTestServer(t, cfg)
	const js = "application/json"
	const md = "text/markdown"
	const lines = "application/jsonl"
	base := ts.base + BDPMountPath + "/"
	for _, path := range []string{"", "sys/capabilities", "-/operations", "-/types", "-/list"} {
		t.Run(path, func(t *testing.T) {
			list := path == "-/list"
			index := path == "-/types" || path == "-/operations"
			bodies := map[string]string{}
			for _, accept := range []string{js, "*/*", md, "", lines, "image/png"} {
				want := js
				switch accept {
				case md, "":
					if !list {
						want = md
					} else if accept == md {
						want = ""
					}
				case lines:
					if list || index {
						want = lines
					} else {
						want = ""
					}
				case "image/png":
					want = ""
				}
				hdr := map[string]string{}
				if accept != "" {
					hdr["Accept"] = accept
				}
				status, h, raw := ts.bdpSend(t, "GET", "/"+path, "", hdr)
				if want == "" {
					bdpExpect(t, accept, status, raw, 406, "not-acceptable")
					continue
				}
				if status != 200 || !strings.HasPrefix(h.Get("Content-Type"), want) || !strings.Contains(strings.Join(h.Values("Vary"), ","), "Accept") {
					t.Fatalf("%s %s %d %v", path, accept, status, h)
				}
				if earlier, seen := bodies[want]; seen && earlier != string(raw) {
					t.Fatal("inconsistent default or wildcard", path)
				}
				bodies[want] = string(raw)
				if path == "sys/capabilities" && !strings.Contains(h.Get("Link"), "<"+base+`>; rel="service"`) {
					t.Fatal(h)
				}
			}
			if path == "" {
				for _, link := range []string{"sys/capabilities", "-/operations", "-/types"} {
					if !strings.Contains(bodies[md], "]("+base+link+")") {
						t.Fatal(bodies[md])
					}
				}
			}
			if index {
				var rows []struct{ ID bdpRef }
				if err := json.Unmarshal([]byte(bodies[js]), &rows); err != nil || len(rows) == 0 {
					t.Fatal(err)
				}
				for _, row := range rows {
					if strings.Count(bodies[md], "]("+base+row.ID.ID+")") != 1 {
						t.Fatalf("missing or duplicate %s", row.ID.ID)
					}
				}
			}
		})
	}
	for _, path := range []string{"sys/packages/issue/Task", "sys/packages/core/list"} {
		status, h, _ := ts.bdpSend(t, "GET", "/"+path, "", map[string]string{"Accept": js})
		if status != 200 || !strings.Contains(h.Get("Link"), "<"+base+`>; rel="service"`) {
			t.Fatal(status, h)
		}
	}
}

func TestRC7GroupKeys(t *testing.T) {
	for _, set := range [][]json.Number{{"0", "-0", "0.00"}, {"1", "1.0", "10e-1", "0.01E+2"}, {"-12", "-12.00", "-120e-1"}} {
		a, err := countKey(set[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range set {
			b, err := countKey(n)
			if err != nil || a != b {
				t.Fatal(n, b, err)
			}
		}
	}
	seen := map[any]bool{}
	for _, v := range []any{false, "false", nil, "", json.Number("0"), json.Number("9007199254740992"), json.Number("9007199254740993"), json.Number("1e1000000000")} {
		k, err := countKey(v)
		if err != nil || seen[k] {
			t.Fatal(v, k, err)
		}
		seen[k] = true
	}
}
