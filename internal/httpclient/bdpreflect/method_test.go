package bdpreflect

import (
	"encoding/json"
	"net/url"
	"testing"
)

func TestCallMethod(t *testing.T) {
	const safe = `"safe":true,`
	const text = `"type":{"kind":"scalar","of":"string"}`
	const marked = text + `,"metadata":{"sensitive":true}`
	makeInput := func(flags, decl string, supplied bool) Prepared {
		op := `{"body":{` + flags + `"signature":{"parameters":[{"name":"password",` + decl + `}]}}}`
		p := Prepared{Command: Command{Binding: Binding{Operation: []byte(op)}}, Arguments: map[string]any{}}
		if supplied {
			p.Arguments["password"] = ""
		}
		return p
	}
	policy := CallPolicy{AllowQuery: true, QueryBudget: 1024}
	for _, tc := range []struct {
		name, flags, decl string
		omit              bool
		method            string
	}{
		{"safe", safe, text, false, "GET"},
		{"absent", "", text, false, "POST"},
		{"idempotent", `"idempotent":true,`, text, false, "POST"},
		{"unsafe", `"safe":false,`, text, false, "POST"},
		{"false", safe, text + `,"metadata":{"sensitive":false}`, false, "GET"},
		{"null", safe, text + `,"metadata":{"sensitive":null}`, false, ""},
		{"bad", safe, text + `,"metadata":{"sensitive":"true"}`, false, ""},
		{"empty", safe, marked, false, "POST"},
		{"default supplied", safe, marked + `,"default":""`, false, "POST"},
		{"default omitted", safe, marked + `,"default":null`, true, "GET"},
		{"optional omitted", safe, marked + `,"required":false`, true, "GET"},
		{"cli default", safe, text + `,"metadata":{"sensitive":true,"extern.cli":{"default":""}}`, true, ""},
		{"sequence", safe, `"type":{"kind":"sequence"}`, false, "POST"},
		{"stream", safe, `"type":{"kind":"stream"}`, false, "POST"},
		{"optional stream", safe, `"type":{"kind":"stream"},"required":false`, true, "GET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := makeInput(tc.flags, tc.decl, !tc.omit)
			got, err := p.PlanCall(policy)
			if tc.method == "" {
				if err == nil || got != nil {
					t.Fatal("invalid marker")
				}
				return
			}
			if err != nil || got.Method != tc.method || (got.Query != "") != (tc.method == "GET") || (got.Arguments != nil) != (tc.method == "POST") {
				t.Fatal(got, err)
			}
			if tc.omit && got.Method == "GET" && got.Query != "bdp-args=%7B%7D" {
				t.Fatal("default emitted")
			}
		})
	}
	p := makeInput(safe, text, true)
	p.Arguments["password"] = "a + %2B café"
	got, err := p.PlanCall(policy)
	if err != nil || got.Query != "bdp-args=%7B%22password%22%3A%22a+%2B+%252B+caf%C3%A9%22%7D" {
		t.Fatal(got, err)
	}
	policy.QueryBudget = len(got.Query)
	if exact, e := p.PlanCall(policy); e != nil || exact.Query != got.Query {
		t.Fatal(exact, e)
	}
	for _, change := range []func(*CallPolicy){
		func(c *CallPolicy) { c.QueryBudget-- }, func(c *CallPolicy) { c.AllowQuery = false }, func(c *CallPolicy) { c.Sensitive = true }, func(c *CallPolicy) { c.Provenance = true }, func(c *CallPolicy) { c.Parent = true }, func(c *CallPolicy) { c.RetryKey = true },
	} {
		post := policy
		change(&post)
		plan, e := p.PlanCall(post)
		if e != nil || plan.Method != "POST" || plan.Query != "" || string(plan.Arguments) != `{"password":"a + %2B café"}` {
			t.Fatal(plan, e)
		}
	}
	p = makeInput(safe, `"type":{"kind":"array","element":{"kind":"scalar","of":"integer"}}`, true)
	p.Arguments["password"] = []any{json.Number("9007199254740993"), json.Number("9007199254740993")}
	policy.QueryBudget = 1024
	got, err = p.PlanCall(policy)
	if err != nil {
		t.Fatal(err)
	}
	data, e := url.ParseQuery(got.Query)
	if e != nil || len(data) != 1 || data.Get("bdp-args") != `{"password":[9007199254740993,9007199254740993]}` {
		t.Fatal(data, e)
	}
}

func TestJSONRequest(t *testing.T) {
	const target = "actions/%2F/a +?#"
	const op = `{"id":{"id":"actions/%2F/a +?#"},"body":{"definition":{"id":"def"},"safe":true,"signature":{}}}`
	b := Binding{callVersion: "0.2.3-rc.8.1.3", Operation: []byte(op), localScope: "https://example.test/"}
	p := Prepared{Command: Command{Binding: b, Target: target}, Arguments: map[string]any{}}
	policy := CallPolicy{AllowQuery: true, QueryBudget: 256}
	req, err := p.jsonRequest(t.Context(), policy)
	if err != nil || req.URL.String() != "https://example.test/actions/%252F/a%20+%3F%23/-/call?bdp-args=%7B%7D" {
		t.Fatal(req, err)
	}
	for _, bad := range []CallPolicy{{Sensitive: true, Parent: true}, {Provenance: true}, {RetryKey: true}} {
		if req, e := p.jsonRequest(t.Context(), bad); e == nil || req != nil {
			t.Fatal(req)
		}
	}
	for _, bad := range []string{"other", "a/-/call", "a@pin"} {
		p.Command.Target = bad
		if req, e := p.jsonRequest(t.Context(), policy); e == nil || req != nil {
			t.Fatal(req)
		}
	}
	p.Command.Target = target
	p.Command.Binding.Operation = []byte(`{"id":{"id":"actions/%2F/a +?#"},"body":{"definition":{"id":"def"},"safe":true,"signature":{"success":{"kind":"stream","element":{"kind":"scalar","of":"string"}}}}}`)
	if req, e := p.jsonRequest(t.Context(), policy); e == nil || req != nil {
		t.Fatal(req)
	}
}
