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
