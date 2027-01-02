package bdpreflect

import (
	"net/http"
	"testing"
)

func TestCallEnvelope(t *testing.T) {
	const ok = `{"kind":"success","value":9007199254740993}`
	const post = `{"callId":"c","cause":"a","outcome":` + ok + `}`
	const problem = `{"code":"identity-taken","type":"tag:bdp.dev,2026:problem/identity-taken","title":"taken","status":409,"retry":"after-state-change"}`
	const busy = `{"code":"temporarily-unavailable","type":"tag:bdp.dev,2026:problem/temporarily-unavailable","title":"busy","status":503,"retry":"after-delay"}`
	const busyFault = `{"kind":"fault","problem":` + busy + `}`
	const upstream = `{"kind":"fault","problem":{"code":"upstream-failure","type":"tag:bdp.dev,2026:problem/upstream-failure","title":"failed","status":502,"retry":"never"}}`
	const fault = `{"kind":"fault","problem":` + problem + `}`
	for _, tc := range []struct {
		name, method string
		status       int
		body, kind   string
	}{
		{"get", "GET", 200, ok, "success"},
		{"post", "POST", 200, post, "success"},
		{"void", "GET", 200, `{"kind":"success","value":null}`, "success"},
		{"cancel", "GET", 200, `{"kind":"canceled"}`, "canceled"},
		{"declared", "GET", 409, `{"kind":"failure","error":"x"}`, "failure"},
		{"fault", "GET", 409, fault, "fault"},
		{"busy", "GET", 503, busy, "problem"},
		{"busy GET", "GET", 503, busyFault, ""},
		{"busy POST", "POST", 503, `{"callId":"c","cause":"a","outcome":` + busyFault + `}`, ""},
		{"upstream", "GET", 502, upstream, "fault"},
		{"empty title", "GET", 409, `{"code":"identity-taken","type":"tag:bdp.dev,2026:problem/identity-taken","title":"","status":409,"retry":"after-state-change"}`, "problem"},
		{"bare", "GET", 409, problem, "problem"},
		{"bare correlation", "GET", 409, problem, ""},
		{"wrong fault", "GET", 400, fault, ""},
		{"wrong failure", "GET", 200, `{"kind":"failure","error":null}`, ""},
		{"wrong success", "GET", 201, ok, ""},
		{"missing value", "GET", 200, `{"kind":"success"}`, ""},
		{"extra", "GET", 200, `{"kind":"canceled","value":null}`, ""},
		{"duplicate", "GET", 200, `{"kind":"success","value":{"x":2,"\u0078":1}}`, ""},
		{"unpaired", "GET", 200, `{"kind":"success","value":"\ud800"}`, ""},
		{"get wrapper", "GET", 200, post, ""},
		{"post raw", "POST", 200, ok, ""},
		{"post header", "POST", 200, post, ""},
		{"post missing", "POST", 200, `{"callId":"c","outcome":` + ok + `}`, ""},
		{"missing", "GET", 200, ok, ""},
		{"repeat", "GET", 200, ok, ""},
		{"plain", "GET", 200, ok, ""},
		{"null", "GET", 200, ok, ""},
		{"unicode", "GET", 200, ok, ""},
		{"charset", "GET", 200, ok, "success"},
		{"version", "GET", 200, ok, ""},
		{"page", "GET", 200, ok, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := make(http.Header)
			h.Set("BDP-Version", "0.2.3-rc.8.1.3")
			h.Set("Content-Type", "application/json")
			if tc.method == "GET" || tc.name == "post header" {
				h.Set("BDP-Call-Id", `"c"`)
				h.Set("BDP-Cause", `"\u0061"`)
			}
			switch tc.name {
			case "bare", "bare correlation", "busy", "empty title":
				h.Set("Content-Type", "application/problem+json")
				if tc.name != "bare correlation" {
					h.Del("BDP-Call-Id")
					h.Del("BDP-Cause")
				}
			case "missing":
				h.Del("BDP-Cause")
			case "repeat":
				h.Add("BDP-Cause", `"a"`)
			case "plain":
				h.Set("BDP-Call-Id", "c")
			case "null":
				h.Set("BDP-Cause", "null")
			case "unicode":
				h.Set("BDP-Cause", `"é"`)
			case "charset":
				h.Set("Content-Type", "application/json; charset=utf-8")
			case "version":
				h.Add("BDP-Version", "x")
			case "page":
				h.Set("Content-Type", "application/json;bdp=page")
			}
			got, err := callEnvelope(tc.method, tc.status, h, []byte(tc.body))
			if tc.kind == "" {
				if err == nil || got != nil {
					t.Fatal(got)
				}
				return
			}
			if err != nil || got.kind != tc.kind || string(got.raw) != tc.body {
				t.Fatal(got, err)
			}
			if tc.kind != "problem" && (got.id != "c" || got.cause != "a") {
				t.Fatal(got)
			}
		})
	}
}

func TestCallResults(t *testing.T) {
	const num = `{"kind":"scalar","of":"integer","constraints":{"minimum":9007199254740993}}`
	const text = `{"kind":"scalar","of":"string","constraints":{"minLength":1}}`
	const array = `{"kind":"array","element":` + num + `,"constraints":{"uniqueItems":true}}`
	const ref = `{"kind":"ref"}`
	const nullable = `{"kind":"union","options":[{"kind":"literal","value":null},` + text + `]}`
	for _, tc := range []struct {
		name, sig, value string
		failure, valid   bool
	}{
		{"void", "", "null", false, true},
		{"nonvoid", "", "0", false, false},
		{"large", `"success":` + num, "9007199254740993", false, true},
		{"small", `"success":` + num, "9007199254740992", false, false},
		{"coerce", `"success":` + num, `"9007199254740993"`, false, false},
		{"empty", `"success":` + array, "[]", false, true},
		{"null array", `"success":` + array, "null", false, false},
		{"duplicate", `"success":` + array, "[9007199254740993,9007199254740993.0]", false, false},
		{"seq", `"success":{"kind":"sequence","element":` + text + `}`, `["a","b"]`, false, true},
		{"seq bad", `"success":{"kind":"sequence","element":` + text + `}`, `["a",""]`, false, false},
		{"opaque", `"success":{"kind":"any"}`, `{"a":[null,1]}`, false, true},
		{"nullable", `"success":` + nullable, "null", false, true},
		{"union", `"success":` + nullable, `"ok"`, false, true},
		{"union mismatch", `"success":` + nullable, "1", false, false},
		{"undeclared", `"success":` + text, `"no"`, true, false},
		{"declared", `"success":` + num + `,"failure":` + text, `"no"`, true, true},
		{"wrong arm", `"success":` + text + `,"failure":` + num, `"no"`, true, false},
		{"ref", `"success":` + ref, `{"id":"a/b"}`, false, true},
		{"foreign", `"success":` + ref, `{"id":"a","scope":"https://other.test/"}`, false, false},
		{"pin", `"success":` + ref, `{"id":"a","rev":"x"}`, false, false},
		{"unresolved", `"success":{"kind":"array","element":{"kind":"type-ref","id":"x"}}`, "[]", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Prepared{Command: Command{Target: "actions/42", Binding: Binding{localScope: "https://example.test/", callVersion: "0.2.3-rc.8.1.3", Operation: []byte(`{"id":{"id":"actions/42"},"body":{"definition":{"id":"d"},"signature":{` + tc.sig + `}}}`)}}}
			status := 200
			outcome := `{"kind":"success","value":` + tc.value + `}`
			if tc.failure {
				status = 409
				outcome = `{"kind":"failure","error":` + tc.value + `}`
			}
			for _, method := range []string{"GET", "POST"} {
				h := make(http.Header)
				h.Set("Content-Type", "application/json")
				h.Set("BDP-Version", p.Command.Binding.callVersion)
				data := outcome
				if method == "GET" {
					h.Set("BDP-Call-Id", `"c"`)
					h.Set("BDP-Cause", `"a"`)
				} else {
					data = `{"callId":"c","cause":"a","outcome":` + outcome + `}`
				}
				got, err := p.typedEnvelope(method, status, h, []byte(data))
				if (err == nil) != tc.valid || (got != nil) != tc.valid || got != nil && string(got.raw) != data {
					t.Fatalf("%s got %v err %v", method, got, err)
				}
			}
		})
	}
}

func TestCallResultAdmission(t *testing.T) {
	const text = `{"kind":"scalar","of":"string"}`
	const seq = `{"kind":"sequence","element":` + text + `}`
	const pattern = `{"kind":"scalar","of":"string","constraints":{"pattern":"^(?:ok)$"}}`
	const unresolved = `{"kind":"type-ref","id":"missing"}`
	for _, tc := range []struct {
		name, sig string
		valid     bool
	}{
		{"sequence", `"success":` + seq, true},
		{"plain pattern", `"success":{"kind":"scalar","of":"string","constraints":{"pattern":"^(ok)$"}}`, true},
		{"pattern", `"success":` + pattern, false},
		{"pattern error", `"failure":` + pattern, false},
		{"pattern array", `"success":{"kind":"array","element":` + pattern + `}`, false},
		{"pattern sequence", `"success":{"kind":"sequence","element":` + pattern + `}`, false},
		{"pattern union", `"success":{"kind":"union","options":[` + text + `,` + pattern + `]}`, false},
		{"sequence failure", `"failure":` + seq, false},
		{"nested sequence", `"success":{"kind":"sequence","element":` + seq + `}`, false},
		{"unknown error", `"success":` + text + `,"failure":` + unresolved, false},
		{"unknown branch", `"success":{"kind":"union","options":[` + text + `,` + unresolved + `]}`, false},
		{"unknown element", `"success":{"kind":"array","element":` + unresolved + `}`, false},
		{"targeted", `"success":{"kind":"ref","to":"t"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := `{"id":{"id":"op"},"body":{"definition":{"id":"d"},"safe":true,"signature":{` + tc.sig + `}}}`
			p := Prepared{Command: Command{Target: "op", Binding: Binding{Operation: []byte(op), localScope: "https://example.test/", callVersion: "0.2.3-rc.8.1.3"}}, Arguments: map[string]any{}}
			req, err := p.jsonRequest(t.Context(), CallPolicy{AllowQuery: true, QueryBudget: 256})
			if (err == nil) != tc.valid || (req != nil) != tc.valid {
				t.Fatal(req, err)
			}
		})
	}
}
