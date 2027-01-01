package bdpreflect

import (
	"fmt"
	"slices"
	"testing"
)

func TestCommandTree(t *testing.T) {
	binding := func(id, root, member string, hidden bool, aliases string) Binding {
		return Binding{
			Operation: []byte(fmt.Sprintf(`{"id":{"id":%q},"body":{"memberName":%q},"metadata":{"extern.cli":{"hidden":%t,"aliases":%s}}}`, id, member, hidden, aliases)),
			Package:   []byte(fmt.Sprintf(`{"body":{"name":%q}}`, root)),
		}
	}
	bindings := []Binding{
		binding("actions/1", "work", "notes", false, `["/save","/show/new","/store","/store","/shared","/read"]`),
		binding("actions/2", "work", "notes/asOf", false, `["/save","/shared/detail","/shared","/showcase"]`),
		binding("actions/3", "other", "list", false, `["/save","/bdp","/deep/path/only"]`),
		binding("actions/4", "secret", "read", true, `["/read","/work/quiet","/dark/inside"]`),
	}
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			rows := slices.Clone(bindings)
			if order == "reverse" {
				slices.Reverse(rows)
			}
			tree := NewCommandTree(rows, "show", "bdp")
			check := func(prefix []string, want ...string) {
				t.Helper()
				if got := tree.Children(prefix...); !slices.Equal(got, want) {
					t.Fatalf("%v children %v want %v", prefix, got, want)
				}
			}
			check(nil, "deep", "other", "shared", "showcase", "store", "work")
			check([]string{"work"}, "notes")
			check([]string{"work", "notes"}, "as-of")
			check([]string{"shared"}, "detail")
			check([]string{"secret"})
			check([]string{"deep"}, "path")
			check([]string{"show"})
			for _, words := range [][]string{nil, {"save"}, {"shared"}, {"read"}, {"bdp"}, {"show", "new"}, {"work notes"}, {"deep", "path"}} {
				if cmd, ok := tree.Lookup(words...); ok {
					t.Fatalf("unexpected %v: %+v", words, cmd)
				}
			}
			for _, tc := range []struct {
				words           []string
				target          string
				hidden, outside bool
			}{
				{[]string{"work", "notes"}, "actions/1", false, false},
				{[]string{"work", "notes", "as-of"}, "actions/2", false, false},
				{[]string{"other", "list"}, "actions/3", false, false},
				{[]string{"store"}, "actions/1", false, true},
				{[]string{"shared", "detail"}, "actions/2", false, true},
				{[]string{"secret", "read"}, "actions/4", true, false},
			} {
				cmd, ok := tree.Lookup(tc.words...)
				if !ok || cmd.Target != tc.target || cmd.Hidden != tc.hidden || cmd.Outside != tc.outside || len(cmd.Binding.Operation) == 0 {
					t.Fatalf("%v: %+v", tc.words, cmd)
				}
			}
		})
	}
}
