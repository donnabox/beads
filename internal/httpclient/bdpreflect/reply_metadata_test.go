package bdpreflect

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestReplyDeclarations(t *testing.T) {
	const text = `{"kind":"scalar","of":"string"}`
	const field = `{"name":"Trace","type":` + text + `}`
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"optional", field, true},
		{"default", `{"name":"x","type":` + text + `,"default":null}`, false},
		{"reserved", `{"name":"OutputMODE","type":` + text + `}`, false},
		{"duplicate", field + `,{"name":"trace","type":` + text + `}`, false},
		{"name", `{"name":"a_b","type":` + text + `}`, false},
		{"invalid required", `{"name":"x","type":` + text + `,"required":null}`, false},
		{"bytes", `{"name":"x","type":{"kind":"scalar","of":"bytes"}}`, false},
		{"mixed", `{"name":"x","type":{"kind":"union","options":[` + text + `,{"kind":"scalar","of":"integer"}]}}`, false},
		{"enum", `{"name":"x","type":{"kind":"union","options":[{"kind":"literal","value":"a"},{"kind":"literal","value":"b"},{"kind":"literal","value":null}]}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, ok := wire.ProjectObject([]byte(`{"items":[` + tc.body + `]}`))
			if !ok {
				t.Fatal("fixture")
			}
			decls, err := checkReplyDeclarations(doc["items"].([]any))
			if (err == nil) != tc.valid {
				t.Fatal(err)
			}
			if tc.name == "optional" && !decls.check(nil) {
				t.Fatal("optional")
			}
			if tc.name == "enum" && (!decls.check(map[string]any{"x": nil}) || !decls.check(map[string]any{"x": "a"}) || decls.check(map[string]any{"x": "c"})) {
				t.Fatal("enum")
			}
		})
	}
}

func TestReplyMetadata(t *testing.T) {
	doc, _ := wire.ProjectObject([]byte(`{"items":[{"name":"traceId","type":{"kind":"scalar","of":"integer","constraints":{"minimum":1}},"required":true}]}`))
	rules, err := checkReplyDeclarations(doc["items"].([]any))
	if err != nil {
		t.Fatal(err)
	}
	p := Prepared{Command: Command{Target: "op", Binding: Binding{Operation: []byte(`{"id":{"id":"op"},"body":{"definition":{"id":"def"},"signature":{"failure":{"kind":"any"}}}}`), callVersion: wire.ProjectVersion, reply: rules}}}
	const problem = `{"code":"identity-taken","type":"tag:bdp.dev,2026:problem/identity-taken","title":"taken","status":409,"retry":"after-state-change"}`
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"success", `{"kind":"success","value":null}`, 200},
		{"failure", `{"kind":"failure","error":false}`, 409},
		{"fault", `{"kind":"fault","problem":` + problem + `}`, 409},
		{"canceled", `{"kind":"canceled"}`, 200},
		{"bare", problem, 409},
	} {
		for _, method := range []string{"GET", "POST"} {
			t.Run(method+tc.name, func(t *testing.T) {
				for _, v := range []string{"", "9007199254740993", "0", "null", `"1"`, "duplicate", "wrong-case"} {
					h := make(http.Header)
					h.Set("BDP-Version", wire.ProjectVersion)
					h.Set("Content-Type", "application/json")
					raw := tc.body
					if tc.name == "bare" {
						if v != "" {
							continue
						}
						h.Set("Content-Type", "application/problem+json")
					} else if method == "GET" {
						h.Set("BDP-Call-Id", `"c"`)
						h.Set("BDP-Cause", `"c"`)
						if v == "duplicate" {
							h.Add("BDP-Meta-TraceId", "1")
							h.Add("BDP-Meta-TraceId", "1")
						} else if v == "wrong-case" {
							continue
						} else if v != "" {
							h.Set("BDP-Meta-TRACEID", v)
						}
					} else {
						md := ""
						if v == "wrong-case" {
							md = `,"traceid":1`
						} else if v == "duplicate" {
							md = `,"traceId":1,"traceId":1`
						} else if v != "" {
							md = `,"traceId":` + v
						}
						raw = `{"callId":"c","cause":"a","outcome":` + raw + `,"metadata":{"extra":{"x":1}` + md + `}}`
					}
					got, e := p.typedEnvelope(method, tc.status, h, []byte(raw))
					valid := tc.name == "bare" || v == "9007199254740993"
					if (e == nil) != valid || (got != nil) != valid {
						t.Fatalf("%s %v %v", v, got, e)
					}
					if valid && tc.name != "bare" && (got.metadata["traceId"] != json.Number(v) || method == "POST" && got.metadata["extra"] == nil) {
						t.Fatal(got)
					}
				}
			})
		}
	}
}

func TestReplyFields(t *testing.T) {
	doc, _ := wire.ProjectObject([]byte(`{"items":[{"name":"Trace","type":{"kind":"union","options":[{"kind":"scalar","of":"string"},{"kind":"literal","value":null}]},"required":true}]}`))
	rules, err := checkReplyDeclarations(doc["items"].([]any))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, raw string
		valid     bool
		want      any
	}{
		{"escaped", `"\u03c0"`, true, "π"},
		{"explicit null", "null", true, nil},
		{"nonASCII", `"π"`, false, nil},
		{"surrogate", `"\ud800"`, false, nil},
		{"joined", `"x","y"`, false, nil},
		{"array", `["x"]`, false, nil},
		{"nested", `{"trace":"x"}`, false, nil},
		{"number", `1`, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := make(http.Header)
			h.Set("BDP-Meta-TRACE", tc.raw)
			got, ok := rules.headers(h)
			v, present := got["Trace"]
			if ok != tc.valid || ok && (!present || v != tc.want) {
				t.Fatal(got, ok)
			}
		})
	}
}

func TestReplyConstraints(t *testing.T) {
	for _, tc := range []struct {
		name, kind, rules string
		ok                bool
	}{
		{"inverted", "integer", `"minimum":9007199254740993,"maximum":9007199254740992`, false},
		{"same", "number", `"minimum":1e-2,"maximum":0.01`, true},
		{"exclusive", "number", `"exclusiveMinimum":2,"maximum":2`, false},
		{"overlap", "integer", `"minimum":2,"exclusiveMinimum":1,"exclusiveMaximum":3`, true},
		{"negative", "string", `"minLength":-1`, false},
		{"length", "string", `"maxLength":1,"minLength":2`, false},
		{"multiple", "number", `"multipleOf":0`, false},
		{"boolean", "bool", `"minimum":1`, false},
		{"numeric", "number", `"pattern":"x"`, false},
		{"format", "string", `"format":"custom","minLength":0`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typ := `{"kind":"scalar","of":"` + tc.kind + `","constraints":{` + tc.rules + `}}`
			for _, schema := range []string{typ, `{"kind":"union","options":[{"kind":"literal","value":null},` + typ + `]}`} {
				doc, ok := wire.ProjectObject([]byte(`{"items":[{"name":"x","type":` + schema + `}]}`))
				if !ok {
					t.Fatal("fixture")
				}
				_, err := checkReplyDeclarations(doc["items"].([]any))
				if (err == nil) != tc.ok {
					t.Errorf("%s %v", schema, err)
				}
			}
		})
	}
}

func TestRequestFields(t *testing.T) {
	const text = `{"kind":"scalar","of":"string"}`
	const id = `{"name":"Id","type":` + text + `,"required":true}`
	const def = `{"name":"dry","type":{"kind":"scalar","of":"bool"},"required":true,"default":false}`
	const maybe = `{"name":"maybe","type":{"kind":"union","options":[` + text + `,{"kind":"literal","value":null}]},"required":true,"default":null}`
	fields := func(s string) []any {
		d, ok := wire.ProjectObject([]byte(`{"items":[` + s + `]}`))
		if !ok {
			t.Fatal("fixture")
		}
		return d["items"].([]any)
	}
	rows := fields(id + "," + def + "," + maybe)
	const input = `{"Id":"a,π😀","id":false,"π":{"n":[9007199254740993,null,[],[[]]]},"maybe":null}`
	for _, post := range []bool{false, true} {
		h, body, err := requestFields(rows, []byte(input), false, post)
		if err != nil || h.Get("BDP-Meta-Id") != `"a,\u03c0\ud83d\ude00"` || h.Get("BDP-Meta-Maybe") != "null" {
			t.Fatal(h, err)
		}
		if post {
			if len(h) != 2 || string(body) != input {
				t.Fatal(h, string(body))
			}
		} else if len(h) != 3 || body != nil || h.Get("BDP-Request-Metadata") != `{"id":false,"\u03c0":{"n":[9007199254740993,null,[],[[]]]}}` {
			t.Fatal(h)
		}
	}
	if h, _, err := requestFields(rows, []byte(`{"Id":""}`), false, false); err != nil || len(h) != 1 || h.Get("BDP-Meta-Id") != `""` {
		t.Fatal(h, err)
	}
	if h, _, err := requestFields(rows, nil, true, false); err != nil || len(h) != 0 {
		t.Fatal(h, err)
	}
	for _, tc := range []struct {
		name, decl, raw string
		bootstrap       bool
	}{
		{"missing", id, `{"id":"x"}`, false},
		{"bootstrap type", id, `{"Id":false}`, true},
		{"reserved", "", `{"outPUTMode":null}`, true},
		{"duplicate", "", `{"x":{"a":1,"\u0061":2}}`, false},
		{"surrogate", "", `{"secret":"\ud800"}`, false},
		{"array", "", `[]`, false},
		{"default", `{"name":"n","type":` + text + `,"default":false}`, `{}`, true},
		{"duplicate declarations", id + "," + id, `{}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, body, err := requestFields(fields(tc.decl), []byte(tc.raw), tc.bootstrap, false)
			if err == nil || body != nil || h != nil {
				t.Fatal("accepted invalid request")
			}
		})
	}
}
