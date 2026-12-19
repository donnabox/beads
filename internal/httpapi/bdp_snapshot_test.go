package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"testing/fstest"

	"github.com/steveyegge/beads/internal/bdpbead"
)

func TestGenericSnapshot(t *testing.T) {
	files := fstest.MapFS{
		"base.yaml": {Data: []byte(`package: base
authority: urn:base
version: "1"
beadTypes:
  Record:
    abstract: true
    titleProperty: heading
    properties:
      heading:
        type: string
`)},
		"app.yaml": {Data: []byte(`package: app
authority: urn:app
version: "1"
imports:
  base:
    version: "1"
    authority: urn:base
beadTypes:
  Entry:
    refines: base.Record
    properties: {}
`)},
		"set1.schema.json": {Data: []byte(`{"$defs":{"base.Record":{"type":"object"},"app.Entry":{"type":"object","required":["heading","level"],"properties":{"heading":{"type":"string"},"level":{"type":"integer","multipleOf":1}},"additionalProperties":false}}}`)},
	}
	digests := map[string]string{}
	for k, v := range files {
		digests[k] = fmt.Sprintf("%x", sha256.Sum256(v.Data))
	}
	raw, err := json.Marshal(map[string]any{"profile": "rc7-model-experiment", "authorities": map[string]string{"base": "urn:base", "app": "urn:app"}, "sha256": digests})
	if err != nil {
		t.Fatal(err)
	}
	pin := fmt.Sprintf("%x", sha256.Sum256(raw))
	files["manifest.json"] = &fstest.MapFile{Data: raw}
	reg, err := LoadGenericRegistry(files, pin, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := bdpbead.Bead{ID: "test/rules", TypeRef: bdpbead.TypeRef{Authority: "urn:app", Type: "Entry"}, Body: bdpbead.Object{"heading": json.RawMessage(`"Demo"`), "level": json.RawMessage("3")}}
	for _, name := range []string{"Entry", "app/Entry", "sys/packages/app/Entry", "/sys/packages/app/Entry"} {
		if got, err := reg.ResolveType(bdpbead.TypeRef{Type: name}); err != nil || got != b.TypeRef {
			t.Fatalf("resolve %s: %v %v", name, got, err)
		}
	}
	row, err := reg.Encode("bd-1", b)
	if err != nil || row.Title != "Demo" || !reg.Is(b.TypeRef, bdpbead.TypeRef{Authority: "urn:base", Type: "Record"}) {
		t.Fatal(row, err)
	}
	b.Body["level"] = json.RawMessage("1.25")
	if _, err := reg.Encode("bd-1", b); err == nil {
		t.Fatal("accepted fractional level")
	}
	files["app.yaml"].Data = append(files["app.yaml"].Data, ' ')
	if _, err := LoadGenericRegistry(files, pin, reg); err == nil {
		t.Fatal("accepted modified package")
	}
}
