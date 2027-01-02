package bdpreflect

import (
	"reflect"
	"testing"
)

func TestBindArgv(t *testing.T) {
	cmd := Command{Binding: Binding{Operation: []byte(`{"body":{"signature":{"parameters":[
 {"name":"refs","type":{"kind":"array"},"required":false,"metadata":{"extern.cli":{"positional":1,"flag":"ref"}}},
 {"name":"issueId","type":{"kind":"scalar"},"metadata":{"extern.cli":{"positional":0,"flag":"id","short":"i"}}},
 {"name":"tags","type":{"kind":"array"},"required":false,"metadata":{"extern.cli":{"aliases":["tag"],"short":"t"}}},
 {"name":"isReady","type":{"kind":"scalar"},"default":true},
 {"name":"noteBody","type":{"kind":"scalar"},"required":false,"metadata":{"extern.cli":{"flag":"body","aliases":["text"],"source":{"file":"body-file","stdin":true}}}}
 ]}}}`)}}
	for _, tc := range []struct {
		name string
		args []string
		want map[string][]string
	}{
		{"order", []string{"--tags", "b,a", "42", "--tag=x,\"a,b\"", "-t", "b", "a,b", "--", "--ref", ""}, map[string][]string{"issueId": {"42"}, "tags": {"b", "a", "x", "a,b", "b"}, "refs": {"a,b", "--ref", ""}}},
		{"falsy", []string{"-i=0", "--is-ready=false", "--body="}, map[string][]string{"issueId": {"0"}, "isReady": {"false"}, "noteBody": {""}}},
		{"assigned", []string{"--id=--actor", "--ref", "a,b", "--ref=c", "--text=--tag"}, map[string][]string{"issueId": {"--actor"}, "refs": {"a", "b", "c"}, "noteBody": {"--tag"}}},
		{"negative", []string{"--id", "-2"}, map[string][]string{"issueId": {"-2"}}},
		{"quoted", []string{"42", "--tag=\"\",\"a\"\"b\""}, map[string][]string{"issueId": {"42"}, "tags": {"", "a\"b"}}},
		{"embedded", []string{"42", "--tag=\"a\r\nb\",c", "x\r\ny"}, map[string][]string{"issueId": {"42"}, "tags": {"a\r\nb", "c"}, "refs": {"x\r\ny"}}},
		{"terminated", []string{"42", "--tag=\"a\r\nb\",c\r\n"}, map[string][]string{"issueId": {"42"}, "tags": {"a\r\nb", "c"}}},
		{"trailingCR", []string{"42", "--tag=a\r"}, map[string][]string{"issueId": {"42"}, "tags": {"a\r"}}},
		{"empty", []string{"", "--tags="}, map[string][]string{"issueId": {""}, "tags": {""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cmd.BindArgv(tc.args, "--scope")
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %#v %v", got, err)
			}
		})
	}
	for name, args := range map[string][]string{
		"required": {}, "duplicate": {"42", "--body", "a", "--text=b"}, "positionalFlag": {"42", "-i", "b"},
		"unknown": {"42", "--not-an-option"}, "missing": {"42", "--tags"},
		"nextAlias": {"42", "--body", "--tag=red"}, "nextShort": {"42", "--body", "-t", "red"},
		"nextReserved": {"42", "--body", "--scope=x"}, "nextUniversal": {"42", "--body", "--actor=name"},
		"terminator": {"42", "--body", "--"}, "csv": {"42", "--tag=a,\"b"},
		"twoCRLF": {"42", "--tag=a\r\nb\r\n"}, "blankFirst": {"42", "--tag=\r\nb"}, "multipleRecords": {"42", "--tag=a\nb"}, "late": {"42", "--tags=ok", "--tag=\"bad"},
		"source": {"42", "--body-file=/missing"}, "mixed": {"42", "x", "--ref=y"},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := cmd.BindArgv(args, "--scope"); err == nil || got != nil {
				t.Fatalf("accepted %v", got)
			}
		})
	}
}

// Raw token contrasts from 16a58ee2 conformance/v3/client/witness/generated.py.
// References are still text here, before the schema-directed codec.
func TestBindArrayTokens(t *testing.T) {
	for _, tc := range []struct {
		name, hints string
		args, want  []string
	}{
		{"related", "", []string{"--related", "notes/42@r1,local", "--related", "notes/42@r1"}, []string{"notes/42@r1", "local", "notes/42@r1"}},
		{"rest", `,"metadata":{"extern.cli":{"positional":0}}`, []string{"a,b", "0", "λ"}, []string{"a,b", "0", "λ"}},
		{"labels", "", []string{"--labels", "a", "--labels", `"b,c","d""e"`}, []string{"a", "b,c", `d"e`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := Command{Binding: Binding{Operation: []byte(`{"body":{"signature":{"parameters":[{"name":"` + tc.name + `","type":{"kind":"array","element":{"kind":"scalar","of":"string"}}` + tc.hints + `}]}}}`)}}
			got, err := cmd.BindArgv(tc.args)
			if err != nil || !reflect.DeepEqual(got, map[string][]string{tc.name: tc.want}) {
				t.Fatalf("got %v err %v", got, err)
			}
		})
	}
}
