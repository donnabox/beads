package bdpreflect

import (
	"slices"
	"testing"
)

func TestHelpText(t *testing.T) {
	const pkg = `{"body":{"name":"archive"}}`
	operation := Binding{Package: []byte(pkg), Operation: []byte(`{
 "id":{"id":"actions/42"},
 "metadata":{"extern.cli":{"aliases":["/store"],"longHelp":"Use {{.Name}}.\nExample: 100%\u001b[31m"},"extra":1e400},
 "body":{"memberName":"notes/save","about":"Save v1.2 notes.\nMore guidance.","signature":{"parameters":[
 {"name":"title","required":true,"about":"A\t title."},
 {"name":"internal","metadata":{"extern.cli":{"hidden":true}},"about":"Secret"},
 {"name":"author","about":"By\u202e whom?"}
 ]}}}`)}
	hidden := Binding{Package: []byte(pkg), Operation: []byte(`{"id":{"id":"hidden"},"metadata":{"extern.cli":{"hidden":true}},"body":{"memberName":"notes","about":"Secret"}}`)}
	legacy := Binding{Package: []byte(pkg), Operation: []byte(`{"id":{"id":"old"},"body":{"memberName":"old","about":"Find notes! More here."}}`)}
	tree := NewCommandTree([]Binding{operation, hidden, legacy})
	check := func(prefix []string, want ...Listing) {
		t.Helper()
		if got := tree.Listings(prefix...); !slices.Equal(got, want) {
			t.Fatalf("%v: got %+v want %+v", prefix, got, want)
		}
	}
	check(nil, Listing{"archive", "Commands under archive"}, Listing{"store", "Save v1.2 notes."})
	check([]string{"archive"}, Listing{"notes", "Commands under notes"}, Listing{"old", "Find notes!"})
	check([]string{"archive", "notes"}, Listing{"save", "Save v1.2 notes."})
	check([]string{"unknown"})
	cmd, _ := tree.Lookup("store")
	h := cmd.Help()
	if h.About != "Save v1.2 notes.\nMore guidance." || h.LongHelp != "Use {{.Name}}.\nExample: 100% [31m" || !slices.Equal(h.Parameters, []ParameterHelp{{"title", "A title.", true}, {"author", "By whom?", true}}) {
		t.Fatalf("%+v", h)
	}
	old, _ := tree.Lookup("archive", "old")
	if h := old.Help(); h.LongHelp != "" || h.About != "Find notes! More here." {
		t.Fatalf("%+v", h)
	}
}

func TestHelpRequired(t *testing.T) {
	cmd := Command{Binding: Binding{Operation: []byte(`{"body":{"signature":{"parameters":[
 {"name":"implicit"},{"name":"explicit","required":true},{"name":"optional","required":false},
 {"name":"nullable","required":true,"default":null},{"name":"zero","default":0},{"name":"disabled","default":false},
 {"name":"fallback","metadata":{"extern.cli":{"default":""}}}
 ]}}}`)}}
	var got []bool
	for _, p := range cmd.Help().Parameters {
		got = append(got, p.Required)
	}
	if !slices.Equal(got, []bool{true, true, false, false, false, false, false}) {
		t.Fatalf("required inputs %v", got)
	}
}
