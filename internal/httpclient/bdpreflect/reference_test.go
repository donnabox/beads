package bdpreflect

import (
	"encoding/json"
	"testing"
)

func TestReferenceInputs(t *testing.T) {
	const mount = "https://example.test/m/"
	const ref = `{"kind":"ref"}`
	const array = `{"kind":"array","element":{"kind":"ref"}}`
	const unique = `{"kind":"array","element":{"kind":"ref"},"constraints":{"uniqueItems":true}}`
	for _, tc := range []struct {
		name, schema string
		args         []string
		want         string
	}{
		{"brace explicit", ref, []string{"--related", `{"id":"{draft"}`}, `{"id":"{draft"}`},
		{"brace malformed", ref, []string{"--related", "{draft"}, ""},
		{"related", array, []string{"--related", "notes/42@r1,local", "--related", "notes/42@r1"}, `[{"id":"notes/42","rev":"r1"},{"id":"local"},{"id":"notes/42","rev":"r1"}]`},
		{"opaque", ref, []string{"--related=a+b/%25@a@b/c "}, `{"id":"a+b/%25","rev":"a@b/c "}`},
		{"text", `{"kind":"scalar","of":"string"}`, []string{"--related=a@r"}, `"a@r"`},
		{"explicit", ref, []string{`--related={"rev":"r","id":"x","scope":"https://example.test/m/"}`}, `{"id":"x","rev":"r","scope":"https://example.test/m/"}`},
		{"nullScope", ref, []string{`--related={"id":"x","scope":null}`}, `{"id":"x","scope":null}`},
		{"unicode", ref, []string{`--related={"id":"\ud83d\ude00"}`}, `{"id":"😀"}`},
		{"distinct", unique, []string{"--related=x,x@1,x@2"}, `[{"id":"x"},{"id":"x","rev":"1"},{"id":"x","rev":"2"}]`},
		{"equal", unique, []string{`--related=x,"{""id"":""x"",""scope"":null}"`}, ""},
		{"empty", ref, []string{"--related="}, ""},
		{"emptyPin", ref, []string{"--related=x@"}, ""},
		{"late", array, []string{"--related=x,a/-/b"}, ""},
		{"foreign", ref, []string{`--related={"id":"x","scope":"https://example.test/"}`}, ""},
		{"duplicate", ref, []string{`--related={"id":"x","\u0069d":"y"}`}, ""},
		{"extra", ref, []string{`--related={"id":"x","other":0}`}, ""},
		{"surrogate", ref, []string{`--related={"id":"\ud800"}`}, ""},
		{"nullRev", ref, []string{`--related={"id":"x","rev":null}`}, ""},
		{"trailing", ref, []string{`--related={"id":"x"}{}`}, ""},
		{"typedTarget", `{"kind":"ref","to":{"id":"t"}}`, []string{"--related=x"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := codecCommand(`{"name":"related","type":` + tc.schema + `}`)
			cmd.Binding.localScope = mount
			cmd.Binding.versioned = true
			got, err := cmd.DecodeArgv(tc.args)
			if tc.want == "" {
				if err == nil || got != nil {
					t.Fatalf("accepted %v", got)
				}
				return
			}
			data, e := json.Marshal(got["related"])
			if err != nil || e != nil || string(data) != tc.want {
				t.Fatalf("%s %v %v", data, err, e)
			}
		})
	}
}
