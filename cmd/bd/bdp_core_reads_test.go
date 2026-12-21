package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestCoreReadGET(t *testing.T) {
	const selectJSON = `{"omit":["/body/x y"]}`
	seen := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.URL.Path + "@" + r.URL.Query().Get("revision")
		if r.URL.Query().Get("select") != selectJSON {
			t.Errorf("selector: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/gone" || r.URL.Query().Get("revision") == "missing" {
			status := 404
			if r.URL.Path == "/gone" {
				status = 410
			}
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"status":%d,"code":"resource-not-found"}`, status)
			return
		}
		_, _ = fmt.Fprint(w, `{"id":{"id":"issues/a","rev":"r1"},"type":"issue/task","body":{}}`)
	}))
	defer server.Close()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := httpclient.Dial(httpclient.Target{BaseURL: base, Protocol: "bdp", V0NotOffered: true}, httpclient.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	hit := wire.Ref{ID: "issues/a", Rev: "r1"}
	var out bytes.Buffer
	refs := []wire.Ref{hit, {ID: "issues/b", Rev: "missing"}, hit, {ID: "gone"}}
	if err := coreShow(t.Context(), conn, &out, "json", server.URL, refs, json.RawMessage(selectJSON)); err != nil {
		t.Fatal(err)
	}
	var got []struct {
		ID, Ref wire.Ref
		Status  int
	}
	if json.Unmarshal(out.Bytes(), &got) != nil || len(got) != 4 || got[0].ID != hit || got[1].Ref != refs[1] || got[1].Status != 404 || got[2].ID != hit || got[3].Status != 410 {
		t.Fatal(out.String())
	}
	if len(seen) != 4 {
		t.Fatalf("got %d requests", len(seen))
	}
	for _, ref := range refs {
		if v := <-seen; v != "GET /"+ref.ID+"@"+ref.Rev {
			t.Fatal(v)
		}
	}
}

func TestCoreReadBinding(t *testing.T) {
	cat, err := bdpcatalog.CoreWrites()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"show", "list"} {
		op := cat.Op("core/" + name)
		if op == nil {
			t.Fatal(name)
		}
		data := bytes.Replace(op.Member, []byte("sys/packages/core/"), []byte("sys/packages/rebound/"), 1)
		read, err := installedCoreRead(data)
		if err != nil || read == nil || read.Path != "sys/packages/rebound/"+name {
			t.Fatalf("%s %v %v", name, read, err)
		}
		if name == "list" && (read.Limits == nil || read.Limits.MaxLimit == nil || *read.Limits.MaxLimit != 1000) {
			t.Fatal("missing maxLimit")
		}
		other := bytes.Replace(data, []byte(bdpcatalog.CoreAuthorityID), []byte("https://example.org/elsewhere"), 1)
		if r, err := installedCoreRead(other); err != nil || r != nil {
			t.Fatalf("unrelated %s classified as Core", name)
		}
	}
}

func TestCoreReadLimits(t *testing.T) {
	for _, bad := range []string{`{"sort":null}`, `{"conditions":["other"]}`, `{"maxLimit":-1}`, `{"sort":0}`, `{"unknown":true}`} {
		if _, err := parseCoreLimits(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	l, err := parseCoreLimits(json.RawMessage(`{"conditions":["not","missing"],"sort":false,"selector":false,"maxLimit":0}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []wire.CallArgument{arg("limit", 1), arg("sort", []any{}), arg("select", map[string]any{}), arg("where", json.RawMessage(`[{"kind":"not","condition":{"kind":"compare"}}]`))} {
		if err := l.check([]wire.CallArgument{a}); err == nil {
			t.Errorf("accepted %+v", a)
		}
	}
	if err := l.check([]wire.CallArgument{arg("limit", 0), arg("where", json.RawMessage(`[{"kind":"not","condition":{"kind":"missing","field":["id"]}}]`))}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.nativeArgs(bdproute.Input{Command: "list", Flags: map[string][]string{"status": {"open"}}}); err == nil {
		t.Fatal("lost explicit status")
	}
	full := coreListLimits{}
	args, err := full.nativeArgs(bdproute.Input{Command: "list", Flags: map[string][]string{"limit": {"0"}, "status": {"open"}}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(args)
	if !strings.Contains(string(raw), `"type":"issue/issue"`) || !strings.Contains(string(raw), `"name":"limit","value":0`) || !strings.Contains(string(raw), `"value":"open"`) {
		t.Fatal(string(raw))
	}
}

func TestCoreReadExportFilter(t *testing.T) {
	filter := func() bdproute.Condition {
		return bdproute.Condition{"kind": "is-type", "type": map[string]any{"type": "issue"}}
	}
	where := []bdproute.Condition{filter(), filter()}
	in := bdproute.Input{Command: "export"}
	coreIssueFilter(in, where)
	typ := func(i int) any { return where[i]["type"].(map[string]any)["type"] }
	if typ(0) != "issue/issue" || typ(1) != "issue" {
		t.Fatal(where)
	}
	in.Flags = map[string][]string{"all": {"true"}}
	coreIssueFilter(in, where[1:])
	if typ(1) != "issue" {
		t.Fatal(where)
	}
}

func TestStdlibReadBinding(t *testing.T) {
	cat, err := bdpcatalog.StdlibReads()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"query", "count", "search", "graph"} {
		op := cat.Op("stdlib/" + name)
		raw := bytes.Replace(op.Member, []byte("sys/packages/stdlib/"+name), []byte("sys/packages/alternate/another"), 1)
		read, err := installedRead(raw, true)
		if err != nil || read == nil || read.Path != "sys/packages/alternate/another" {
			t.Fatalf("%s %v %v", name, read, err)
		}
		bad := bytes.ReplaceAll(raw, []byte(op.Revision), []byte("other"))
		if _, err := installedRead(bad, true); err == nil {
			t.Errorf("accepted unverified %s revision", name)
		}
	}
}

func TestCoreModelBinding(t *testing.T) {
	for _, load := range []func() (*bdpcatalog.Catalog, error){bdpcatalog.CoreWrites, bdpcatalog.GenericCore} {
		cat, err := load()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"create", "update", "delete", "list", "show"} {
			raw := cat.Op("core/" + name).Member
			installed := bytes.Replace(raw, []byte("sys/packages/core/"+name), []byte("actions/42"), 1)
			foreign := bytes.Replace(installed, []byte(bdpcatalog.ModelAuthorityID), []byte("https://example.org/wrong"), 1)
			for _, qualified := range []bool{true, false} {
				members, err := operationDeclarations([]json.RawMessage{installed}, qualified)
				if err != nil || len(members) != 2 || members[0].MemberName != "bd" || members[1].installedID != "actions/42" || members[1].route != "core/"+name {
					t.Fatalf("projection %s qualified=%v: %v %v", name, qualified, members, err)
				}
			}
			if modelOperation(foreign) {
				t.Fatal("accepted wrong Model authority")
			}
			if name == "show" || name == "list" {
				read, err := installedCoreRead(installed)
				if err != nil || read == nil || read.Path != "actions/42" {
					t.Fatalf("%s: %v %v", name, read, err)
				}
				continue
			}
			op, path, err := installedCoreWriter(installed)
			if err != nil || path != "actions/42" || op != "core/"+name {
				t.Fatalf("%s: %v %v %v", name, path, op, err)
			}
			if op, _, _ := installedCoreWriter(foreign); op != "" {
				t.Fatal("wrong writer authority")
			}
		}
	}
}

func TestTypeRefWriterPin(t *testing.T) {
	cat, err := bdpcatalog.GenericCore()
	if err != nil {
		t.Fatal(err)
	}
	raw := cat.Op("core/create").Member
	forged := bytes.ReplaceAll(raw, []byte(bdpcatalog.GenericCoreRevision), []byte(bdpcatalog.CoreAuthorityRevision))
	if _, _, err := installedCoreWriter(forged); err == nil {
		t.Fatal("accepted URI writer under old revision")
	}
}

func TestTypeRefURIFlag(t *testing.T) {
	var schema liveSchema
	if err := json.Unmarshal([]byte(`{"anyOf":[{"$ref":"#/$defs/model.Authority"},{"type":"null"}],"$defs":{"model.Authority":{"$ref":"#/$defs/model.AbsoluteUri"},"model.AbsoluteUri":{"type":"string","format":"uri"}}}`), &schema); err != nil {
		t.Fatal(err)
	}
	kind := liveKind(&schema, schema.Defs)
	if kind != "uri" {
		t.Fatal(kind)
	}
	for _, arg := range []string{"urn:Example:A", `"urn:Example:A"`, "null"} {
		v, err := liveValue(kind, arg)
		got, _ := json.Marshal(v)
		if err != nil || string(got) != map[bool]string{true: "null", false: `"urn:Example:A"`}[arg == "null"] {
			t.Fatal(arg, string(got), err)
		}
	}
	schema.Defs["model.Authority"] = &liveSchema{Type: "object"}
	if liveKind(&schema, schema.Defs) == "uri" {
		t.Fatal("legacy authority accepted as URI")
	}
}

func TestCompatibleSignature(t *testing.T) {
	cat, err := bdpcatalog.CoreWrites()
	if err != nil {
		t.Fatal(err)
	}
	var member struct {
		Body struct{ Signature json.RawMessage }
	}
	if err = json.Unmarshal(cat.Op("core/delete").Member, &member); err != nil {
		t.Fatal(err)
	}
	want := member.Body.Signature
	var sig map[string]any
	if err = json.Unmarshal(want, &sig); err != nil {
		t.Fatal(err)
	}
	params := sig["parameters"].([]any)
	for _, param := range params {
		p := param.(map[string]any)
		delete(p, "metadata")
		if p["name"] == "cascade" || p["name"] == "dryRun" {
			p["type"] = map[string]any{"kind": "scalar", "of": "bool"}
		}
	}
	sig["creates"] = false
	check := func(label string, ok bool) {
		t.Helper()
		got, err := json.Marshal(sig)
		if err != nil {
			t.Fatal(err)
		}
		if compatibleSignature("core/delete", want, got) != ok {
			t.Errorf("%s: expected compatible=%t", label, ok)
		}
	}
	check("structural booleans", true)
	params[0], params[1] = params[1], params[0]
	check("order", false)
	params[0], params[1] = params[1], params[0]
	for _, change := range []struct {
		obj   map[string]any
		key   string
		value any
	}{
		{sig, "creates", "no"}, {sig, "success", nil}, {sig, "unknown", true},
		{params[0].(map[string]any), "name", "other"}, {params[0].(map[string]any), "required", false},
		{params[len(params)-1].(map[string]any), "type", map[string]any{"kind": "scalar", "of": "string"}},
	} {
		old, present := change.obj[change.key]
		change.obj[change.key] = change.value
		check(change.key, false)
		if present {
			change.obj[change.key] = old
		} else {
			delete(change.obj, change.key)
		}
	}
}

func TestCoreReadDeletePreviewWithoutHints(t *testing.T) {
	cat, err := bdpcatalog.CoreWrites()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err = json.Unmarshal(cat.Op("core/delete").Member, &m); err != nil {
		t.Fatal(err)
	}
	params := m["body"].(map[string]any)["signature"].(map[string]any)["parameters"].([]any)
	for _, param := range params {
		delete(param.(map[string]any), "metadata")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, qualified := range []bool{true, false} {
		rows, err := operationDeclarations([]json.RawMessage{raw}, qualified)
		if err != nil || len(rows) != 2 || string(rows[1].hints["dryRun"].Default) != "true" {
			t.Fatalf("qualified=%t: missing safe default, err=%v", qualified, err)
		}
	}
}

func TestCoreReadNativeQueryDomain(t *testing.T) {
	task := bdproute.Expr{Kind: "test", Field: "type", Op: "=", Value: "task"}
	priority := bdproute.Expr{Kind: "test", Field: "priority", Op: "=", Value: "1"}
	for _, tc := range []struct {
		name     string
		expr     bdproute.Expr
		keepRoot bool
	}{
		{"explicit", task, false},
		{"conjunction", bdproute.Expr{Kind: "and", Of: []bdproute.Expr{priority, task}}, false},
		{"disjunction", bdproute.Expr{Kind: "or", Of: []bdproute.Expr{priority, task}}, true},
		{"negative", bdproute.Expr{Kind: "not", Of: []bdproute.Expr{task}}, true},
		{"untyped", priority, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := bdproute.Lower(bdproute.Input{Command: "query", Query: &tc.expr}, stdlibReadProfile())
			if err != nil {
				t.Fatal(err)
			}
			before := req.Query["of"].([]bdproute.Node)
			want := before
			if !tc.keepRoot {
				want = before[1:]
			}
			guard, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			stdlibQueryFrame(&req)
			got, err := json.Marshal(req.Query["of"])
			if err != nil {
				t.Fatal(err)
			}
			guard = bytes.Replace(guard, []byte(`"type":"issue"`), []byte(`"type":"issue/issue"`), 1)
			if !bytes.Equal(guard, got) {
				t.Fatalf("want %s, got %s", guard, got)
			}
		})
	}
}

func TestCoreMarkdownGET(t *testing.T) {
	const doc = "# Service title\n\n  1. exact spacing\n\n"
	const selector = `{"include":["/body/title"]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Query().Get("select") != selector {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		wants := strings.Contains(r.Header.Get("Accept"), "text/markdown")
		if wants != (r.URL.Query().Get("revision") == "") {
			t.Errorf("unexpected Accept %s for %s", r.Header.Get("Accept"), r.URL)
		}
		if r.URL.Path == "/doc" {
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = fmt.Fprint(w, doc)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":{"id":"other","rev":"r1"},"type":"issue/task","body":{"title":"Fallback"}}`)
	}))
	defer server.Close()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := httpclient.Dial(httpclient.Target{BaseURL: base, Protocol: "bdp", V0NotOffered: true}, httpclient.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []wire.Ref{{ID: "doc"}, {ID: "other"}, {ID: "other", Rev: "r1"}} {
		var out bytes.Buffer
		if err := coreShow(t.Context(), conn, &out, "markdown", "test", []wire.Ref{ref}, json.RawMessage(selector)); err != nil {
			t.Fatal(err)
		}
		if ref.ID == "doc" && out.String() != doc || ref.ID == "other" && !strings.Contains(out.String(), "Fallback") {
			t.Fatalf("%v: %q", ref, out.String())
		}
	}
}

func TestInstalledIssueListTypes(t *testing.T) {
	for _, tc := range []struct{ flag, want string }{{"", "Issue"}, {"task", "Task"}, {"milestone", "Milestone"}, {"bogus", ""}} {
		flags := map[string][]string{"status": {"open"}}
		if tc.flag != "" {
			flags["type"] = []string{tc.flag}
		}
		limits := coreListLimits{issueAuthority: "urn:example:issue"}
		args, err := limits.nativeArgs(bdproute.Input{Command: "list", Flags: flags})
		if tc.want == "" {
			if err == nil {
				t.Fatal("accepted unknown type")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(args[0].Value)
		if err != nil || !strings.Contains(string(raw), `"authority":"urn:example:issue"`) || !strings.Contains(string(raw), `"type":"`+tc.want+`"`) || !strings.Contains(string(raw), `"value":"open"`) {
			t.Fatal(tc, string(raw), err)
		}
		if tc.flag == "" && (!strings.Contains(string(raw), `"value":"Gate"`) || !strings.Contains(string(raw), `"value":"Message"`)) {
			t.Fatal(string(raw))
		}
	}
}

func TestInstalledIssueRoot(t *testing.T) {
	save := bdpNativeTarget
	defer func() { bdpNativeTarget = save }()
	connected := true
	bdpNativeTarget = func() (httpclient.Target, bool) {
		return httpclient.Target{Protocol: "bdp", V0NotOffered: true}, connected
	}
	t.Setenv(genericSnapshotEnv, "builtin:rc7")
	for _, line := range []string{"dep add a b --type blocks", "dep count --json", "ready", "ready-count", "blocked", "stats", "reclaim", "claim a", "claim-next", "unclaim a", "heartbeat a", "defer a", "close a --reason done", "reopen a", "blocking-annotations --issue a", "metadata compare-and-set --issue a --key x --value false"} {
		argv := strings.Fields(line)
		if got := strings.Join(installedIssueInvocation(argv), " "); got != "package issue "+line {
			t.Fatal(got)
		}
	}
	for _, line := range []string{"context", "show a", "dep a --blocks b", "remote east ready", "package issue ready", "-R east dep count", "reflected ready", "metadata get a"} {
		if got := strings.Join(installedIssueInvocation(strings.Fields(line)), " "); got != line {
			t.Fatal(got)
		}
	}
	connected = false
	if got := installedIssueInvocation([]string{"ready"}); len(got) != 1 {
		t.Fatal(got)
	}
	connected = true
	t.Setenv(genericSnapshotEnv, "")
	if got := installedIssueInvocation([]string{"ready"}); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestRC7GraphOccurrence(t *testing.T) {
	root := wire.Ref{ID: "a", Rev: "r1"}
	raw := json.RawMessage(`{"id":{"id":"a","rev":"r1"},"authority":"trusted","type":"Task","body":{"parent":{"id":"b"},"dependencies":[{"kind":"related","target":{"id":"b"}}]}}`)
	row, issue, err := graphIssue(raw, root, "trusted", false)
	if err != nil || issue.ID != "a" || issue.IssueType != "task" {
		t.Fatal(issue, err)
	}
	if _, _, err := graphIssue(raw, root, "other", false); err == nil {
		t.Fatal("foreign type")
	}
	nodes := map[string]bdpResource{"a": row, "b": {}, "c": {}}
	e := graphEdge{Type: "dependencies/target", Pointer: "/dependencies/0/target"}
	e.Source.Ref = root
	e.Target.ID = "b"
	if k, ok := graphOccurrence(e, nodes, false); !ok || k != "related" {
		t.Fatal(k, ok)
	}
	for _, ptr := range []string{"/dependencies/01/target", "/dependencies/1/target", "/parent", "/dependencies/0"} {
		bad := e
		bad.Pointer = ptr
		if _, ok := graphOccurrence(bad, nodes, false); ok {
			t.Fatal(ptr)
		}
	}
	e.Pointer = "/parent"
	e.Type = "parent"
	if k, ok := graphOccurrence(e, nodes, false); !ok || k != "parent-child" {
		t.Fatal(k, ok)
	}
	for _, change := range []func(*graphEdge){
		func(x *graphEdge) { x.Source.Rev = "r2" }, func(x *graphEdge) { x.Target.ID = "c" },
		func(x *graphEdge) { x.Target.Scope = json.RawMessage(`"foreign"`) }, func(x *graphEdge) { x.Target.Rev = "r5" },
	} {
		bad := e
		change(&bad)
		if _, ok := graphOccurrence(bad, nodes, false); ok {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestRC7InlineGraphOccurrence(t *testing.T) {
	ref := wire.Ref{ID: "a"}
	raw := json.RawMessage(`{"id":{"id":"a"},"authority":"trusted","type":"Task","body":{"parent":{"id":"b"}}}`)
	row, _, err := graphIssue(raw, ref, "trusted", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = graphIssue(raw, ref, "trusted", false); err == nil {
		t.Fatal("accepted unpinned GET")
	}
	if _, _, err = graphIssue(nil, ref, "trusted", true); err == nil {
		t.Fatal("missing inline body")
	}
	nodes := map[string]bdpResource{"a": row, "b": {}}
	edge := graphEdge{Type: "parent", Pointer: "/parent"}
	edge.Source.ID = "a"
	edge.Target.ID = "b"
	if _, ok := graphOccurrence(edge, nodes, true); !ok {
		t.Fatal("missing parent")
	}
	if _, ok := graphOccurrence(edge, nodes, false); ok {
		t.Fatal("accepted unpinned source on versioned peer")
	}
}

func TestRC7NativeReadTypes(t *testing.T) {
	rec := routedProfileRecord{rc7Stdlib: map[string]bool{"query": true}}
	ref := map[string]any{"type": "issue/task"}
	cond := bdproute.Condition{"kind": "is-type", "type": ref}
	n := bdproute.Node{"kind": "not", "expr": bdproute.Node{"kind": "any", "of": []bdproute.Node{{"kind": "cond", "condition": cond}}}}
	if _, err := rec.bindStdlibIssue("query", n); err == nil {
		t.Fatal("accepted unverified Issue")
	}
	rec.reads = map[string]*coreRead{"list": {Limits: &coreListLimits{issueAuthority: "urn:test"}}}
	if _, err := rec.bindStdlibIssue("query", n); err != nil || ref["type"] != "Task" || ref["authority"] != "urn:test" {
		t.Fatal(ref, err)
	}
}

func TestInstalledLabelListing(t *testing.T) {
	l := &coreRead{Limits: &coreListLimits{annotationAuthority: "urn:labels"}}
	args, err := l.labelArgs("task/a")
	if err != nil || len(args) != 1 || args[0].Name != "where" {
		t.Fatal(args, err)
	}
	raw, _ := json.Marshal(args[0].Value)
	if string(raw) != `[{"kind":"is-type","match":"exact","type":{"authority":"urn:labels","type":"Label"}},{"field":["body","target","id"],"kind":"compare","op":"eq","value":"task/a"}]` {
		t.Fatal(string(raw))
	}
	for _, limits := range []*coreListLimits{nil, {}, {annotationAuthority: "urn:labels", Conditions: []string{"compare"}}, {annotationAuthority: "urn:labels", Conditions: []string{"is-type"}}} {
		l.Limits = limits
		if _, err := l.labelArgs("task/a"); err == nil {
			t.Fatal("unverified or unsupported list allowed")
		}
	}
	const row = `{"id":{"id":"opaque"},"type":"Label","authority":"urn:labels","body":{"target":{"id":"task/a"},"name":"red,blue"}}`
	names, err := labelApplicationNames(json.RawMessage("["+row+"]"), "urn:labels", "task/a")
	if err != nil || len(names) != 1 || names[0] != "red,blue" {
		t.Fatal(names, err)
	}
	for _, bad := range []string{row + "," + row, strings.Replace(row, "task/a", "task/b", 1), strings.Replace(row, "urn:labels", "urn:other", 1), strings.Replace(row, `"id":"task/a"`, `"id":"task/a","scope":"https://foreign.invalid/"`, 1)} {
		if _, err := labelApplicationNames(json.RawMessage("["+bad+"]"), "urn:labels", "task/a"); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestRC7NativeIssueDetail(t *testing.T) {
	const src = `{"id":{"id":"task"},"authority":"urn:issue","type":"Task","body":{"priority":9007199254740993,"labels":[{"id":"tag"}],"comments":[{"id":"note"}],"parent":{"id":"parent"},"dependencies":[{"kind":"blocks","target":{"id":"closed","rev":"r"}}],"blockedByCount":0,"blocks":[{"id":"child"}],"dependents":[{"id":"child"}]}}`
	seen := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		rows := map[string]string{
			"/tag":               `{"id":{"id":"tag"},"type":"Label","authority":"urn:annotation","body":{"name":"violet","target":{"id":"task"}}}`,
			"/note":              `{"id":{"id":"note"},"type":"Comment","authority":"urn:annotation","body":{"body":"story","author":"amy","target":{"id":"task"}}}`,
			"/parent":            `{"id":{"id":"parent"},"type":"Epic","authority":"urn:issue","body":{"title":"parent title"}}`,
			"/closed?revision=r": `{"id":{"id":"closed","rev":"r"},"type":"Task","authority":"urn:issue","body":{"title":"closed title","description":"closed detail"}}`,
			"/child":             `{"id":{"id":"child"},"type":"Task","authority":"urn:issue","body":{"dependencies":[{"kind":"blocks","target":{"id":"task"}}]}}`,
		}
		if r.Method != "GET" || rows[r.URL.RequestURI()] == "" {
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, rows[r.URL.RequestURI()])
	}))
	defer server.Close()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := httpclient.Dial(httpclient.Target{BaseURL: base, Protocol: "bdp", V0NotOffered: true}, httpclient.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	list := &coreRead{Limits: &coreListLimits{issueAuthority: "urn:issue", annotationAuthority: "urn:annotation"}}
	in := bdproute.Input{Command: "show", Flags: map[string][]string{"include-comments": {"true"}, "include-dependents": {"true"}}}
	v := nativeIssueView(in, "raw", list)
	for i := 0; i < 2; i++ {
		raw, err := v.enrich(t.Context(), conn, json.RawMessage(src))
		var result struct{ IssueDetails issueDetail }
		if err != nil || json.Unmarshal(raw, &result) != nil || !bytes.Contains(raw, []byte("9007199254740993")) {
			t.Fatal(string(raw), err)
		}
		d := result.IssueDetails
		if d.DependencyCount != 2 || d.DependentCount != 1 || len(d.Dependencies) != 2 || len(d.Dependents) != 1 || len(d.Comments) != 1 || d.CommentsOmitted || strings.Join(d.LabelNames, ",") != "violet" {
			t.Fatal(string(raw))
		}
		var out bytes.Buffer
		if err := printIssueView(&out, "markdown", raw); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"violet", "parent title", "closed title", "story", "amy"} {
			if !strings.Contains(out.String(), s) {
				t.Fatal(s, out.String())
			}
		}
	}
	if len(seen) != 5 {
		t.Fatal(len(seen))
	}
	page := nativeIssueView(bdproute.Input{Command: "list"}, "json", list)
	raw, err := page.enrich(t.Context(), conn, json.RawMessage(src))
	if err != nil || !bytes.Contains(raw, []byte(`"dependencyCount":1,"dependentCount":1,"commentCount":1,"commentsOmitted":true`)) || len(seen) != 6 {
		t.Fatal(string(raw), err)
	}
	for _, bad := range []string{strings.Replace(src, `"id":"tag"`, `"scope":"foreign","id":"tag"`, 1), strings.Replace(src, `"id":"task"`, `"id":"other"`, 1)} {
		if _, err := v.enrich(t.Context(), conn, json.RawMessage(bad)); err == nil {
			t.Fatal("accepted wrong target", bad)
		}
	}
	if len(seen) != 6 {
		t.Fatal("unexpected request")
	}
}
