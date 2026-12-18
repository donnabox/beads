package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"testing"
)

var idempotencyKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

func TestNormalizeCallOp(t *testing.T) {
	for in, want := range map[string]string{
		"sys/packages/stdlib/reflect":     "sys/packages/stdlib/reflect",
		"/sys/packages/stdlib/reflect":    "sys/packages/stdlib/reflect",
		" sys/packages/asbuilt/getIssue ": "sys/packages/asbuilt/getIssue",
	} {
		got, err := NormalizeCallOp(in)
		if err != nil || got != want {
			t.Errorf("NormalizeCallOp(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "/", "a//b", "a/../b", "a/./b", "a/-/call", "a?x=1", "a#f", "sys/50%-done", "a%zz/b", "a/b%"} {
		if got, err := NormalizeCallOp(bad); err == nil {
			t.Errorf("NormalizeCallOp(%q) = %q, want a refusal", bad, got)
		}
	}
}

func TestBDPGenericCallProvenance(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"outcome":{"kind":"success","value":{}}}`)
	})
	ctx := context.Background()
	const op = "/sys/packages/stdlib/comment"
	for i, tc := range []struct{ actor, want string }{
		{`a"b /%`, `{"principals":[{"id":"urn:beads:actor:a%22b%20%2F%25","displayName":"a\"b /%"}]}`},
		{"mailto:a@example.com", `{"principals":[{"id":"mailto:a@example.com"}]}`},
		{"urn:beads:actor:x", `{"principals":[{"id":"urn:beads:actor:urn:beads:actor:x","displayName":"urn:beads:actor:x"}]}`},
		{"", ""},
	} {
		if tc.actor != "" {
			if _, err := c.CallAs(ctx, op, nil, tc.actor); err != nil {
				t.Fatal(err)
			}
		} else if _, err := c.Call(ctx, op, nil); err != nil {
			t.Fatal(err)
		}
		got := rec.at(t, i)
		if got.header.Get("BDP-Provenance") != "" {
			t.Error("call leaked provenance into a header")
		}
		var sent map[string]json.RawMessage
		if err := json.Unmarshal(got.body, &sent); err != nil {
			t.Fatal(err)
		}
		if string(sent["provenance"]) != tc.want {
			t.Errorf("actor %q: provenance %s, want %s", tc.actor, sent["provenance"], tc.want)
		}
	}
}

func TestBDPGenericCallRequestEnvelope(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"outcome":{"kind":"success","value":{}}}`)
	})
	request := CallRequest{
		Arguments: map[string]any{"refs": []string{"a", "b"}, "optional": nil, "count": 0},
		CausedBy:  "root", CalledBy: "parent", IdempotencyKey: "caller-key",
		Metadata: map[string]any{"trace": 42},
		Provenance: &CallerProvenance{
			Principals: []CallerPrincipal{{ID: "urn:agent:a", DisplayName: "A", Roles: []string{"initiator"}}},
			Message:    "change", Metadata: map[string]any{"ticket": "abc"},
		},
	}
	if _, err := c.CallWithRequest(t.Context(), "sys/test", request); err != nil {
		t.Fatal(err)
	}
	const want = `{"arguments":{"count":0,"optional":null,"refs":["a","b"]},"causedBy":"root","calledBy":"parent","provenance":{"principals":[{"id":"urn:agent:a","displayName":"A","roles":["initiator"]}],"message":"change","metadata":{"ticket":"abc"}},"idempotencyKey":"caller-key","metadata":{"trace":42}}`
	if got := string(rec.at(t, 0).body); got != want {
		t.Errorf("request %s, want %s", got, want)
	}
}

func TestBDPGenericCallRefusesAmbiguousNames(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(http.ResponseWriter, *http.Request) {})
	for _, args := range [][]CallArgument{
		{{Name: "limit", Value: nil}, {Name: "limit", Value: 1}},
		{{Name: "\xff", Value: 0}, {Name: "\ufffd", Value: 1}},
	} {
		if _, err := c.Call(t.Context(), "sys/test", args); err == nil {
			t.Errorf("accepted ambiguous arguments: %+v", args)
		}
	}
	if rec.count() != 0 {
		t.Fatalf("sent %d calls with ambiguous arguments", rec.count())
	}
}

func TestBDPGenericCall(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		kind        string
		notOffered  bool
		wantProblem bool
	}{
		{"success", 200, `{"outcome":{"kind":"success","value":{"ok":true}},"callId":"c1","cause":"k1"}`, "success", false, false},
		{"failure", 409, `{"outcome":{"kind":"failure","error":{"code":"conflict","status":409}}}`, "failure", false, false},
		{"fault", 404, `{"outcome":{"kind":"fault","problem":{"code":"resource-not-found","status":404}}}`, "fault", false, false},
		{"canceled", 200, `{"outcome":{"kind":"canceled","reason":"stop"}}`, "canceled", false, false},
		{"no such operation", 404, `{"type":"x","title":"no such operation","status":404,"code":"operation-not-found"}`, "", true, true},
		{"takes no calls", 405, `{"title":"Read-only provider","status":405}`, "", true, true},
		{"bad arguments", 400, `{"title":"bad arguments","status":400,"code":"invalid-parameter"}`, "", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			res, err := c.Call(context.Background(), "/sys/packages/stdlib/reflect", []CallArgument{
				{Name: "member-type", Value: json.RawMessage(`"operation"`)},
				{Name: "limit", Value: "10"},
			})
			if err != nil {
				t.Fatalf("Call: %v", err)
			}
			if res.Kind != tc.kind || res.NotOffered != tc.notOffered || (res.Problem != nil) != tc.wantProblem || res.Status != tc.status {
				t.Errorf("got kind=%q notOffered=%v problem=%s status=%d", res.Kind, res.NotOffered, res.Problem, res.Status)
			}
			if tc.kind != "" && string(res.Outcome) == "" {
				t.Errorf("no outcome kept")
			}
			got := rec.at(t, 0)
			if got.method != http.MethodPost || got.path != "/sys/packages/stdlib/reflect/-/call" {
				t.Errorf("sent %s %s", got.method, got.path)
			}
			var sent CallRequest
			if err := json.Unmarshal(got.body, &sent); err != nil {
				t.Fatalf("body: %v", err)
			}
			if !idempotencyKeyRe.MatchString(sent.IdempotencyKey) {
				t.Errorf("idempotency key %q", sent.IdempotencyKey)
			}
			if b, _ := json.Marshal(sent.Arguments); string(b) != `{"limit":"10","member-type":"operation"}` {
				t.Errorf("arguments %s", b)
			}
			for k := range got.header {
				if len(k) > 3 && k[:3] == "Bd-" {
					t.Errorf("sent header %s", k)
				}
			}
		})
	}
}

func TestBDPGenericCallNoArgumentsIsAnEmptyObject(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"outcome":{"kind":"success","value":null}}`)
	})
	if _, err := c.Call(context.Background(), "sys/ping", nil); err != nil {
		t.Fatal(err)
	}
	var sent map[string]json.RawMessage
	_ = json.Unmarshal(rec.at(t, 0).body, &sent)
	if string(sent["arguments"]) != "{}" {
		t.Errorf("arguments = %s, want {}", sent["arguments"])
	}
}

func TestBDPGenericCallErrors(t *testing.T) {
	html, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(502)
		_, _ = io.WriteString(w, "<html>bad gateway</html>")
	})
	if _, err := html.Call(context.Background(), "x", nil); err == nil {
		t.Error("a non-JSON 502 should be an error")
	}
	empty, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	})
	if _, err := empty.Call(context.Background(), "x", nil); err == nil {
		t.Error("a 200 with no outcome should be an error")
	}
	v0, _ := newTestClient(t, Options{}, nil, func(http.ResponseWriter, *http.Request) {})
	if _, err := v0.Call(context.Background(), "x", nil); err == nil {
		t.Error("a v0 client should refuse Call")
	}
}

func TestBDPInstalledCollections(t *testing.T) {
	const descriptor = `{"id":{"id":"actions/42"},"type":"operation","body":{}}`
	for _, kind := range []string{"types", "operations"} {
		for _, tc := range []struct {
			body  string
			valid bool
		}{
			{"[]", true}, {"null", false}, {"{}", false}, {"[{}]", false},
			{"[" + descriptor + "," + descriptor + "]", false},
		} {
			c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/-/"+kind {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				_, _ = io.WriteString(w, tc.body)
			})
			items, err := c.Installed(context.Background(), kind)
			if (err == nil) != tc.valid || tc.valid && items == nil {
				t.Errorf("%s %s: %v %v", kind, tc.body, items, err)
			}
		}
	}
}

func TestBDPGenericCallUnkeyed(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"outcome":{"kind":"success","value":[]}}`)
	})
	if _, err := c.CallUnkeyed(context.Background(), "sys/packages/core/types", nil, ""); err != nil {
		t.Fatal(err)
	}
	body := rec.at(t, 0).body
	var sent map[string]json.RawMessage
	if json.Unmarshal(body, &sent) != nil || sent["idempotencyKey"] != nil || string(sent["arguments"]) != "{}" {
		t.Fatalf("unexpected body %s", body)
	}
}
