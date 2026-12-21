// Package bdpcatalog loads complete Lumen package members for dispatch and
// reflection. Source type expressions index the native validation schemas.
package bdpcatalog

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"strings"
	"sync"
)

// experimentalFiles holds independent, pinned catalog profiles.
//
//go:embed experimental/asdesired core reads oss
var experimentalFiles embed.FS

const experimentalDir = "experimental/asdesired"

// A Catalog is a package with its schema bundles loaded.
type Catalog struct {
	// Pack is the catalog's `pack` name.
	Pack string
	// Commit is the bdp commit the catalog was vendored from (PIN).
	Commit  string
	ops     map[string]*Operation
	order   []string
	schemas *Schemas
}

// An Operation is one callable: a package member addressed by Path, which
// is `<package>/<name>` (`stdlib/show`, `issue/dep/add`).
type Operation struct {
	InstalledID string // Model resource address, independent of Path.
	// Member is the compiler output, including body and all metadata.
	Member              json.RawMessage
	Authority, Revision string
	Path                string
	CLI                 string   // command name, including any parent command segments
	CLIAliases          []string // Alternate mounts declared by extern.cli.aliases.
	Package             string
	Name                string
	Safe                bool
	Idempotent          bool
	Returns             string
	ResponseFormat      []string // Split profile success encodings, in preference order.
	About               string
	Params              []*Parameter
	byName              map[string]*Parameter
	schemas             *Schemas
}

// A Parameter is one declared parameter, its type expression lowered to a
// schema.
type Parameter struct {
	Name     string
	Type     string
	Required bool
	About    string
	// Metadata is the parameter's metadata, verbatim (extern.cli hints).
	Metadata json.RawMessage
	schema   node
}

// Param is the parameter named name, or nil.
func (o *Operation) Param(name string) *Parameter { return o.byName[name] }

// Validate checks one argument value against the parameter's type. A nil
// error means the value is a member of the type.
func (o *Operation) Validate(p *Parameter, value json.RawMessage) error {
	v, err := decodeValue(value)
	if err != nil {
		return &ValidationError{Reason: "is not JSON: " + err.Error()}
	}
	if e := o.schemas.validate(p.schema, v, "", 0); e != nil {
		return e
	}
	return nil
}

// ValidateType checks a value against a Lumen type expression over the
// catalog's bundles, such as a declared return type.
func (c *Catalog) ValidateType(expr string, value json.RawMessage) error {
	return c.schemas.validateType(expr, value)
}

// ValidateResult resolves the return type in the operation's own bundle.
// A joined catalog can install operations from several independent bundles.
func (o *Operation) ValidateResult(value json.RawMessage) error {
	return o.schemas.validateType(o.Returns, value)
}

func (s *Schemas) validateType(expr string, value json.RawMessage) error {
	n, err := s.typeSchema(expr)
	if err != nil {
		return err
	}
	v, err := decodeValue(value)
	if err != nil {
		return &ValidationError{Reason: "is not JSON: " + err.Error()}
	}
	if e := s.validate(n, v, "", 0); e != nil {
		return e
	}
	return nil
}

// Declares reports whether a type expression names types the catalog's
// bundles declare (or Lumen's built-ins), so that ValidateType can check a
// value against it.
func (c *Catalog) Declares(expr string) bool {
	_, err := c.schemas.typeSchema(expr)
	return err == nil
}

// Op is the operation at path, or nil.
func (c *Catalog) Op(path string) *Operation { return c.ops[path] }

// Ops lists the catalog's operations in its own order.
func (c *Catalog) Ops() []*Operation {
	out := make([]*Operation, 0, len(c.order))
	for _, p := range c.order {
		out = append(out, c.ops[p])
	}
	return out
}

// Asdesired is the vendored asdesired catalog, loaded once.
var Asdesired = sync.OnceValues(func() (*Catalog, error) {
	sub, err := fs.Sub(experimentalFiles, experimentalDir)
	if err != nil {
		return nil, err
	}
	return Load(sub)
})

// Reflected is the demo pack. Preserve the source catalog identity and
// immutable operation paths so installed clients keep using the same wire API.
const ReflectedPack = "reflected"

var Reflected = sync.OnceValues(func() (*Catalog, error) {
	source, err := Asdesired()
	if err != nil {
		return nil, err
	}
	view := *source
	view.Pack = ReflectedPack
	return &view, nil
})

// Only compatibility test binaries link the archived catalog. No production
// flag, filesystem path or connected server can provide its contents.
var proposedFixture func() (*Catalog, error)

// RegisterProposedFixture is called only at initialization by the test harness.
func RegisterProposedFixture(files embed.FS) {
	proposedFixture = sync.OnceValues(func() (*Catalog, error) {
		return loadCatalog(files, "proposed", "urn:beads:proposed:")
	})
}

func Proposed() (*Catalog, error) {
	if proposedFixture == nil {
		return nil, fmt.Errorf("BD_EXPERIMENTAL_PROPOSED is retired. Unset it and use the installed BDP packages")
	}
	return proposedFixture()
}

// The isolated Core fixture has a pinned identity independent of the local
// installation path and the commit that generated the members.
const (
	ModelAuthorityID       = "https://pkg.gastownhall.dev/model"
	ModelAuthorityRevision = "3cba332cfb16603cc965bd49fcd5eb4846c8948c"
	CoreAuthorityID        = "https://pkg.gastownhall.dev/core"
	CoreAuthorityRevision  = "3cba332cfb16603cc965bd49fcd5eb4846c8948c"
	CoreListMaxLimit       = 1000
)

// CoreWrites is the isolated Package/Core draft. It has its own Issue body
// schemas, and no dependency on either historical operation catalog.
var CoreWrites = sync.OnceValues(func() (*Catalog, error) {
	sub, err := fs.Sub(experimentalFiles, "core")
	if err != nil {
		return nil, err
	}
	return loadCatalog(sub, "core", "https://pkg.gastownhall.dev/")
})

// GenericCoreRevision is a local profile, SHA256 of core/PIN followed by
// "model.Authority=model.AbsoluteUri". It is not a published BDP commit.
const GenericCoreRevision = "43f4acee8061044a5001d81d24782b098e66d2a7e6d80e0064b21d7771846548"

// GenericCore is isolated from CoreWrites. RC7 Model defines Authority
// as AbsoluteUri. The RC6 catalog still uses ResourceRef. Rebind only
// the value schema and its inline copies, never a legacy caller's pin.
var GenericCore = sync.OnceValues(func() (*Catalog, error) {
	dir, err := fs.Sub(experimentalFiles, "core")
	if err != nil {
		return nil, err
	}
	c, err := loadCatalog(dir, "core", "https://pkg.gastownhall.dev/")
	if err != nil {
		return nil, err
	}
	defs := c.schemas.bundles["core.schema.json"]
	if defs["model.AbsoluteUri"] == nil {
		return nil, fmt.Errorf("missing AbsoluteUri schema")
	}
	defs["model.Authority"] = map[string]any{"$ref": "#/$defs/model.AbsoluteUri"}
	for _, op := range c.Ops() {
		var member map[string]any
		if err := json.Unmarshal(op.Member, &member); err != nil {
			return nil, err
		}
		if err := bindTypeAuthority(member); err != nil {
			return nil, err
		}
		id, _ := member["id"].(map[string]any)
		body, _ := member["body"].(map[string]any)
		authority, _ := body["packageAuthority"].(map[string]any)
		if id["rev"] != CoreAuthorityRevision || authority["rev"] != CoreAuthorityRevision {
			return nil, fmt.Errorf("unexpected generic Core base")
		}
		id["rev"], authority["rev"], op.Revision = GenericCoreRevision, GenericCoreRevision, GenericCoreRevision
		op.Member, err = json.Marshal(member)
		if err != nil {
			return nil, err
		}
	}
	return c, nil
})

// SnapshotCore binds the five generic operations to the reviewed RC7
// authorities. Keep the other installations immutable even in the same process.
const (
	SnapshotModelURI = "urn:bdp:rc7:d6b527c82d62dda35bc72d571d635c638a73fb8ea170b998292db83ea4c4d991:model"
	SnapshotCoreURI  = "urn:bdp:rc7:d6b527c82d62dda35bc72d571d635c638a73fb8ea170b998292db83ea4c4d991:core"
)

var SnapshotCore = sync.OnceValues(func() (*Catalog, error) {
	base, err := GenericCore()
	if err != nil {
		return nil, err
	}
	c := *base
	c.ops = make(map[string]*Operation, len(base.ops))
	for path, original := range base.ops {
		op := *original
		var rep map[string]any
		if err := json.Unmarshal(original.Member, &rep); err != nil {
			return nil, err
		}
		body, ok := rep["body"].(map[string]any)
		if !ok || body["memberName"] != op.Name {
			return nil, fmt.Errorf("invalid Core descriptor %s", path)
		}
		rep["authority"] = SnapshotModelURI
		body["packageAuthority"] = SnapshotCoreURI
		op.Authority = SnapshotCoreURI
		// In the RC7 Model the signature determines transport formats.
		// Remove the old wire fields before hashing this private copy.
		delete(body, "responseFormat")
		delete(body, "requestFormat")
		if path == "core/list" {
			if err := ReflectProjectedSequence(body, "core.list.success"); err != nil {
				return nil, err
			}
		}
		// The RC7 declaration adds ifAbsent after upsert. Both are optional
		// booleans. Extend only the isolated copy, including its binder,
		// before deriving the descriptor revision.
		if path == "core/update" {
			signature, _ := body["signature"].(map[string]any)
			params, _ := signature["parameters"].([]any)
			if len(params) == 0 || len(params) != len(op.Params) || op.Param("upsert") == nil || op.Param("ifAbsent") != nil {
				return nil, fmt.Errorf("unexpected RC7 update signature")
			}
			last, _ := params[len(params)-1].(map[string]any)
			if last["name"] != "upsert" || last["required"] != false {
				return nil, fmt.Errorf("unexpected Core upsert parameter")
			}
			signature["parameters"] = append(params, map[string]any{"name": "ifAbsent", "required": false, "type": last["type"]})
			guard := *op.Param("upsert")
			guard.Name = "ifAbsent"
			guard.Metadata = nil
			guard.About = ""
			op.Params = append(op.Params[:len(op.Params):len(op.Params)], &guard)
			op.byName = maps.Clone(op.byName)
			op.byName[guard.Name] = &guard
		}
		// The installed descriptor revision identifies its own content, not the
		// revision of the old ResourceRef authority.
		rep["id"] = map[string]string{"id": op.InstalledID}
		raw, err := json.Marshal(rep)
		if err != nil {
			return nil, err
		}
		op.Revision = fmt.Sprintf("%x", sha256.Sum256(raw))
		rep["id"] = map[string]string{"id": op.InstalledID, "rev": op.Revision}
		op.Member, err = json.Marshal(rep)
		if err != nil {
			return nil, err
		}
		c.ops[path] = &op
	}
	return &c, nil
})

func bindTypeAuthority(value any) error {
	switch v := value.(type) {
	case []any:
		for _, element := range v {
			if err := bindTypeAuthority(element); err != nil {
				return err
			}
		}
	case map[string]any:
		if v["kind"] == "inline" {
			if text, ok := v["text"].(string); ok && strings.Contains(text, "model.Authority") {
				var schema map[string]any
				if err := json.Unmarshal([]byte(text), &schema); err != nil {
					return err
				}
				defs, _ := schema["$defs"].(map[string]any)
				if defs["model.Authority"] != nil {
					if defs["model.AbsoluteUri"] == nil {
						return fmt.Errorf("missing inline AbsoluteUri")
					}
					defs["model.Authority"] = map[string]any{"$ref": "#/$defs/model.AbsoluteUri"}
					raw, err := json.Marshal(schema)
					if err != nil {
						return err
					}
					v["text"] = string(raw)
				}
			}
		}
		for _, field := range v {
			if err := bindTypeAuthority(field); err != nil {
				return err
			}
		}
	}
	return nil
}

// StdlibReads adds the four installed Set 1 reads without changing the
// independent Core catalog or loading a legacy binding.
var StdlibReads = sync.OnceValues(func() (*Catalog, error) {
	core, err := CoreWrites()
	if err != nil {
		return nil, err
	}
	sub, err := fs.Sub(experimentalFiles, "reads")
	if err != nil {
		return nil, err
	}
	reads, err := loadCatalog(sub, "core", "https://pkg.gastownhall.dev/")
	if err != nil {
		return nil, err
	}
	return joinCatalogs(core, reads)
})

// OSSAuthority identifies the isolated BDP 63d16070 experiment. Its example authority
// is local to this fixture and confers no production identity.
const OSSAuthority = "https://example.invalid/beads-oss"

var OSSPilot = sync.OnceValues(func() (*Catalog, error) {
	base, err := StdlibReads()
	if err != nil {
		return nil, err
	}
	sub, err := fs.Sub(experimentalFiles, "oss")
	if err != nil {
		return nil, err
	}
	oss, err := loadCatalog(sub, "core", "https://example.invalid/")
	if err != nil {
		return nil, err
	}
	return joinCatalogs(base, oss)
})

func joinCatalogs(core, reads *Catalog) (*Catalog, error) {
	combined := *core
	combined.ops = make(map[string]*Operation)
	combined.order = nil
	for _, source := range []*Catalog{core, reads} {
		for _, op := range source.Ops() {
			if combined.ops[op.Path] != nil {
				return nil, fmt.Errorf("duplicate installation %s", op.Path)
			}
			combined.ops[op.Path] = op
			combined.order = append(combined.order, op.Path)
		}
	}
	return &combined, nil
}

// Runtime selects one catalog for binding, validation, dispatch and reflection.
// Never retry a missing proposed operation through the compatibility catalog.
func Runtime() (*Catalog, error) {
	if os.Getenv("BD_EXPERIMENTAL_CORE_WRITES") == "1" {
		if os.Getenv("BD_EXPERIMENTAL_STDLIB_READS") == "1" {
			if os.Getenv("BD_EXPERIMENTAL_BEADS_OSS") == "1" {
				return OSSPilot()
			}
			return StdlibReads()
		}
		return CoreWrites()
	}
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		return Proposed()
	}
	return Reflected()
}

const AuthorityPrefix = "urn:beads:asdesired:"

// Load joins source types to members by qualified path and parameter name.
// Types never supply metadata, requiredness or operation safety.
func Load(dir fs.FS) (*Catalog, error) {
	return loadCatalog(dir, "asdesired", AuthorityPrefix)
}

func responseFormats(raw json.RawMessage) ([]string, error) {
	if raw == nil {
		return []string{"json"}, nil
	}
	var formats []string
	if err := json.Unmarshal(raw, &formats); err != nil || len(formats) == 0 {
		return nil, fmt.Errorf("responseFormat must be a nonempty array")
	}
	seen := map[string]bool{}
	for _, format := range formats {
		if format != "json" && format != "jsonl" {
			return nil, fmt.Errorf("unsupported responseFormat %q", format)
		}
		if seen[format] {
			return nil, fmt.Errorf("duplicate responseFormat %q", format)
		}
		seen[format] = true
	}
	return formats, nil
}

func loadCatalog(dir fs.FS, pack, prefix string) (*Catalog, error) {
	catalogFile, typesFile, kind := "asdesired.members.json", "asdesired.types.json", "operation"
	if pack == "core" {
		catalogFile, typesFile, kind = "members.json", "types.json", "Operation"
	}
	schemas := newSchemas()
	entries, err := fs.ReadDir(dir, ".")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".schema.json") {
			continue
		}
		doc, err := fs.ReadFile(dir, e.Name())
		if err != nil {
			return nil, err
		}
		if err := schemas.addBundle(e.Name(), doc); err != nil {
			return nil, err
		}
	}
	raw, err := fs.ReadFile(dir, catalogFile)
	if err != nil {
		return nil, err
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	data, err := fs.ReadFile(dir, typesFile)
	if err != nil {
		return nil, err
	}
	var types map[string]struct {
		Parameters map[string]string
		Returns    string
	}
	if err := json.Unmarshal(data, &types); err != nil {
		return nil, err
	}
	if len(rows) == 0 || len(rows) != len(types) {
		return nil, fmt.Errorf("members and type expressions disagree")
	}
	c := &Catalog{Pack: pack, ops: map[string]*Operation{}, schemas: schemas}
	for _, row := range rows {
		var member struct {
			ID        struct{ ID string }
			Type      string
			Authority map[string]string
			Metadata  struct {
				Extern struct {
					CLI struct {
						Name    string
						Aliases []string
					}
				}
			}
			Body struct {
				PackageAuthority  struct{ ID, Rev string }
				ResponseFormat    json.RawMessage
				MemberName, About string
				Safe, Idempotent  bool
				Signature         struct {
					Parameters []struct {
						Name, About string
						Required    bool
						Metadata    json.RawMessage
					}
				}
			}
		}
		if err := json.Unmarshal(row, &member); err != nil {
			return nil, err
		}
		b := member.Body
		pkg, ok := strings.CutPrefix(b.PackageAuthority.ID, prefix)
		name := b.MemberName
		key := pkg + "/" + name
		// Model defines Operation. The separate body.packageAuthority
		// identifies the package that defines this particular operation.
		if a := member.Authority; pack == "core" && (len(a) != 3 || a["scope"] != "uri" || a["id"] != ModelAuthorityID || a["rev"] != ModelAuthorityRevision) {
			return nil, fmt.Errorf("%s: invalid Model authority", key)
		}
		if !ok || member.Type != kind || pkg == "" || strings.Contains(pkg, "/") || name == "" || path.Clean(key) != key || b.PackageAuthority.Rev == "" {
			return nil, fmt.Errorf("invalid operation %q", key)
		}
		decl, ok := types[key]
		if !ok || len(decl.Parameters) != len(b.Signature.Parameters) {
			return nil, fmt.Errorf("%s: signature mismatch", key)
		}
		if c.ops[key] != nil {
			return nil, fmt.Errorf("duplicate operation %s", key)
		}
		hint := member.Metadata.Extern.CLI
		cli := hint.Name
		if cli == "" {
			cli = name
		}
		cli = strings.ReplaceAll(strings.Trim(cli, "/"), "/", " ")
		op := &Operation{
			InstalledID: member.ID.ID, Member: row, Authority: b.PackageAuthority.ID, Revision: b.PackageAuthority.Rev,
			Path: key, CLI: cli, CLIAliases: hint.Aliases, Package: pkg, Name: name,
			Safe: b.Safe, Idempotent: b.Safe || b.Idempotent, Returns: decl.Returns, About: b.About,
			byName: map[string]*Parameter{}, schemas: schemas,
		}
		if pack == "core" {
			op.ResponseFormat, err = responseFormats(b.ResponseFormat)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
		}
		if _, err := schemas.typeSchema(decl.Returns); err != nil {
			return nil, fmt.Errorf("%s: %s returns: %w", catalogFile, key, err)
		}
		for _, p := range b.Signature.Parameters {
			if _, dup := op.byName[p.Name]; dup {
				return nil, fmt.Errorf("%s: %s declares parameter %s twice", catalogFile, key, p.Name)
			}
			sch, err := schemas.typeSchema(decl.Parameters[p.Name])
			if err != nil {
				return nil, fmt.Errorf("%s: %s parameter %s: %w", catalogFile, key, p.Name, err)
			}
			if pack == "core" {
				// Generic erasure would let Edit<Metadata> accept a non-object
				// replacement. Use the exact specialized compiler output.
				args, _ := schemas.bundles["core.schema.json"]["Args_"+name].(map[string]any)
				props, _ := args["properties"].(map[string]any)
				if _, ok := props[p.Name]; !ok {
					return nil, fmt.Errorf("%s: missing argument schema for %s", key, p.Name)
				}
				sch = node{bundle: "core.schema.json", schema: props[p.Name]}
			}
			param := &Parameter{Name: p.Name, Type: decl.Parameters[p.Name], Required: p.Required, About: p.About, Metadata: p.Metadata, schema: sch}
			op.Params = append(op.Params, param)
			op.byName[p.Name] = param
		}
		c.ops[key] = op
		c.order = append(c.order, key)
	}
	if pin, err := fs.ReadFile(dir, "PIN"); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(pin))
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "commit "); ok {
				c.Commit = v
			}
		}
	}
	return c, nil
}

// DependencyType maps a stored dependency kind to the concrete Issue relationship.
func DependencyType(kind string) (string, bool) {
	typ, ok := dependencyTypes[kind]
	return typ, ok
}

// Issue relationship paths for the built-in Beads dependency types.
var dependencyTypes = map[string]string{
	"blocks": "issue/Blocks", "parent-child": "issue/ParentChild",
	"conditional-blocks": "issue/ConditionalBlocks", "waits-for": "issue/WaitsFor",
	"related": "issue/Related", "discovered-from": "issue/DiscoveredFrom",
	"replies-to": "issue/RepliesTo", "relates-to": "issue/RelatesTo",
	"duplicates": "issue/Duplicates", "supersedes": "issue/Supersedes",
	"authored-by": "issue/AuthoredBy", "assigned-to": "issue/AssignedTo",
	"approved-by": "issue/ApprovedBy", "attests": "issue/Attests",
	"tracks": "issue/Tracks", "until": "issue/Until", "caused-by": "issue/CausedBy",
	"validates": "issue/Validates", "delegated-from": "issue/DelegatedFrom",
}

// DependencyKind accepts only concrete types represented by Beads.
func DependencyKind(typ string) (string, bool) {
	for kind, name := range dependencyTypes {
		if typ == name {
			return kind, true
		}
	}
	return "", false
}

// ReflectProjectedSequence upgrades the two pinned RC7 finite resource reads
// without changing their materialized array validators. It runs only on trusted
// installation inputs, never on a descriptor supplied by a peer.
func ReflectProjectedSequence(body map[string]any, slot string) error {
	signature, _ := body["signature"].(map[string]any)
	success, _ := signature["success"].(map[string]any)
	inline, _ := success["jsonSchema"].(map[string]any)
	text, _ := inline["text"].(string)
	var schema struct {
		Ref  string                     `json:"$ref"`
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	if success["kind"] != "json-type" || inline["kind"] != "inline" || json.Unmarshal([]byte(text), &schema) != nil || schema.Ref != "#/$defs/"+slot {
		return fmt.Errorf("invalid RC7 result slot %s", slot)
	}
	var array struct {
		Type  string
		Items struct {
			Ref string `json:"$ref"`
		}
	}
	const item = "core.ProjectedResource"
	if json.Unmarshal(schema.Defs[slot], &array) != nil || array.Type != "array" || array.Items.Ref != "#/$defs/"+item || schema.Defs[item] == nil {
		return fmt.Errorf("expected projected resource sequence in %s", slot)
	}
	schema.Ref = array.Items.Ref
	delete(schema.Defs, slot)
	// The older Core array bundle includes this unused compatibility alias.
	delete(schema.Defs, "model.ResourceRef")
	raw, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	inline["text"] = string(raw)
	signature["success"] = map[string]any{"kind": "sequence", "element": success}
	return nil
}
