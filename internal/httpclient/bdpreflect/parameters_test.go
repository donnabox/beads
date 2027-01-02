package bdpreflect

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestParameters(t *testing.T) {
	param := func(name, hints string) string {
		return fmt.Sprintf(`{"name":%q,"type":{"kind":"array"},"metadata":{"extern.cli":{%s}}}`, name, hints)
	}
	plan := func(inputs ...string) ([]Parameter, error) {
		cmd := Command{Binding: Binding{Operation: []byte(`{"body":{"signature":{"parameters":[` + strings.Join(inputs, ",") + `]}}}`)}}
		return cmd.Parameters("--scope", "--select", "-n")
	}
	first := param("issueId", `"positional":0`)
	last := param("refs", `"positional":1e0,"flag":"ref","aliases":["refs"],"short":"R"`)
	source := param("body", `"source":{"file":"body-file","stdin":true},"hidden":true`)
	derived := param("favoriteColor", `"default":null`)
	got, err := plan(last, source, first, derived)
	if err != nil || len(got) != 4 {
		t.Fatal(got, err)
	}
	if !got[0].Rest || got[0].Position != 1 || got[0].Short != "R" || !slices.Equal(got[0].Flags, []string{"ref", "refs"}) || !got[0].Required {
		t.Fatal(got[0])
	}
	if !got[1].Stdin || got[1].File != "body-file" || !got[1].Hidden || len(got[1].Flags) != 0 {
		t.Fatal(got[1])
	}
	if got[2].Rest || got[2].Position != 0 || len(got[2].Flags) != 0 {
		t.Fatal(got[2])
	}
	if got[3].Name != "favoriteColor" || got[3].Required || !slices.Equal(got[3].Flags, []string{"favorite-color"}) {
		t.Fatal(got[3])
	}
	for name, inputs := range map[string][]string{
		"gap": {last, derived}, "slot": {first, param("z", `"positional":0`)},
		"fraction": {param("a", `"positional":0.1`)}, "negative": {param("a", `"positional":-1`)},
		"name": {first, param("issueId", "")}, "camel": {derived, param("favorite-color", "")},
		"reverse":    {param("favorite-color", ""), derived},
		"alias":      {derived, param("z", `"aliases":["favorite-color"]`)},
		"hiddenFile": {source, param("bodyFile", "")},
		"stdin":      {source, param("x", `"source":{"stdin":true}`)},
		"short":      {param("a", `"short":"A"`), param("b", `"short":"A"`)},
		"scope":      {param("scope", "")}, "select": {param("select", "")}, "local": {param("a", `"short":"n"`)},
		"help":    {param("a", `"short":"h"`)},
		"unknown": {param("a", `"other":true`)}, "badAlias": {param("a", `"aliases":[null]`)},
		"badSource": {param("a", `"source":{"stdin":"yes"}`)},
		"filter":    {param("where", `"filters":{"from":"Issue"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			if partial, err := plan(inputs...); err == nil || partial != nil {
				t.Fatalf("accepted %v", partial)
			}
		})
	}
	for _, flag := range []string{"output-format", "actor", "actor-id", "request-metadata", "provenance", "output-mode"} {
		t.Run(flag, func(t *testing.T) {
			if _, err := plan(param("p", `"flag":"`+flag+`"`)); err == nil {
				t.Fatal("reserved")
			}
		})
	}
}
