package rc8read

import (
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// A closed extension profile. Names are supplied by the trusted declaration,
// never inferred from example bodies or from an uploaded snapshot.
type graphRoles struct {
	arc, text, reference, compact, many, readonly, inverse string
}

func propertyNames(nodes map[string]struct{ Properties yaml.Node }, name string, count int) []string {
	p := nodes[name].Properties
	if len(nodes) != 1 || p.Kind != yaml.MappingNode || len(p.Content) != 2*count {
		return nil
	}
	var keys []string
	for i := 0; i < len(p.Content); i += 2 {
		k := p.Content[i]
		if k.ShortTag() != "!!str" || !localName.MatchString(k.Value) {
			return nil
		}
		keys = append(keys, k.Value)
	}
	return keys
}

func graphDeclaration(front []byte, node, arc string) *graphRoles {
	var order struct {
		Types   map[string]struct{ Properties yaml.Node } `yaml:"beadTypes"`
		Schemas map[string]struct{ Properties yaml.Node } `yaml:"beadSchemas"`
	}
	if yaml.Unmarshal(front, &order) != nil {
		return nil
	}
	keys := propertyNames(order.Types, node, 6)
	ends := propertyNames(order.Schemas, arc, 2)
	if keys == nil || ends == nil || ends[0] != "source" || ends[1] != "target" {
		return nil
	}
	return &graphRoles{arc, keys[0], keys[1], keys[2], keys[3], keys[4], keys[5]}
}

func (g graphRoles) declarations(node string) (object, object) {
	args := []any{object{"type": node}}
	links := object{"extern.bdp.relationship": g.arc}
	policy := object{"extern.bdp.reflexive": false, "extern.bdp.onDelete": "restrict"}
	return object{node: object{"refines": "model.Bead", "properties": object{
			g.text:      object{"type": "string"},
			g.reference: object{"type": "core.ref", "arguments": args, "optional": true, "enforce": true},
			g.compact:   object{"type": "core.ref", "arguments": args, "optional": true, "$metadata": links},
			g.many:      object{"type": "array", "items": object{"type": g.arc}, "optional": true},
			g.readonly:  object{"type": "string", "access": "readonly"},
			g.inverse:   object{"type": "array", "items": object{"type": "core.ref", "arguments": args}, "access": "computed"},
		}}}, object{g.arc: object{"refines": "model.Relationship", "$metadata": policy, "properties": object{
			"source": object{"type": "core.ref", "arguments": args, "access": "computed"},
			"target": object{"type": "core.ref", "arguments": args},
		}}}
}

func (g graphRoles) schemas(node, authority string) (object, object) {
	typed := object{"kind": "ref", "to": object{"authority": authority, "memberName": node}}
	rel := object{"authority": authority, "memberName": g.arc}
	text := object{"kind": "scalar", "of": "string"}
	return object{"kind": "record", "open": false, "properties": []any{
			object{"name": g.text, "required": true, "type": text},
			object{"name": g.reference, "required": false, "type": typed},
			object{"name": g.compact, "required": false, "metadata": object{"extern.bdp.relationship": g.arc}, "type": object{"kind": "link", "compact": true, "relationship": rel}},
			object{"name": g.many, "required": false, "type": object{"kind": "array", "element": object{"kind": "link", "compact": false, "relationship": rel}}},
			object{"name": g.readonly, "required": true, "access": "readonly", "type": text},
			object{"name": g.inverse, "required": true, "access": "computed", "type": object{"kind": "array", "element": object{"kind": "ref"}}},
		}}, object{"kind": "record", "open": false, "properties": []any{
			object{"name": "source", "required": true, "type": typed, "access": "computed"},
			object{"name": "target", "required": true, "type": typed},
		}}
}

// Verify both the declaration and the exact published projection. The digest
// alone cannot tell us whether an approved catalog uses supported semantics.
func checkGraph(ext, deps map[string]object) *graphRoles {
	pkg, def, leaf, rel := ext["Package"], ext["PackageDefinition"], ext["BeadType"], ext["RelationshipType"]
	pb, db, lb, rb := obj(pkg["body"]), obj(def["body"]), obj(leaf["body"]), obj(rel["body"])
	node, arc := str(lb["memberName"]), str(rb["memberName"])
	if node == arc || !localName.MatchString(arc) || rowID(rel) != rowID(pkg)+"/"+arc {
		return nil
	}
	members := object{node: object{"id": rowID(leaf)}, arc: object{"id": rowID(rel)}}
	imports, refs := object{}, object{}
	for _, n := range []string{"core", "model"} {
		p := deps["sys/packages/"+n]
		b := obj(p["body"])
		imports[n] = object{"authority": b["packageAuthority"], "version": b["version"]}
		refs[n] = p["id"]
	}
	if !hasOnly(pb, "name version packageAuthority definition members imports") || !reflect.DeepEqual(pb["members"], members) || !reflect.DeepEqual(pb["imports"], refs) {
		return nil
	}
	header, ok := strings.CutPrefix(str(db["document"]), "---\n")
	text, _, end := strings.Cut(header, "\n---\n")
	if !end {
		return nil
	}
	front := []byte(text)
	var got object
	if !ok || yaml.Unmarshal(front, &got) != nil {
		return nil
	}
	g := graphDeclaration(front, node, arc)
	if g == nil {
		return nil
	}
	nodes, edges := g.declarations(node)
	want := object{"package": pb["name"], "version": pb["version"], "authority": pb["packageAuthority"], "imports": imports, "beadTypes": nodes, "beadSchemas": edges}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(rel["metadata"], obj(edges[arc])["$metadata"]) {
		return nil
	}
	ns, es := g.schemas(node, str(pb["packageAuthority"]))
	for _, p := range []struct {
		body   object
		parent string
		schema object
	}{{lb, "Bead", ns}, {rb, "Relationship", es}} {
		base := object{"authority": pkg["authority"], "memberName": p.parent}
		if !hasOnly(p.body, "packageAuthority memberName definition refines supertypes bodySchema") ||
			!reflect.DeepEqual(p.body["definition"], def["id"]) || !reflect.DeepEqual(p.body["refines"], object{"kind": "type-ref", "id": base}) ||
			!reflect.DeepEqual(p.body["supertypes"], []any{base}) || !reflect.DeepEqual(p.body["bodySchema"], p.schema) {
			return nil
		}
	}
	return g
}
