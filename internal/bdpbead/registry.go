// Package bdpbead adapts validated generic bead bodies to durable native Issue
// rows. It is opt-in and must only be used with an adapter-owned bdp marker.
package bdpbead

import (
	"fmt"
	"iter"
	"maps"
	"net/url"
	"strings"
)

// TypeRef is the persisted identity. A mount and descriptor ID are lookup keys only.
type TypeRef struct {
	Authority string `json:"authority,omitempty"`
	Type      string `json:"type"`
}

type Field struct {
	Relationship                     TypeRef
	Declaration                      string
	Name                             string
	Stored, Text, Nullable, Required bool
	Title, Body                      bool
}

// Definition is trusted compiler output. Closure identifies the verified immutable
// package including imports. Validate checks the full effective body schema.
type Definition struct {
	TypeRef
	Closure                     string
	Parent                      TypeRef
	Fields                      []Field
	TitleProperty, BodyProperty string
	Abstract                    bool
	Validate                    func(Object) error
}

type compiled struct {
	fields    map[string]Field
	ancestors map[TypeRef]bool
	slots     [2]Field
	abstract  bool
	validate  func(Object) error
}

// Registry is an immutable snapshot. Keep prior snapshots for historical reads.
type Registry struct {
	issueBase TypeRef
	types     map[TypeRef]compiled
	installed map[string]TypeRef
	prefixes  map[string]string
	closures  map[string]string
}

func validPath(s string) bool {
	for part := range strings.SplitSeq(s, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func Compile(defs []Definition) (*Registry, error) {
	return (&Registry{}).Next(defs)
}

// Next validates a complete replacement before it becomes visible. Remember
// closure identities across unmounts, without mutating the previous registry.
func (prev *Registry) Next(defs []Definition) (*Registry, error) {
	r := &Registry{types: make(map[TypeRef]compiled), closures: map[string]string{}}
	maps.Copy(r.closures, prev.closures)
	pending := make(map[TypeRef]Definition)
	for _, d := range defs {
		u, err := url.Parse(d.Authority)
		if err != nil || !u.IsAbs() || strings.ContainsAny(d.Authority, " \t\r\n") || !validPath(d.Type) || d.Closure == "" {
			return nil, fmt.Errorf("invalid type identity %v", d.TypeRef)
		}
		if prior := r.closures[d.Authority]; prior != "" && prior != d.Closure {
			return nil, fmt.Errorf("conflicting authority %s", d.Authority)
		}
		r.closures[d.Authority] = d.Closure
		if _, ok := pending[d.TypeRef]; ok {
			return nil, fmt.Errorf("duplicate type %v", d.TypeRef)
		}
		pending[d.TypeRef] = d
	}
	var visit func(TypeRef) error
	visit = func(id TypeRef) error {
		if _, ok := r.types[id]; ok {
			return nil
		}
		d, ok := pending[id]
		if !ok {
			return fmt.Errorf("missing or cyclic parent %v", id)
		}
		delete(pending, id)
		c := compiled{fields: map[string]Field{}, ancestors: map[TypeRef]bool{id: true}, abstract: d.Abstract, validate: d.Validate}
		if !d.Abstract && d.Validate == nil {
			return fmt.Errorf("missing body validator for %v", id)
		}
		if d.Parent != (TypeRef{}) {
			if err := visit(d.Parent); err != nil {
				return err
			}
			parent := r.types[d.Parent]
			c.slots = parent.slots
			maps.Copy(c.fields, parent.fields)
			for a := range parent.ancestors {
				c.ancestors[a] = true
			}
		}
		seen := map[string]bool{}
		names := [2]string{d.TitleProperty, d.BodyProperty}
		for _, f := range d.Fields {
			if f.Name == "" || seen[f.Name] {
				return fmt.Errorf("empty or duplicate field %q", f.Name)
			}
			seen[f.Name] = true
			c.fields[f.Name] = f
			for i, selected := range []bool{f.Title, f.Body} {
				if selected {
					if names[i] != "" && names[i] != f.Name {
						return fmt.Errorf("conflicting selectors on %v", id)
					}
					names[i] = f.Name
				}
			}
		}
		for i, name := range names {
			if name == "" {
				name = c.slots[i].Name
			}
			if name == "" {
				continue
			}
			f, exists := c.fields[name]
			if !exists || !f.Stored || !f.Text {
				return fmt.Errorf("invalid text selector %s", name)
			}
			c.slots[i] = f
		}
		if c.slots[0].Name != "" && c.slots[0].Name == c.slots[1].Name {
			return fmt.Errorf("title and body must differ")
		}
		r.types[id] = c
		return nil
	}
	for id := range pending {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *Registry) Is(actual, want TypeRef) bool { return r.types[actual].ancestors[want] }

// Bind returns a new immutable view. An installation ID is an opaque key,
// never a path from which the client may infer the owner or relative type.
func (r *Registry) Bind(installed map[string]TypeRef, prefixes map[string]string) (*Registry, error) {
	next := *r
	next.installed = maps.Clone(installed)
	next.prefixes = maps.Clone(prefixes)
	for addr, id := range next.installed {
		if addr == "" || !r.Is(id, id) {
			return nil, fmt.Errorf("invalid installed type %q", addr)
		}
	}
	for prefix, uri := range next.prefixes {
		if !validPath(prefix) || strings.Contains(prefix, "/") || uri == "" {
			return nil, fmt.Errorf("invalid type prefix %q", prefix)
		}
	}
	return &next, nil
}

// ResolveType uses only the adapter's private snapshot. Unbound registries
// are used by storage tests in which every definition is visible.
func (r *Registry) ResolveType(arg TypeRef) (TypeRef, error) {
	if r.installed == nil {
		return r.resolveName(arg, maps.Keys(r.types))
	}
	if arg.Authority == "" {
		if id, ok := r.installed[arg.Type]; ok {
			return id, nil
		}
		if prefix, relative, ok := strings.Cut(arg.Type, "/"); ok {
			if uri, bound := r.prefixes[prefix]; bound {
				if relative == "" {
					return TypeRef{}, fmt.Errorf("missing package member")
				}
				arg = TypeRef{Authority: uri, Type: relative}
			}
		}
	}
	return r.Resolve(arg, r.installed)
}

// Resolve takes only caller-visible installed type IDs from this snapshot.
// A supplied authority requires an exact member. An installed ID wins over shorthand.
func (r *Registry) Resolve(arg TypeRef, visible map[string]TypeRef) (TypeRef, error) {
	if arg.Authority == "" {
		if id, ok := visible[arg.Type]; ok {
			if !r.Is(id, id) {
				return TypeRef{}, fmt.Errorf("unresolved installed type %q", arg.Type)
			}
			return id, nil
		}
	}
	return r.resolveName(arg, maps.Values(visible))
}

func (r *Registry) resolveName(arg TypeRef, visible iter.Seq[TypeRef]) (TypeRef, error) {
	var found TypeRef
	for id := range visible {
		if arg == id || (arg.Authority == "" && validPath(arg.Type) && (id.Type == arg.Type || strings.HasSuffix(id.Type, "/"+arg.Type))) {
			if !r.Is(id, id) || (found != (TypeRef{}) && found != id) {
				return TypeRef{}, fmt.Errorf("unresolved or ambiguous type %q", arg.Type)
			}
			found = id
		}
	}
	if found == (TypeRef{}) {
		return TypeRef{}, fmt.Errorf("unknown type %q", arg.Type)
	}
	return found, nil
}
