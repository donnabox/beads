package bdpbead

import (
	"encoding/json"
	"strings"
	"testing"
)

var card = TypeRef{"urn:demo:base", "Card"}
var memory = TypeRef{"urn:demo:one", "review/Memory"}

func definitions() []Definition {
	return []Definition{
		{TypeRef: memory, Closure: "v2", Parent: card, Fields: []Field{{Name: "text", Stored: true, Text: true, Nullable: true, Body: true}}, Validate: func(Object) error { return nil }},
		{TypeRef: card, Closure: "v1", Abstract: true, Fields: []Field{{Name: "heading", Stored: true, Text: true, Nullable: true, Title: true}}},
	}
}

func registry(t *testing.T) *Registry {
	t.Helper()
	r, err := Compile(definitions())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func object(t *testing.T, s string) Object {
	t.Helper()
	var o Object
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestResolution(t *testing.T) {
	other := TypeRef{"urn:demo:two", "Memory"}
	d := definitions()
	d = append(d, Definition{TypeRef: other, Closure: "v3", Abstract: true})
	r, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	mounts := map[string]TypeRef{"/sys/packages/acme/review/Memory": memory, "actions/42": memory}
	for _, s := range []string{"Memory", "review/Memory", "actions/42", "/sys/packages/acme/review/Memory"} {
		if got, err := r.Resolve(TypeRef{Type: s}, mounts); err != nil || got != memory {
			t.Fatal(s, got, err)
		}
	}
	mounts["other"] = other
	for _, arg := range []TypeRef{{Type: "Memory"}, {Type: "memory"}, {Type: "ory"}, {"urn:demo:one", "Memory"}} {
		if _, err := r.Resolve(arg, mounts); err == nil {
			t.Fatalf("accepted %v", arg)
		}
	}
	if got, err := r.Resolve(memory, mounts); err != nil || got != memory {
		t.Fatal(got, err)
	}
	if !r.Is(memory, card) || !r.Is(memory, memory) || r.Is(memory, other) || r.Is(memory, TypeRef{memory.Authority, "review"}) {
		t.Fatal("incorrect ancestry")
	}
}

func TestBoundTypeRef(t *testing.T) {
	defs := definitions()
	other := TypeRef{"urn:demo:two", "review/Memory"}
	defs = append(defs, Definition{TypeRef: other, Closure: "v3", Abstract: true})
	r, err := Compile(defs)
	if err != nil {
		t.Fatal(err)
	}
	addresses := map[string]TypeRef{"actions/42": memory, "/sys/packages/acme/review/Memory": memory, "other": other}
	prefixes := map[string]string{"acme": memory.Authority}
	bound, err := r.Bind(addresses, prefixes)
	if err != nil {
		t.Fatal(err)
	}
	addresses["actions/42"] = other
	prefixes["acme"] = other.Authority
	for _, name := range []string{"actions/42", "acme/review/Memory", "/sys/packages/acme/review/Memory"} {
		if got, err := bound.ResolveType(TypeRef{Type: name}); err != nil || got != memory {
			t.Fatal(got, err)
		}
	}
	for _, arg := range []TypeRef{{Type: "Memory"}, {Type: "review/Memory"}, {Type: "acme/Memory"}, {Type: "/sys/packages/unseen/review/Memory"}, {Authority: memory.Authority, Type: "actions/42"}} {
		if _, err := bound.ResolveType(arg); err == nil {
			t.Fatal("accepted", arg)
		}
	}
	if got, err := bound.ResolveType(other); err != nil || got != other {
		t.Fatal(got, err)
	}
}

func TestInvalidDefinitions(t *testing.T) {
	for i, mutate := range []func([]Definition){
		func(d []Definition) { d[1].Parent = memory },
		func(d []Definition) { d[0].Parent.Type = "Missing" },
		func(d []Definition) { d[1].Authority = d[0].Authority; d[0].Parent = d[1].TypeRef },
		func(d []Definition) { d[0].Fields[0].Title = true },
		func(d []Definition) { d[0].Fields[0].Stored = false },
		func(d []Definition) { d[0].Fields[0].Text = false },
		func(d []Definition) { d[0].Fields[0].Name = "heading" },
		func(d []Definition) {
			d[0].Fields = append(d[0].Fields, Field{Name: "second", Stored: true, Text: true, Body: true})
		},
	} {
		d := definitions()
		mutate(d)
		if _, err := Compile(d); err == nil {
			t.Fatalf("accepted mutation %d", i)
		}
	}
}

func TestV1OverflowTitle(t *testing.T) {
	r := registry(t)
	b := Bead{"policy/wide", memory, object(t, `{"heading":"`+strings.Repeat("é", 251)+`"}`), nil}
	row, err := r.Encode("bd-wide", b)
	if err != nil {
		t.Fatal(err)
	}
	if row.Title != "bd-wide" || !strings.Contains(string(row.Metadata), `"overflow"`) {
		t.Fatalf("lost v1 overflow: %s", row.Metadata)
	}
	got, err := r.Decode(row)
	if err != nil || string(got.Body["heading"]) != string(b.Body["heading"]) {
		t.Fatalf("overflow read: %v %v", got, err)
	}
}

func TestProjection(t *testing.T) {
	r := registry(t)
	for _, s := range []string{`{}`, `{"text":null,"heading":null}`, `{"text":"","heading":""}`, `{"heading":"` + strings.Repeat("é", 251) + `","text":"🌱"}`, `{"text":"---\n# Notes","status":"ratified","n":9007199254740993}`} {
		b := Bead{"policy/build", memory, object(t, s), object(t, `{"public":false}`)}
		row, err := r.Encode("bd-a", b)
		if err != nil {
			t.Fatal(err)
		}
		got, err := r.Decode(row)
		if err != nil || !equal(b, got) {
			t.Fatal(s, err, string(row.Metadata))
		}
		row.Metadata = json.RawMessage(`{"$bdp":{"v":2}}`)
		if _, err := r.Decode(row); err == nil {
			t.Fatal("accepted corrupt row")
		}
	}
	body := object(t, `{"heading":"*Plan*\r\nnow","text":"---\n# Test","status":"ratified"}`)
	out, err := r.Markdown(memory, body)
	if err != nil || out != "---\n{\"heading\":\"*Plan*\\r\\nnow\",\"status\":\"ratified\"}\n---\n# \\*Plan\\* now\n\n---\n# Test" || len(body) != 3 {
		t.Fatal(out, err)
	}
	if _, err := r.Encode("bd-a", Bead{"policy/build", memory, body, object(t, `{"$bdp":null}`)}); err == nil {
		t.Fatal("accepted private key")
	}
}

func TestImmutableRebinding(t *testing.T) {
	r := registry(t)
	empty, err := r.Next(nil)
	if err != nil {
		t.Fatal(err)
	}
	d := definitions()
	d[0].Closure = "changed"
	if _, err := empty.Next(d); err == nil {
		t.Fatal("authority overwritten after unmount")
	}
	if empty.Is(memory, card) || !r.Is(memory, card) {
		t.Fatal("snapshot changed")
	}
	d = definitions()
	d[0].TitleProperty = "missing"
	if _, err := Compile(d); err == nil {
		t.Fatal("unknown selector")
	}
	d[0].TitleProperty = "summary"
	d[0].Fields = append(d[0].Fields, Field{Name: "summary", Text: true, Stored: true})
	next, err := Compile(d)
	if err != nil {
		t.Fatal(err)
	}
	out, err := next.Markdown(memory, object(t, `{"heading":"old","summary":"new"}`))
	if err != nil || out != "---\n{\"heading\":\"old\",\"summary\":\"new\"}\n---\n# new" {
		t.Fatal(out, err)
	}
}

// Shared presentation cases from the PostgreSQL RC7 storage experiment.
func TestPresentation(t *testing.T) {
	r := registry(t)
	for _, tc := range []struct{ body, front, text string }{
		{`{}`, `{}`, ""},
		{`{"heading":null,"text":null}`, `{"heading":null,"text":null}`, ""},
		{`{"heading":"","text":""}`, `{"heading":""}`, ""},
		{`{"heading":"Title","text":""}`, `{"heading":"Title"}`, "# Title"},
		{`{"heading":null,"text":"---\n*literal*"}`, `{"heading":null}`, "---\n*literal*"},
		{`{"heading":"A\r\n\n*B*","text":"# Hi\n---\n","extra":[null]}`, `{"extra":[null],"heading":"A\r\n\n*B*"}`, "# A \\*B\\*\n\n# Hi\n---\n"},
	} {
		out, err := r.Markdown(memory, object(t, tc.body))
		if err != nil || out != "---\n"+tc.front+"\n---\n"+tc.text {
			t.Fatal(out, err)
		}
	}
}

func TestPublicNames(t *testing.T) {
	r := registry(t)
	b := Bead{TypeRef: memory, Body: Object{}}
	for _, bad := range []string{"", "/leading", "empty//segment", "a/../b", "sys/packages/a", "bdp/internal"} {
		b.ID = bad
		if _, err := r.Encode("bd-key", b); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	b.ID = "policy/build"
	row, err := r.Encode("bd-key", b)
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Private struct {
			ID string `json:"id"`
		} `json:"$bdp"`
	}
	if err := json.Unmarshal(row.Metadata, &stored); err != nil || stored.Private.ID != b.ID || row.ID != "bd-key" {
		t.Fatalf("identity mismatch %s", row.Metadata)
	}
	got, err := r.Decode(row)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(got)
	if err != nil || strings.Contains(string(out), "bd-key") || strings.Contains(string(out), "$bdp") {
		t.Fatalf("private data escaped %s", out)
	}
}

func TestRejectAmbiguousPrivateData(t *testing.T) {
	r := registry(t)
	b := Bead{ID: "policy/build", TypeRef: memory, Body: Object{}}
	row, err := r.Encode("bd-1", b)
	if err != nil {
		t.Fatal(err)
	}
	original := string(row.Metadata)
	for _, replacement := range []string{`"ID":`, `"id":"other","id":`, `"\u0069d":"shadow","id":`} {
		row.Metadata = json.RawMessage(strings.Replace(original, `"id":`, replacement, 1))
		if _, err := r.Decode(row); err == nil {
			t.Fatal("accepted", replacement)
		}
	}
	b.Body["extra"] = json.RawMessage(`{"x":1,"x":2}`)
	if _, err := r.Encode("bd-1", b); err == nil {
		t.Fatal("silently lost duplicate property")
	}
}

func TestRejectComputedWrite(t *testing.T) {
	defs := definitions()
	defs[1].Fields = append(defs[1].Fields, Field{Name: "derived"})
	r, err := Compile(defs)
	if err != nil {
		t.Fatal(err)
	}
	b := Bead{ID: "example", TypeRef: memory, Body: object(t, `{"text":"stored"}`)}
	if _, err := r.Encode("bd-abc", b); err != nil {
		t.Fatal(err)
	}
	b.Body["derived"] = json.RawMessage("null")
	if _, err := r.Encode("bd-abc", b); err == nil {
		t.Fatal("stored inherited computed property")
	}
}
