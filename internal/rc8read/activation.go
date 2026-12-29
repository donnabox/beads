package rc8read

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/steveyegge/beads/internal/bdpbead"
	"golang.org/x/mod/semver"
	"gopkg.in/yaml.v3"
)

func shaHex(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

// The operator approves the entire installation out of band. Never accept
// a digest read from the document itself or delivered by a remote peer.
// Require the exact embedded installation plus one closed record extension.
func activate(raw []byte, digest string) (leafType, error) {
	var zero leafType
	if len(raw) > 8<<20 || shaHex(raw) != digest || !bdpbead.UniqueJSON(raw) {
		return zero, invalidReply
	}
	var rows []object
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&rows) != nil {
		return zero, invalidReply
	}
	locked := descriptors()
	if len(rows) != len(locked)+3 {
		return zero, invalidReply
	}
	subset := make([]any, 0, len(locked))
	expected := map[string]object{}
	for _, r := range locked {
		expected[rowID(r)] = r
	}
	ext := map[string]object{}
	seen := map[string]bool{}
	for _, r := range rows {
		id := rowID(r)
		if id == "" || seen[id] {
			return zero, invalidReply
		}
		seen[id] = true
		if want := expected[id]; want != nil {
			if !reflect.DeepEqual(r, want) {
				return zero, invalidReply
			}
			subset = append(subset, r)
			continue
		}
		kind := str(r["type"])
		_, classPresent := r["storageClass"]
		if kind != "Package" && kind != "PackageDefinition" && kind != "BeadType" || ext[kind] != nil || !conforms("Resource", r) || !conforms(kind, r["body"]) || !hasOnly(r, "id type authority body storageClass") || classPresent != (kind == "BeadType") || classPresent && r["storageClass"] != "intrinsic" || !hasOnly(obj(r["id"]), "id rev") || str(obj(r["id"])["rev"]) == "" || str(obj(r["id"])["rev"]) != extensionRevision(r) {
			return zero, invalidReply
		}
		ext[kind] = r
	}
	if len(subset) != len(locked) {
		return zero, invalidReply
	}
	// This local validation base is only used for scope-relative ID syntax.
	verified, e := installation("http://127.0.0.1/", object{"installation": subset})
	if e != nil {
		return zero, e
	}
	model := verified.points["sys/packages/model"]
	authority := str(obj(model["body"])["packageAuthority"])
	pkg, def, leaf := ext["Package"], ext["PackageDefinition"], ext["BeadType"]
	pb, db, lb := obj(pkg["body"]), obj(def["body"]), obj(leaf["body"])
	a := str(pb["packageAuthority"])
	u, e := url.Parse(a)
	if e != nil || !u.IsAbs() || a == authority || a == obj(verified.points["sys/packages/core"]["body"])["packageAuthority"] {
		return zero, invalidReply
	}
	for _, r := range ext {
		if r["authority"] != authority || obj(r["body"])["packageAuthority"] != a {
			return zero, invalidReply
		}
	}
	name, key := str(pb["name"]), str(lb["memberName"])
	v := "v" + str(pb["version"])
	if !localName.MatchString(name) || !localName.MatchString(key) || !semver.IsValid(v) || semver.Canonical(v)+semver.Build(v) != v || rowID(pkg) != "sys/packages/"+name || rowID(leaf) != rowID(pkg)+"/"+key {
		return zero, invalidReply
	}
	doc := str(db["document"])
	if !hasOnly(db, "packageAuthority document") || rowID(def) != "sys/definitions/"+shaHex([]byte(doc)) || !reflect.DeepEqual(pb["definition"], def["id"]) || !reflect.DeepEqual(lb["definition"], def["id"]) {
		return zero, invalidReply
	}
	if !hasOnly(pb, "name version packageAuthority definition members imports") || !reflect.DeepEqual(pb["members"], object{key: object{"id": rowID(leaf)}}) || !reflect.DeepEqual(pb["imports"], object{"model": model["id"]}) {
		return zero, invalidReply
	}
	parent := object{"authority": authority, "memberName": "Bead"}
	if !hasOnly(lb, "packageAuthority memberName definition supertypes refines bodySchema") || !reflect.DeepEqual(lb["supertypes"], []any{parent}) || !reflect.DeepEqual(lb["refines"], object{"kind": "type-ref", "id": parent}) {
		return zero, invalidReply
	}
	header, ok := strings.CutPrefix(doc, "---\n")
	front, _, end := strings.Cut(header, "\n---\n")
	var decl object
	if !ok || !end || yaml.Unmarshal([]byte(front), &decl) != nil || !hasOnly(decl, "package version authority imports beadTypes") || decl["package"] != name || decl["version"] != pb["version"] || decl["authority"] != a || !reflect.DeepEqual(decl["imports"], object{"model": object{"authority": authority, "version": obj(model["body"])["version"]}}) {
		return zero, invalidReply
	}
	types := obj(decl["beadTypes"])
	record := obj(types[key])
	if len(types) != 1 || !hasOnly(record, "refines properties") || record["refines"] != "model.Bead" {
		return zero, invalidReply
	}
	validate := recordValidator(obj(record["properties"]), obj(lb["bodySchema"]))
	if validate == nil {
		return zero, invalidReply
	}
	return leafType{name: key, authority: a, installed: rows, accepts: validate}, nil
}

// Derive the supported schema from declarations. No dynamic references,
// implicit defaults, validators from the network or undeclared properties.
func recordValidator(props, body object) func(object) bool {
	inline := obj(body["jsonSchema"])
	if len(props) == 0 || !hasOnly(body, "kind jsonSchema") || body["kind"] != "json-type" || !hasOnly(inline, "kind text") || inline["kind"] != "inline" {
		return nil
	}
	raw := []byte(str(inline["text"]))
	if !bdpbead.UniqueJSON(raw) {
		return nil
	}
	schema := unpack(raw)
	if !hasOnly(schema, "type properties required additionalProperties $defs") || schema["type"] != "object" || schema["additionalProperties"] != false || !reflect.DeepEqual(schema["$defs"], object{}) {
		return nil
	}
	required := map[string]bool{}
	if v, present := schema["required"]; present {
		names, ok := v.([]any)
		if !ok {
			return nil
		}
		for _, v := range names {
			k := str(v)
			if props[k] == nil || required[k] {
				return nil
			}
			required[k] = true
		}
	}
	fields := object{}
	for _, k := range slices.Sorted(maps.Keys(props)) {
		prop := obj(props[k])
		if !localName.MatchString(k) || !hasOnly(prop, "type optional") || !bools(prop, "optional") || required[k] == (prop["optional"] == true) {
			return nil
		}
		switch prop["type"] {
		case "string":
			fields[k] = object{"type": "string"}
		case "model.integer":
			fields[k] = object{"type": "integer"}
		default:
			return nil
		}
	}
	if !reflect.DeepEqual(schema["properties"], fields) {
		return nil
	}
	return func(value object) bool {
		if value == nil {
			return false
		}
		for k := range required {
			if _, ok := value[k]; !ok {
				return false
			}
		}
		for k, v := range value {
			switch obj(fields[k])["type"] {
			case "string":
				if _, ok := v.(string); !ok {
					return false
				}
			case "integer":
				n, ok := v.(json.Number)
				if !ok {
					return false
				}
				if key, err := keyFor(n, true); err != nil || !key.num.IsInt() {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
}

// Match the installation renderer on this profile's ASCII descriptors.
func extensionRevision(row object) string {
	r := maps.Clone(row)
	r["id"] = object{"id": rowID(row)}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(r) != nil {
		return ""
	}
	for _, b := range buf.Bytes() {
		if b >= 128 {
			return ""
		}
	}
	return shaHex(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
}

// activateOperator keeps the sealed leaf catalog separate from the optional
// local survey fixture. The operator pins the envelope, including the original
// leaf catalog text. No bindings or projected CLI paths come from the network.
func activateOperator(raw []byte, digest string) (leafType, error) {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return activate(raw, digest)
	}
	var zero leafType
	if len(raw) > 8<<20 || shaHex(raw) != digest || !bdpbead.UniqueJSON(raw) {
		return zero, invalidReply
	}
	cfg := unpack(raw)
	doc := str(cfg["survey"])
	if !hasOnly(cfg, "installation survey") || shaHex([]byte(doc)) != "d44fb0e059f7d48770840c65c77c410905811384c98ece3bde8a49d2db3f5fb0" {
		return zero, invalidReply
	}
	data := []byte(str(cfg["installation"]))
	t, err := activate(data, shaHex(data))
	if err != nil {
		return zero, err
	}
	var declaration object
	if yaml.Unmarshal([]byte(doc), &declaration) != nil {
		return zero, invalidReply
	}
	v := view{installed: t.installed}
	model := v.member("sys/packages/model")
	imported := obj(obj(declaration["imports"])["model"])
	if imported["authority"] != model["authority"] || imported["version"] != obj(model["body"])["version"] {
		return zero, invalidReply
	}
	binding := str(declaration["package"])
	authority := str(declaration["authority"])
	for _, r := range t.installed {
		if obj(r["body"])["packageAuthority"] == authority {
			return zero, invalidReply
		}
	}
	t.surveyID = "actions/measure-sample"
	def := object{"type": "PackageDefinition", "authority": model["authority"], "id": object{"id": "sys/definitions/" + shaHex([]byte(doc))}, "body": object{"document": doc, "packageAuthority": authority}}
	obj(def["id"])["rev"] = extensionRevision(def)
	members := object{}
	pkg := object{"type": "Package", "authority": model["authority"], "id": object{"id": "sys/packages/" + binding}, "body": object{"definition": def["id"], "imports": object{"model": model["id"]}, "name": binding, "version": declaration["version"], "packageAuthority": authority, "members": members}}
	rows := []object{def, pkg}
	for name, decl := range obj(declaration["operations"]) {
		members[name] = object{"id": t.surveyID}
		op := obj(decl)
		metadata := maps.Clone(obj(op["$metadata"]))
		if metadata == nil {
			metadata = object{}
		}
		metadata["bdp.cli.paths"] = defaultPlacement(binding, name)
		parameters := []any{}
		for field, rawParam := range obj(op["parameters"]) {
			p := obj(rawParam)
			parameters = append(parameters, object{"name": field, "type": object{"kind": "scalar", "of": p["type"]}, "required": p["optional"] != true, "about": obj(p["$metadata"])["description"]})
		}
		sig := object{"parameters": parameters, "success": object{"kind": "scalar", "of": obj(op["success"])["type"]}}
		body := object{"memberName": name, "definition": def["id"], "packageAuthority": authority, "about": op["about"], "safe": op["safe"], "idempotent": op["idempotent"], "signature": sig}
		rows = append(rows, object{"type": "Operation", "authority": model["authority"], "storageClass": "intrinsic", "id": members[name], "body": body, "metadata": metadata})
	}
	obj(pkg["id"])["rev"] = extensionRevision(pkg)
	if len(rows) != 3 {
		return zero, invalidReply
	}
	for _, row := range rows {
		if v.member(rowID(row)) != nil || !conforms("Resource", row) || !conforms(str(row["type"]), row["body"]) {
			return zero, invalidReply
		}
	}
	t.installed = append(t.installed, rows...)
	return t, nil
}

func defaultPlacement(binding, member string) []any {
	words := []any{binding}
	for _, segment := range strings.Split(member, "/") {
		words = append(words, dashed(segment))
	}
	return []any{object{"words": words, "outside": false}}
}

func (t leafType) protectedCount() int {
	if t.surveyID != "" {
		return 8
	}
	return 6
}
