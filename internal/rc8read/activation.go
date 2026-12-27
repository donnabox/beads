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
	return activateProfile(raw, digest, false)
}

func activateProfile(raw []byte, digest string, graph bool) (leafType, error) {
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
	extra := 3
	if graph {
		extra++
	}
	if len(rows) != len(locked)+extra {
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
		allowed := "id type authority body storageClass"
		relationship := graph && kind == "RelationshipType"
		if relationship {
			allowed += " metadata"
		}
		projected := kind == "BeadType" || relationship
		if (!projected && kind != "Package" && kind != "PackageDefinition") || ext[kind] != nil ||
			!conforms("Resource", r) || !conforms(kind, r["body"]) || !hasOnly(r, allowed) ||
			classPresent != projected || (projected && r["storageClass"] != "intrinsic") ||
			!hasOnly(obj(r["id"]), "id rev") {
			return zero, invalidReply
		}
		if rev := str(obj(r["id"])["rev"]); rev == "" || rev != extensionRevision(r) {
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
	if graph {
		roles := checkGraph(ext, verified.points)
		if roles == nil {
			return zero, invalidReply
		}
		return leafType{name: key, authority: a, installed: rows, graph: roles}, nil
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
