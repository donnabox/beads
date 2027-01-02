package bdpreflect

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func codecCommand(inputs string) Command {
	return Command{Binding: Binding{Operation: []byte(`{"body":{"signature":{"parameters":[` + inputs + `]}}}`)}}
}

// Optional input populations from the pinned client witness boundaries.py.
func TestDecodeMix(t *testing.T) {
	cmd := codecCommand(`
 {"name":"subject","type":{"kind":"scalar","of":"string"}},
 {"name":"depth","type":{"kind":"scalar","of":"integer"}},
 {"name":"active","type":{"kind":"scalar","of":"bool"},"required":false},
 {"name":"ratio","type":{"kind":"scalar","of":"number"},"required":false},
 {"name":"items","type":{"kind":"array","element":{"kind":"scalar","of":"string"}},"required":false},
 {"name":"memo","type":{"kind":"scalar","of":"string"},"default":"unsupplied"}`)
	for mask := 0; mask < 16; mask++ {
		t.Run(fmt.Sprint(mask), func(t *testing.T) {
			args := []string{"--subject", "item", "--depth", "0"}
			want := map[string]any{"subject": "item", "depth": json.Number("0")}
			if mask&1 != 0 {
				args = append(args, "--active=false")
				want["active"] = false
			}
			if mask&2 != 0 {
				args = append(args, "--ratio", "-0.125")
				want["ratio"] = json.Number("-0.125")
			}
			if mask&4 != 0 {
				args = append(args, "--items", `"a,b",c`)
				want["items"] = []any{"a,b", "c"}
			}
			if mask&8 != 0 {
				args = append(args, "--memo=")
				want["memo"] = ""
			}
			got, err := cmd.DecodeArgv(args)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%v %v", got, err)
			}
		})
	}
}

func TestDecodeConstraints(t *testing.T) {
	const integer = `{"kind":"scalar","of":"integer","constraints":{"minimum":9007199254740993,"maximum":9007199254740994}}`
	const decimal = `{"kind":"scalar","of":"number","constraints":{"multipleOf":0.1,"exclusiveMinimum":0,"exclusiveMaximum":1}}`
	const text = `{"kind":"scalar","of":"string","constraints":{"pattern":"^λ","minLength":1,"maxLength":2}}`
	const binary = `{"kind":"scalar","of":"bytes"}`
	const list = `{"kind":"array","element":` + decimal + `,"constraints":{"minItems":2,"maxItems":3,"uniqueItems":true}}`
	for _, tc := range []struct{ name, schema, value, want string }{
		{"bytes", binary, "AP8=", `"AP8="`},
		{"badPadding", binary, "AP8", ""},
		{"embeddedLF", binary, "A\nP8=", ""},
		{"paddingBits", binary, "AP9=", ""},
		{"nullNumber", decimal, "null", ""},
		{"stringNumber", decimal, `"0.1"`, ""},
		{"whitespace", decimal, " 0.1", ""},
		{"falseLower", `{"kind":"scalar","of":"bool"}`, "False", ""},
		{"invalidPattern", `{"kind":"scalar","of":"string","constraints":{"pattern":"["}}`, "a", ""},
		{"large", integer, "9007199254740993", "9007199254740993"},
		{"upper", integer, "9007199254740994.0", "9007199254740994.0"},
		{"small", integer, "9007199254740992", ""}, {"over", integer, "9007199254740995", ""}, {"fraction", integer, "9007199254740993.1", ""},
		{"exact", decimal, "3e-1", "3e-1"}, {"multiple", decimal, "0.30000000000000001", ""},
		{"min", decimal, "0", ""}, {"max", decimal, "1", ""}, {"nan", decimal, "NaN", ""}, {"leading", decimal, "00.3", ""},
		{"unicode", text, "λ😊", `"λ😊"`}, {"pattern", text, "a", ""}, {"length", text, "λab", ""}, {"utf8", text, "λ\xff", ""},
		{"array", list, "0.3,0.2", "[0.3,0.2]"}, {"duplicate", list, "0.3,3e-1", ""}, {"short", list, "0.1", ""}, {"long", list, "0.1,0.2,0.3,0.4", ""}, {"badElement", list, "0.2,0.25", ""},
		{"bool", `{"kind":"scalar","of":"bool"}`, "1", ""}, {"unsupported", `{"kind":"type-ref"}`, "x", ""},
		{"format", `{"kind":"scalar","of":"string","constraints":{"format":"custom"}}`, "x", `"x"`},
		{"formatBound", `{"kind":"scalar","of":"string","constraints":{"format":"custom","minLength":2}}`, "x", ""},
		{"formatArray", `{"kind":"array","element":{"kind":"scalar","of":"string","constraints":{"format":"custom","maxLength":1}}}`, "x,y", `["x","y"]`},
		{"formatArrayBound", `{"kind":"array","element":{"kind":"scalar","of":"string","constraints":{"format":"custom","maxLength":1}}}`, "x,yy", ""},
		{"dotCR", `{"kind":"scalar","of":"string","constraints":{"pattern":"^.$"}}`, "\r", ""},
		{"dotSeparator", `{"kind":"scalar","of":"string","constraints":{"pattern":"^.$"}}`, "\u2028", ""},
		{"dotClass", `{"kind":"scalar","of":"string","constraints":{"pattern":"^[.]$"}}`, ".", `"."`},
		{"space", `{"kind":"scalar","of":"string","constraints":{"pattern":"^\\s$"}}`, "\u00a0", "\"\u00a0\""},
		{"emptyClass", `{"kind":"scalar","of":"string","constraints":{"pattern":"^[][a]$"}}`, "a", ""},
		{"negEmpty", `{"kind":"scalar","of":"string","constraints":{"pattern":"^[^][a]$"}}`, "b", ""},
		{"leadingRepeat", `{"kind":"scalar","of":"string","constraints":{"pattern":"^a{01}$"}}`, "a{01}", ""},
		{"leadingMax", `{"kind":"scalar","of":"string","constraints":{"pattern":"^a{1,02}$"}}`, "a{1,02}", ""},
		{"repeat", `{"kind":"scalar","of":"string","constraints":{"pattern":"^a{1}$"}}`, "a", `"a"`},
		{"escaped", `{"kind":"scalar","of":"string","constraints":{"pattern":"^\\[\\]\\{01\\}$"}}`, "[]{01}", `"[]{01}"`},
		{"goOnly", `{"kind":"scalar","of":"string","constraints":{"pattern":"(?s)^.$"}}`, "x", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := codecCommand(`{"name":"ok","type":{"kind":"scalar","of":"bool"}},{"name":"v","type":` + tc.schema + `}`)
			got, err := cmd.DecodeArgv([]string{"--ok=true", "--v=" + tc.value})
			if tc.want == "" {
				if err == nil || got != nil {
					t.Fatalf("accepted %v", got)
				}
				return
			}
			data, e := json.Marshal(got["v"])
			if e != nil || err != nil || string(data) != tc.want || got["ok"] != true {
				t.Fatalf("%s %v %v", data, err, e)
			}
		})
	}
}

func TestDecodeSources(t *testing.T) {
	const body = `{"name":"body","type":{"kind":"scalar","of":"string","constraints":{"maxLength":8}},"metadata":{"extern.cli":{"source":{"file":"body-file","stdin":true},"flag":"text","aliases":["note"],"positional":0}}}`
	cmd := codecCommand(body + `,{"name":"depth","type":{"kind":"scalar","of":"integer"},"required":false}`)
	for _, tc := range []struct {
		name  string
		args  []string
		stdin bool
		reads string
		ok    bool
	}{
		{"file", []string{"--body-file", "a=b"}, false, "a=b", true},
		{"empty file", []string{"--body-file=empty"}, false, "empty", true},
		{"stdin", nil, true, "stdin", true},
		{"inline", []string{"--note", "x"}, false, "", true},
		{"stdin duplicate", []string{"--text=x"}, true, "", false},
		{"both", []string{"--body-file=a"}, true, "", false},
		{"alias", []string{"--body-file=a", "--note=b"}, false, "", false},
		{"positional", []string{"x", "--body-file=a"}, false, "", false},
		{"repeat", []string{"--body-file=a", "--body-file=b"}, false, "", false},
		{"missing", nil, false, "", false},
		{"empty path", []string{"--body-file="}, false, "", false},
		{"help", []string{"--body-file=a", "--help"}, false, "", false},
		{"bad later", []string{"--body-file=a", "--depth=bad"}, false, "", false},
		{"read error", []string{"--body-file=err"}, false, "err", false},
		{"size", []string{"--body-file=long"}, false, "long", false},
		{"invalid", []string{"--body-file=bad"}, false, "bad", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := ""
			read := func(path string) (string, error) {
				reads += path
				switch path {
				case "empty":
					return "", nil
				case "err":
					return "partial", fmt.Errorf("read failed")
				case "long":
					return "123456789", nil
				case "bad":
					return "\xff", nil
				}
				return " a\r\n,b ", nil
			}
			var stdin func() (string, error)
			if tc.stdin {
				stdin = func() (string, error) { return read("stdin") }
			}
			got, err := cmd.DecodeSources(tc.args, read, stdin)
			if reads != tc.reads || (err == nil) != tc.ok || !tc.ok && got != nil {
				t.Fatalf("reads=%q got=%v err=%v", reads, got, err)
			}
			if tc.ok {
				want := " a\r\n,b "
				if reads == "empty" {
					want = ""
				} else if reads == "" {
					want = "x"
				}
				if len(got) != 1 || got["body"] != want {
					t.Fatal(got)
				}
			}
		})
	}
	if _, err := cmd.DecodeArgv([]string{"--body-file=a"}); err == nil {
		t.Fatal("implicit read")
	}
}

func TestSourceAdmission(t *testing.T) {
	read := func(string) (string, error) { t.Fatal("unexpected file read"); return "", nil }
	stdin := func() (string, error) { t.Fatal("unexpected stdin read"); return "", nil }
	const file = `{"name":"body","type":{"kind":"scalar","of":"string"},"required":false,"metadata":{"extern.cli":{"source":{"file":"body-file"}}}}`
	cmd := codecCommand(file)
	got, err := cmd.DecodeSources(nil, read, nil)
	if err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if got, err := cmd.DecodeSources(nil, read, stdin); err == nil || got != nil {
		t.Fatal(got)
	}
	if got, err := cmd.DecodeSources([]string{"--body-file=a"}, nil, nil); err == nil || got != nil {
		t.Fatal(got)
	}
	got, err = cmd.DecodeSources([]string{"--body-file=-"}, func(path string) (string, error) { return path, nil }, nil)
	if err != nil || got["body"] != "-" {
		t.Fatal(got, err)
	}
	cmd = codecCommand(file + `,{"name":"n","type":{"kind":"scalar","of":"integer"},"metadata":{"extern.cli":{"source":{"file":"n-file"}}}}`)
	if got, err := cmd.DecodeSources([]string{"--body-file=a", "--n-file=b"}, read, nil); err == nil || got != nil {
		t.Fatal(got)
	}
}

func TestCLIDefaults(t *testing.T) {
	const integer = `{"kind":"scalar","of":"integer"}`
	const text = `{"kind":"scalar","of":"string"}`
	const ref = `{"kind":"ref"}`
	const array = `{"kind":"array","element":` + integer + `,"constraints":{"uniqueItems":true}}`
	for _, tc := range []struct{ name, schema, hint, want string }{
		{"optional", integer, "9007199254740993", "9007199254740993"},
		{"exponent", integer, "1e2", "1e2"},
		{"zero", integer, "0", "0"},
		{"string", text, `"42"`, `"42"`},
		{"false", `{"kind":"scalar","of":"bool"}`, "false", "false"},
		{"reference", ref, `{"id":"a/b","rev":"r@2"}`, `{"id":"a/b","rev":"r@2"}`},
		{"foreign", ref, `{"id":"a","scope":"https://other.test/"}`, ""},
		{"shorthand", ref, `"a/b"`, ""},
		{"array", array, "[2,1]", "[2,1]"},
		{"empty", array, "[]", "[]"},
		{"strings", `{"kind":"array","element":` + text + `}`, `["a,b","","a,b"]`, `["a,b","","a,b"]`},
		{"duplicate", array, "[1,1.0]", ""},
		{"wrong element", array, `[1,"2"]`, ""},
		{"scalar array", array, "2", ""},
		{"numeric string", integer, `"2"`, ""},
		{"number as text", text, "2", ""},
		{"null", text, "null", ""},
		{"fraction", integer, "1.1", ""},
		{"invalid unicode", text, `"\ud800"`, ""},
		{"bound", `{"kind":"scalar","of":"string","constraints":{"maxLength":1}}`, `"ab"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := codecCommand(`{"name":"value","required":false,"type":` + tc.schema + `,"metadata":{"extern.cli":{"default":` + tc.hint + `}}}`)
			cmd.Binding.localScope = "https://example.test/"
			cmd.Binding.versioned = true
			got, err := cmd.DecodeArgv(nil)
			if tc.want == "" {
				if err == nil || got != nil {
					t.Fatal("invalid default accepted")
				}
				return
			}
			data, e := json.Marshal(got)
			if err != nil || e != nil || string(data) != `{"value":`+tc.want+`}` {
				t.Fatal(string(data), err, e)
			}
			if plan, e := (Prepared{Command: cmd, Arguments: map[string]any{}}).PlanCall(CallPolicy{}); e == nil || plan != nil {
				t.Fatal("unresolved optional hint")
			}
		})
	}
	cmd := codecCommand(`{"name":"note","type":` + text + `,"default":"service","metadata":{"extern.cli":{"flag":"note","default":"cli","source":{"file":"file"}}}}`)
	for _, tc := range []struct {
		args []string
		want string
	}{{nil, "cli"}, {[]string{"--note="}, ""}, {[]string{"--file=x"}, "file"}} {
		got, err := cmd.DecodeSources(tc.args, func(string) (string, error) { return "file", nil }, nil)
		if err != nil || got["note"] != tc.want {
			t.Fatal(got, err)
		}
	}
}
