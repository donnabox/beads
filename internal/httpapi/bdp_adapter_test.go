//go:build cgo

package httpapi

import (
	"encoding/json"
	"path/filepath"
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
	if len(cfg.domainOps) != 25 {
		t.Fatal("expected 18 Memory and seven dependency bindings")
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
	for _, id := range []string{"first", "next"} {
		call("core/create", `{"type":"Memory","authority":"`+cfg.domainOps[0].base.Authority+`","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"body":"content","title":"Memo"}}`, 200)
	}

	create := func(id, extra string, want int) {
		call("core/create", `{"type":"Policy","authority":"`+cfg.domainOps[0].base.Authority+`","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"body":"content","title":"Policy",`+extra+`}}`, want)
	}
	create("policy/a", `"references":[{"id":"first","scope":"https://other.invalid","rev":"r0"},{"id":"first"}]`, 200)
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
	call("memory/reference", `{"source":{"id":"first"},"referent":{"id":"next"}}`, 200)
	call("memory/references", `{"root":{"id":"first"}}`, 200)
	call("memory/referenced-by", `{"root":{"id":"next"}}`, 200)
	call("memory/requires", `{"dependent":{"id":"policy/a"},"dependency":{"id":"policy/b"}}`, 200)
	call("memory/requires", `{"dependent":{"id":"policy/b"},"dependency":{"id":"policy/a"}}`, 200)
	call("memory/subrequirement", `{"parent":{"id":"policy/a"},"child":{"id":"policy/b"}}`, 200)
	call("memory/subrequirement", `{"parent":{"id":"policy/b"},"child":{"id":"policy/a"}}`, 409)
	call("memory/subject-to", `{"subject":{"id":"first"},"constraint":{"id":"policy/a"}}`, 200)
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
	call("memory/supersede", args, 200)
	call("memory/supersede", args, 409)
	call("memory/supersede", `{"old":{"id":"next"},"new":{"id":"first"}}`, 409)
	call("memory/successor", `{"root":{"id":"first"}}`, 200)
	call("memory/supersedes", `{"root":{"id":"next"}}`, 200)
	code, _, raw := ts.bdpSend(t, "GET", "/first", "", nil)
	if code != 200 || !strings.Contains(string(raw), `"current":{"id":"next"}`) {
		t.Fatal(string(raw))
	}
	for _, dry := range []string{"true", "false"} {
		raw := call("core/delete", `{"target":{"id":"next"},"dryRun":`+dry+`}`, 409)
		if !strings.Contains(raw, "referential-integrity") {
			t.Fatal(raw)
		}
	}
	create("policy/c", `"references":[{"id":"first"}]`, 200)
	call("memory/reference", `{"source":{"id":"first"},"referent":{"id":"policy/c"}}`, 200)
	call("core/delete", `{"target":{"id":"policy/c"},"dryRun":true}`, 200)
	call("core/delete", `{"target":{"id":"policy/c"},"dryRun":false}`, 200)
	if b, err := ws.Read(ctx, "first", ""); err != nil || !strings.Contains(string(b.Body["references"]), "policy/c") {
		t.Fatal("lost ordinary reference", b, err)
	}
	if raw := call("memory/references", `{"root":{"id":"first"}}`, 200); strings.Contains(raw, "policy/c") || !strings.Contains(raw, "next") {
		t.Fatal(raw)
	}

	// Include a product ID sorting after the system namespace.
	call("core/create", `{"type":"Memory","authority":"`+cfg.domainOps[0].base.Authority+`","requestedId":{"kind":"exact","value":"zzz"},"body":{"body":"last","title":"Late"}}`, 200)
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

}
func TestEmbeddedRC7Dependencies(t *testing.T) { runRC7Dependencies(t, false) }
func TestGraphServerDependencies(t *testing.T) { runRC7Dependencies(t, true) }
func runRC7Dependencies(t *testing.T, index bool) {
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
	if len(cfg.domainOps) != 25 {
		t.Fatal("expected 18 Memory and seven dependency bindings")
	}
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
	for _, id := range []string{"bd-aaa", "bd-bbb", "bd-ccc"} {
		call("core/create", `{"type":"Task","authority":"`+cfg.domainOps[18].base.Authority+`","requestedId":{"kind":"exact","value":"`+id+`"},"body":{"title":"Work"}}`, 200)
	}
	call("memory/remember", `{"key":{"id":"notes/one"},"title":"Notes"}`, 200)
	call("memory/reference", `{"source":{"id":"bd-aaa"},"referent":{"id":"notes/one"}}`, 200)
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
			call("issue/dep/add", pair+`,"type":"`+tag+`"}`, 200)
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
			call("issue/dep/remove", pair+"}", 200)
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
	code, _, raw := ts.bdpSend(t, "GET", "/bd-bbb", "", nil)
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
	_, _, raw = ts.bdpSend(t, "GET", "/bd-bbb", "", nil)
	check(string(raw), `"parent":{"id":"bd-aaa"}`)
	check(string(raw), `"title":"Edited"`)
	call("issue/dep/add", `{"source":{"id":"bd-bbb"},"target":{"id":"bd-ccc"},"type":"parent-child"}`, 409)
}
