package rc8read

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// Only the declared compact and record link properties imply managed
// ownership. Ordinary references and lookalikes in metadata do not.
func (g *graphRoles) targets(body object) ([]string, error) {
	var out []string
	add := func(raw any) bool {
		ref := obj(raw)
		id := str(ref["id"])
		if !hasOnly(ref, "id") || !writableID(id) {
			return false
		}
		out = append(out, id)
		return true
	}
	if v, ok := body[g.compact]; ok && !add(v) {
		return nil, invalidState
	}
	if v, ok := body[g.many]; ok {
		links, array := v.([]any)
		if !array {
			return nil, invalidState
		}
		for _, item := range links {
			link := obj(item)
			if !hasOnly(link, "target") || !add(link["target"]) {
				return nil, invalidState
			}
		}
	}
	return out, nil
}

func (g *graphRoles) writable(body object) bool {
	for key := range body {
		switch key {
		case g.text, g.reference, g.compact, g.many:
		default:
			return false
		}
	}
	// A skipped conflict still needs a well-formed reference. Check
	// target existence only for assignments in the final graph.
	if raw, ok := body[g.reference]; ok {
		ref := obj(raw)
		if !hasOnly(ref, "id rev") || !writableID(str(ref["id"])) {
			return false
		}
		if pin, present := ref["rev"]; present && str(pin) == "" {
			return false
		}
	}
	_, text := body[g.text].(string)
	return text
}

type graphSnapshot struct {
	roles    *graphRoles
	incoming map[string][]any
}

// All readable graph owners in this dedicated anonymous installation share
// one visibility scope. Construct the inverse from the final heads once.
func (t leafType) snapshot(c bdpbead.Cut, changes []bdpbead.Entry) (*graphSnapshot, error) {
	g := t.graph
	if g == nil {
		return nil, nil
	}
	heads := maps.Clone(c.Heads)
	if heads == nil {
		heads = map[string]bdpbead.Entry{}
	}
	for _, e := range changes {
		if unpack(e.State)["retired"] == true {
			delete(heads, e.ID)
		} else {
			heads[e.ID] = e
		}
	}
	nodes := map[string]object{}
	for id, e := range heads {
		if strings.HasPrefix(id, "sys/") {
			continue
		}
		r := unpack(e.State)
		body := obj(r["body"])
		if r["authority"] != t.authority || r["type"] != t.name || rowID(r) != id || body[g.readonly] != "seed-"+id {
			return nil, invalidState
		}
		nodes[id] = body
	}
	snap := &graphSnapshot{roles: g, incoming: map[string][]any{}}
	for _, id := range slices.Sorted(maps.Keys(nodes)) {
		targets, err := g.targets(nodes[id])
		if err != nil {
			return nil, err
		}
		slices.Sort(targets)
		for _, target := range slices.Compact(targets) {
			if target == id {
				return nil, invalidState
			}
			if nodes[target] == nil {
				return nil, refusal{409, "referential-integrity", ""}
			}
			snap.incoming[target] = append(snap.incoming[target], object{"id": id})
		}
	}
	for _, e := range changes {
		ref, has := nodes[e.ID][g.reference]
		if !has {
			continue
		}
		old := obj(unpack(c.Heads[e.ID].State)["body"])
		if prev, present := old[g.reference]; present && reflect.DeepEqual(prev, ref) {
			continue
		}
		v := obj(ref)
		target := str(v["id"])
		if !hasOnly(v, "id rev") || !writableID(target) {
			return nil, invalidState
		}
		pin, pinned := v["rev"]
		if !pinned {
			if nodes[target] == nil {
				return nil, invalidState
			}
			continue
		}
		if str(pin) == "" || !t.hasLivePin(c, target, str(pin)) {
			return nil, invalidState
		}
	}
	return snap, nil
}

func (t leafType) hasLivePin(c bdpbead.Cut, id, rev string) bool {
	for _, e := range c.History {
		if e.ID == id && e.Rev == rev {
			r := unpack(e.State)
			return r["retired"] != true && r["authority"] == t.authority && r["type"] == t.name
		}
	}
	return false
}

func (s *graphSnapshot) image(r object) object {
	if s == nil || r == nil || r["retired"] == true || strings.HasPrefix(rowID(r), "sys/") {
		return r
	}
	out := maps.Clone(r)
	body := maps.Clone(obj(r["body"]))
	values := s.incoming[rowID(r)]
	if values == nil {
		values = []any{}
	}
	body[s.roles.inverse] = values
	out["body"] = body
	return out
}

// Freeze the computed image in the event, never in the resource revision.
// The last row in a restore may change the inverse of the first.
func (b *batch) graphImages() (*graphSnapshot, error) {
	s, err := b.binding.snapshot(b.cut, b.changes)
	if err != nil {
		b.changes = nil
		return nil, err
	}
	for i, e := range b.changes {
		ev := unpack(e.Event)
		switch ev["kind"] {
		case "created":
			ev["representation"] = s.image(unpack(e.State))
		case "updated":
			obj(ev["content"])["representation"] = s.image(unpack(e.State))
		default:
			continue
		}
		b.changes[i].Event = encode(ev)
	}
	return s, nil
}

// Only direct writable record properties are patchable in this profile.
// Validate each assignment before changing the private copy. A later remove
// must not conceal a supplied computed endpoint inside a whole array.
func (g *graphRoles) patch(old object, edit object) (object, error) {
	body := maps.Clone(old)
	ops, ok := edit["operations"].([]any)
	if !ok || body == nil || !hasOnly(edit, "kind operations") {
		return nil, invalidState
	}
	for _, raw := range ops {
		step := obj(raw)
		key, ok := strings.CutPrefix(str(step["path"]), "/")
		if !ok {
			return nil, unsupported
		}
		if strings.HasPrefix(key, g.many+"/") && strings.HasSuffix(key, "/source") {
			return nil, invalidState
		}
		switch key {
		case g.readonly, g.inverse:
			return nil, invalidState
		case g.text, g.reference, g.compact, g.many:
		default:
			return nil, unsupported
		}
		_, exists := body[key]
		switch step["op"] {
		case "remove":
			if !exists {
				return nil, invalidState
			}
			delete(body, key)
		case "add", "replace":
			value, present := step["value"]
			if !present || step["op"] == "replace" && !exists {
				return nil, invalidState
			}
			if key == g.many {
				if _, e := g.targets(object{key: value}); e != nil {
					return nil, e
				}
			}
			body[key] = value
		default:
			return nil, unsupported
		}
	}
	return body, nil
}
