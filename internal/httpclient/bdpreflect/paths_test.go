package bdpreflect

import (
	"fmt"
	"testing"
)

func TestPlacement(t *testing.T) {
	for _, tt := range []struct{ name, pkg, md, want string }{
		{"default", "{}", "{}", "actions/42 false [work issue gate add-waiter]:false"},
		{"nested", `{"extern.cli":{"mount":"/archive/items"}}`, `{"extern.cli":{"name":"gate save","aliases":["old/save","/archive/items/new","/archive/items2/new","/global"],"hidden":true}}`, "actions/42 true [archive items gate save]:false [archive items old save]:false [archive items new]:false [archive items2 new]:true [global]:true"},
		{"root", `{"extern.cli":{"mount":"/"}}`, `{"extern.cli":{"aliases":["/save","another"]}}`, "actions/42 false [issue gate add-waiter]:false [save]:false [another]:false"},
		{"explicit", "", `{"extern.cli":{"name":"unused","aliases":["unused"]},"bdp.cli.paths":[{"words":["archive","save"],"outside":false},{"words":["save"],"outside":true}]}`, "actions/42 false [archive save]:false [save]:true"},
		{"outsidePrimary", "", `{"bdp.cli.paths":[{"words":["save"],"outside":true}]}`, ""},
		{"extension", "", `{"bdp.cli.paths":[{"words":["archive","save"],"outside":false},{"words":["archive","save","extra"],"outside":true}]}`, ""},
		{"global", "", `{"bdp.cli.paths":[{"words":["save"],"outside":false},{"words":["other"],"outside":true}]}`, ""},
		{"lateInside", "", `{"bdp.cli.paths":[{"words":["a","b","c"],"outside":false},{"words":["a","d"],"outside":true},{"words":["a","e"],"outside":false}]}`, ""},
		{"longMount", "", `{"bdp.cli.paths":[{"words":["a","b","c"],"outside":false},{"words":["a","d"],"outside":true}]}`, "actions/42 false [a b c]:false [a d]:true"},
		{"missing", "", "{}", ""},
		{"relative", `{"extern.cli":{"mount":"bad"}}`, "{}", ""},
		{"emptyMount", `{"extern.cli":{"mount":"/a/"}}`, "{}", ""},
		{"invalidPkg", `{"extern.cli":null}`, "{}", ""},
		{"empty", "{}", `{"bdp.cli.paths":[]}`, ""},
		{"alias", "{}", `{"extern.cli":{"aliases":["ok","/bad//path"]}}`, ""},
		{"null", "{}", `{"extern.cli":{"aliases":null}}`, ""},
		{"hidden", "{}", `{"extern.cli":{"hidden":"false"}}`, ""},
		{"name", "{}", `{"extern.cli":{"name":"a  b"}}`, ""},
		{"flag", "{}", `{"extern.cli":{"name":"--bad"}}`, ""},
		{"mode", "{}", `{"extern.cli":{"modeOf":{"of":"save","flag":"other"}}}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := Binding{Operation: []byte(`{"id":{"id":"actions/42"},"body":{"memberName":"issue/gate/addWaiter"},"metadata":` + tt.md + "}")}
			if tt.pkg != "" {
				b.Package = []byte(`{"body":{"name":"work"},"metadata":` + tt.pkg + "}")
			}
			p, err := b.Placement()
			if tt.want == "" {
				if err == nil || len(p.Paths) != 0 {
					t.Fatalf("accepted %+v", p)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := fmt.Sprintf("%s %t", p.Target, p.Hidden)
			for _, path := range p.Paths {
				got += fmt.Sprintf(" %v:%t", path.Words, path.Outside)
			}
			if got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestPlacementOpaqueMetadata(t *testing.T) {
	b := Binding{Operation: []byte(`{"id":{"id":"actions/42"},"body":{"memberName":"save"},"metadata":{"other":1e400,"bdp.cli.paths":[{"words":["save"],"outside":false}]}}`)}
	p, err := b.Placement()
	if err != nil || p.Target != "actions/42" || len(p.Paths) != 1 {
		t.Fatalf("%+v %v", p, err)
	}
}
