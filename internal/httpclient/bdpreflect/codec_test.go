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
