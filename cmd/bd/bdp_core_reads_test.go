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
