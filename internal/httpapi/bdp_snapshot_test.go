package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"testing/fstest"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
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

func TestRC7ProfileAdmission(t *testing.T) {
	for _, pin := range []string{annotationProfilePin, nominalPin} {
		if !isCombined(pin) || !isNominal(pin) {
			t.Fatal("nominal profile rejected")
		}
	}
	if isNominal(linkedPin) || isCombined("unknown") {
		t.Fatal("unrecognized profile admitted")
	}
	files, pin, err := RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if pin != annotationProfilePin {
		t.Fatal("built-in digest changed")
	}
	if _, err := NewRC7Verifier(files, combinedPin); err == nil {
		t.Fatal("client accepted wrong profile")
	}
	var c Config
	if err := c.InstallRC7Operations(files, "unknown", true); err == nil {
		t.Fatal("unknown catalog silently downgraded")
	}
	if err := c.InstallRC7Operations(files, combinedPin, true); err == nil {
		t.Fatal("server accepted wrong profile")
	}
}

func TestRC7VersionedMember(t *testing.T) {
	files, pin, err := RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	verify, err := NewRC7Verifier(files, pin)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("testdata/rc7-versioned.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []json.RawMessage
	if err = json.Unmarshal(raw, &rows); err != nil || len(rows) != 10 {
		t.Fatal(err, len(rows))
	}
	for _, row := range rows {
		var m map[string]any
		if err = json.Unmarshal(row, &m); err != nil {
			t.Fatal(err)
		}
		key := m["id"].(map[string]any)
		id := key["id"].(string)
		if !verify(id, row) || verify(id+"/foreign", row) {
			t.Fatalf("bad address binding: %s", id)
		}
		body := m["body"].(map[string]any)
		cli := m["metadata"].(map[string]any)["extern.cli"].(map[string]any)
		reject := func(field map[string]any, k string, val any) {
			t.Helper()
			old, had := field[k]
			field[k] = val
			bad, err := json.Marshal(m)
			if err != nil || verify(id, bad) {
				t.Fatalf("%s admitted altered %s", id, k)
			}
			if had {
				field[k] = old
			} else {
				delete(field, k)
			}
		}
		reject(key, "rev", "")
		reject(key, "scope", "foreign")
		reject(key, "id", "other")
		reject(m, "authority", "other")
		reject(m, "type", "Alias")
		reject(m, "storageClass", "durable")
		reject(body, "packageAuthority", "other")
		reject(body, "memberName", "other")
		reject(body, "limits", map[string]any{"maxLimit": 99999})
		reject(body, "signature", map[string]any{})
		reject(cli, "name", "alternate")
		reject(cli, "mount", "/other")
		reject(cli, "aliases", []string{"other"})
		params := body["signature"].(map[string]any)["parameters"].([]any)
		if id == "sys/packages/core/list" {
			// Derive the only accepted variation from the trusted fixture.
			if err := bdpcatalog.ReflectProjectedSequence(body, "core.list.success"); err != nil {
				t.Fatal(err)
			}
			seq, err := json.Marshal(m)
			if err != nil || !verify(id, seq) {
				t.Fatal("rejected versioned sequence")
			}
			reject(body["limits"].(map[string]any), "maxLimit", 51)
			reject(cli, "name", "other")
			reject(body, "packageAuthority", "other")
			result := body["signature"].(map[string]any)["success"].(map[string]any)
			reject(result, "element", map[string]any{"kind": "json-type"})
		}
		if id == "sys/packages/stdlib/graph" {
			reject(body["limits"].(map[string]any), "selector", true)
			reject(params[3].(map[string]any), "default", 2)
		}
		if len(params) > 0 {
			p := params[0].(map[string]any)
			reject(p, "metadata", map[string]any{"extern.cli": map[string]any{"default": true}})
			reject(p, "type", "string")
		}
	}
}

func TestRC7ClientOnlyInventory(t *testing.T) {
	files, pin, err := RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	verify, err := NewRC7Verifier(files, pin)
	if err != nil {
		t.Fatal(err)
	}
	// Same installed address, different authority, argument and receipt.
	// Only a verified versioned peer may expose the prior key -> Rev form.
	var old map[string]any
	if err := json.Unmarshal([]byte(`{"id":{"id":"sys/packages/memory/forget"},"type":"Operation","authority":"urn:bdp:rc7:252b7e2251de2712cfe189cb801e6b092603dea1d71975ed746530e86be70aa9:model","body":{"packageAuthority":"urn:bdp:rc7:e6df75be08fc476e84f4a85f5bde75784c7aa7edbf851511fdce6ba44cfb460b:memory","memberName":"forget","signature":{"parameters":[{"name":"key","type":{"kind":"ref"},"required":true,"about":"The Memory's id (positional 0).","metadata":{"extern.cli":{"positional":0}}}],"success":{"kind":"scalar","of":"string"},"returns":{"about":"The tombstone \u0060Rev\u0060."}},"idempotent":true,"about":"Retire a Memory and return its tombstone revision."},"metadata":{"extern.cli":{"aliases":["/forget"],"name":"forget"}}}`), &old); err != nil {
		t.Fatal(err)
	}
	remote := map[string]any{"sys/packages/memory/forget": old}
	var server Config
	if err := server.InstallRC7Operations(files, pin, true); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, op := range server.domainOps {
		if op.name == "forget" {
			found = true
			if !op.write || op.id != "sys/packages/memory/forget" || !verify(op.id, op.member) || op.args([]byte(`{"key":{"id":"sample"}}`)) == nil || op.args([]byte(`{"target":{"id":"sample"}}`)) != nil {
				t.Fatal("wrong retirement contract")
			}
		}
	}
	if !found {
		t.Fatal("missing Memory retirement")
	}
	for id, v := range remote {
		m := v.(map[string]any)
		raw, _ := json.Marshal(m)
		if verify(id, raw) {
			t.Fatal("unreviewed wrapper", id)
		}
		m["id"].(map[string]any)["rev"] = "peer-revision"
		m["storageClass"] = "intrinsic"
		cli := m["metadata"].(map[string]any)["extern.cli"].(map[string]any)
		cli["mount"] = "/"
		if id == "sys/packages/memory/forget" {
			cli["mount"] = "/memory"
		}
		raw, _ = json.Marshal(m)
		if !verify(id, raw) || verify(id+"/other", raw) {
			t.Fatal("peer binding", id)
		}
		cli["aliases"] = []string{"/hijack"}
		raw, _ = json.Marshal(m)
		if verify(id, raw) {
			t.Fatal("changed alias", id)
		}
	}
}

func TestRC7PackageVisibility(t *testing.T) {
	files, pin, err := RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := cfg.InstallRC7Operations(files, pin, true); err != nil {
		t.Fatal(err)
	}
	if len(cfg.domainPackages) != 3 || cfg.domainPackages[0].id != "sys/packages/memory" || cfg.domainPackages[1].id != "sys/packages/annotation" || cfg.domainPackages[2].id != "sys/packages/model" {
		t.Fatal("expected only complete Memory, Annotation and Model packages")
	}
	if err := cfg.InstallRC7Operations(files, combinedPin, false); err == nil || len(cfg.domainPackages) != 3 {
		t.Fatal("failed installation must retain prior bindings")
	}
	if err := cfg.InstallRC7Operations(files, pin, false); err != nil {
		t.Fatal(err)
	}
	if len(cfg.domainPackages) != 1 || cfg.domainPackages[0].id != "sys/packages/model" {
		t.Fatal("read-only install exposed hidden bindings")
	}
	if len(cfg.domainTypes) != 30 {
		t.Fatal("readable types hidden with their package")
	}
	for _, op := range cfg.domainOps {
		if op.name == "listComments" {
			return
		}
	}
	t.Fatal("readable listComments missing")
}

func TestRC7ModelInstallation(t *testing.T) {
	files, pin, err := RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := cfg.InstallRC7Operations(files, pin, false); err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Body struct {
			Name, Version, PackageAuthority string
			Members                         map[string]struct{ ID string }
		}
	}
	if len(cfg.domainPackages) != 1 {
		t.Fatal("expected readable Model only")
	}
	if err := json.Unmarshal(cfg.domainPackages[0].member, &pkg); err != nil {
		t.Fatal(err)
	}
	if pkg.Body.Name != "model" || pkg.Body.Version != "0.2.3" || len(pkg.Body.Members) != 5 {
		t.Fatal(pkg)
	}
	for name, parent := range map[string]string{"Bead": "", "Package": "Bead", "PackageMember": "Bead", "Operation": "PackageMember", "BeadType": "PackageMember"} {
		id := pkg.Body.Members[name].ID
		if id != "sys/packages/model/"+name {
			t.Fatalf("%s bound to %q", name, id)
		}
		found := false
		for _, r := range cfg.domainTypes {
			if r.id != id {
				continue
			}
			var m struct {
				Authority, Type string
				Body            struct {
					PackageAuthority, MemberName string
					Refines                      struct{ Type string }
					BodySchema                   struct {
						Kind       string
						Properties []struct {
							Name, Access string
							Required     bool
						}
					}
				}
			}
			if err := json.Unmarshal(r.member, &m); err != nil {
				t.Fatal(err)
			}
			if m.Authority != pkg.Body.PackageAuthority || m.Type != "BeadType" || m.Body.PackageAuthority != m.Authority || m.Body.MemberName != name || m.Body.Refines.Type != parent || m.Body.BodySchema.Kind != "record" {
				t.Fatal(name)
			}
			if name == "BeadType" {
				fields := m.Body.BodySchema.Properties
				if len(fields) != 4 || fields[3].Name != "supertypes" || fields[3].Access != "computed" || !fields[3].Required {
					t.Fatal(fields)
				}
			}
			found = true
		}
		if !found {
			t.Fatalf("missing %s", id)
		}
	}
}

func TestRC7SequenceDiscovery(t *testing.T) {
	files, pin, err := RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err = cfg.InstallRC7Operations(files, pin, true); err != nil {
		t.Fatal(err)
	}
	members := map[string]json.RawMessage{"core/list": cfg.genericCore.Op("core/list").Member}
	for _, op := range cfg.domainOps {
		if op.name == "query" {
			members["stdlib/query"] = op.member
		}
	}
	if len(members) != 2 {
		t.Fatal("missing query")
	}
	for path, raw := range members {
		t.Run(path, func(t *testing.T) {
			var rep struct {
				Body struct {
					Signature struct {
						Success struct {
							Kind    string
							Element struct {
								Kind       string
								JSONSchema struct{ Kind, Text string }
							}
						}
					}
				}
			}
			if err := json.Unmarshal(raw, &rep); err != nil {
				t.Fatal(err)
			}
			success := rep.Body.Signature.Success
			var schema struct {
				Ref  string                     `json:"$ref"`
				Defs map[string]json.RawMessage `json:"$defs"`
			}
			if success.Kind != "sequence" || success.Element.Kind != "json-type" || success.Element.JSONSchema.Kind != "inline" || json.Unmarshal([]byte(success.Element.JSONSchema.Text), &schema) != nil || schema.Ref != "#/$defs/core.ProjectedResource" || len(schema.Defs) != 14 {
				t.Fatal("wrong finite sequence")
			}
			for _, key := range []string{"core.ProjectedResource", "model.ResourceId", "core.Provenance", "core.Principal", "model.AbsoluteUri"} {
				if schema.Defs[key] == nil {
					t.Fatal("missing", key)
				}
			}
			id := "sys/packages/" + path
			if !VerifiedRC7Operation(id, raw) {
				t.Fatal("own descriptor refused")
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			m["body"].(map[string]any)["signature"].(map[string]any)["success"].(map[string]any)["kind"] = "stream"
			invalid, err := json.Marshal(m)
			if err != nil || VerifiedRC7Operation(id, invalid) {
				t.Fatal("changed stream contract accepted")
			}
		})
	}
}

func TestRC7CompleteTransferPackages(t *testing.T) {
	files, pin, err := RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := cfg.InstallRC7Operations(files, pin, true); err != nil {
		t.Fatal(err)
	}
	cfg.GenericReads = &bdpbead.Workspace{}
	cfg.GenericWrites = true
	check := func(want bool) {
		t.Helper()
		s := Server{cfg: cfg}
		visible := map[string]json.RawMessage{}
		for _, r := range s.installedResources() {
			visible[r.id] = r.member
		}
		for _, op := range cfg.domainOps {
			visible[op.id] = op.member
		}
		for _, op := range cfg.genericCore.Ops() {
			visible[op.InstalledID] = op.Member
		}
		for name, count := range map[string]int{"core": 9, "stdlib": 5} {
			raw, ok := visible["sys/packages/"+name]
			if ok != want {
				t.Fatalf("%s visible=%v, expected %v", name, ok, want)
			}
			if !ok {
				continue
			}
			var pkg struct {
				Type, Authority string
				Body            struct {
					Name, Version, PackageAuthority string
					Imports, Members                map[string]map[string]string
				}
			}
			if err := json.Unmarshal(raw, &pkg); err != nil {
				t.Fatal(err)
			}
			if pkg.Type != "Package" || pkg.Body.Name != name || pkg.Body.Version != "0.2.3" || len(pkg.Body.Members) != count || pkg.Body.Imports["model"]["id"] != "sys/packages/model" || (name == "stdlib" && pkg.Body.Imports["core"]["id"] != "sys/packages/core") {
				t.Fatalf("bad package %s", raw)
			}
			for alias, ref := range pkg.Body.Imports {
				if visible[ref["id"]] == nil {
					t.Fatalf("unresolved import %s", alias)
				}
			}
			for key, ref := range pkg.Body.Members {
				var child struct {
					Authority string
					Body      struct{ MemberName, PackageAuthority string }
				}
				if len(ref) != 1 || json.Unmarshal(visible[ref["id"]], &child) != nil || child.Authority != pkg.Authority || child.Body.MemberName != key || child.Body.PackageAuthority != pkg.Body.PackageAuthority {
					t.Fatalf("bad binding %s/%s", name, key)
				}
			}
		}
	}
	check(false)
	cfg.GenericImport = true
	check(true)
	cfg.GenericWrites = false
	check(false)
	if err := cfg.InstallRC7Operations(files, pin, false); err != nil {
		t.Fatal(err)
	}
	if len(cfg.transferPackages) != 0 {
		t.Fatal("read-only reinstallation retained transfer package maps")
	}
}
