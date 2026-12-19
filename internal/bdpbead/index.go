package bdpbead

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
)

type inventory struct {
	ids   map[string]string
	edges []occurrence
}
type occurrence struct{ owner, path, scope, target, rev string }

func (r *Registry) inventory(ctx context.Context, tx Tx) (inventory, error) {
	rows, err := identityRows(ctx, tx)
	if err != nil {
		return inventory{}, err
	}
	v := inventory{ids: make(map[string]string, len(rows))}
	for _, row := range rows {
		if row != nil && row.IssueType != Marker && r.issueBase.Authority != "" {
			if _, err := r.nativeType(row); err != nil {
				return inventory{}, err
			}
			if _, dup := v.ids[row.ID]; dup {
				return inventory{}, errors.New("ambiguous public ID")
			}
			v.ids[row.ID] = row.ID
			continue
		}
		if row == nil || row.IssueType != Marker {
			return inventory{}, errors.New("invalid reserved inventory")
		}
		_, e, err := privateData(row.Metadata)
		if err != nil {
			return inventory{}, err
		}
		if _, dup := v.ids[e.ID]; dup {
			return inventory{}, errors.New("ambiguous public ID")
		}
		v.ids[e.ID] = row.ID
		c, ok := r.types[e.TypeRef]
		if !ok {
			return inventory{}, errors.New("unknown inventory type")
		}
		for name, f := range c.fields {
			if !f.Stored {
				continue
			}
			raw := e.Properties[name]
			if len(raw) == 0 || string(raw) == "null" {
				continue
			}
			d := f.Declaration
			set := strings.HasPrefix(d, "set<") && strings.HasSuffix(d, ">")
			if set {
				d = d[4 : len(d)-1]
			}
			if d != "ResourceRef" && d != "model.ResourceRef" && !strings.HasPrefix(d, "ref<") {
				continue
			}
			values := []json.RawMessage{raw}
			if set {
				if err := json.Unmarshal(raw, &values); err != nil {
					return inventory{}, err
				}
			}
			for j, x := range values {
				var a struct{ Scope, ID, Rev string }
				if json.Unmarshal(x, &a) != nil || a.ID == "" {
					return inventory{}, errors.New("invalid declared reference")
				}
				path := "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(name)
				if set {
					path += fmt.Sprintf("/%d", j)
				}
				v.edges = append(v.edges, occurrence{row.ID, path, a.Scope, a.ID, a.Rev})
			}
		}
	}
	return v, nil
}

type readView struct {
	ctx      context.Context
	registry *Registry
	tx       storage.Transaction

	scan *inventory
}

func (v *readView) read(id string) (Bead, error) {
	if !publicPath(id) {
		return Bead{}, ErrInvalidValue
	}
	key := v.scan.ids[id]
	if key == "" {
		return Bead{}, ErrMissing
	}
	row, err := v.tx.GetIssue(v.ctx, key)
	if err != nil {
		return Bead{}, err
	}
	if row != nil && row.ID == key && row.IssueType != Marker && id == key {
		return v.registry.projectIssue(v.ctx, v.tx, row)
	}
	if row == nil || row.ID != key || row.IssueType != Marker {
		return Bead{}, errors.New("invalid indexed row")
	}
	b, err := v.registry.Decode(row)
	if err != nil {
		return Bead{}, err
	}
	if b.ID != id {
		return Bead{}, errors.New("mismatched indexed identity")
	}
	return b, nil
}

func (w *Workspace) withView(ctx context.Context, fn func(*readView) error) error {

	return w.run(ctx, "read generic graph", func(tx storage.Transaction) error {
		inv, err := w.registry.inventory(ctx, tx)
		if err != nil {
			return err
		}
		return fn(&readView{ctx: ctx, tx: tx, registry: w.registry, scan: &inv})
	})
}

// Normalize only declared reference sets. ResourceRef may carry a foreign
// scope or a pin. Managed constraint links require a live local target.
func (r *Registry) prepareReferences(ctx context.Context, tx Tx, b Bead) error {
	if r.issueBase.Authority == "" || !r.Is(b.TypeRef, TypeRef{Authority: r.prefixes["memory"], Type: "Memory"}) {
		return nil
	}
	type ref struct{ Scope, ID, Rev string }
	var targets map[string]TypeRef
	parents := map[string]string{}
	for name, raw := range b.Body {
		field := r.types[b.TypeRef].fields[name]
		if !field.Stored {
			continue
		}
		decl := field.Declaration
		set := strings.HasPrefix(decl, "set<")
		if set {
			decl = strings.TrimSuffix(strings.TrimPrefix(decl, "set<"), ">")
		}
		if decl != "model.ResourceRef" && decl != "ref<Constraint>" {
			continue
		}
		values := []json.RawMessage{raw}
		if set && (string(raw) == "null" || json.Unmarshal(raw, &values) != nil) {
			return ErrInvalidValue
		}
		seen := map[ref]bool{}
		for i, data := range values {
			var key ref
			if json.Unmarshal(data, &key) != nil || key.ID == "" || seen[key] {
				return ErrInvalidValue
			}
			seen[key] = true
			if decl == "ref<Constraint>" {
				if key.Scope != "" || key.Rev != "" || key.ID == b.ID {
					return ErrInvalidValue
				}
				if targets == nil {
					rows, err := identityRows(ctx, tx)
					if err != nil {
						return err
					}
					targets = map[string]TypeRef{}
					for _, row := range rows {
						if row.IssueType != Marker {
							continue
						}
						_, e, err := privateData(row.Metadata)
						if err != nil {
							return err
						}
						if _, dup := targets[e.ID]; dup {
							return ErrInvalidValue
						}
						targets[e.ID] = e.TypeRef
						if raw := e.Properties["subrequirementOf"]; raw != nil {
							var parent IssueRef
							if json.Unmarshal(raw, &parent) != nil || parent.ID == "" {
								return ErrInvalidValue
							}
							parents[e.ID] = parent.ID
						}
					}
				}
				if name == "subrequirementOf" {
					visited := map[string]bool{b.ID: true}
					for id := key.ID; id != ""; id = parents[id] {
						if visited[id] {
							return ErrCycle
						}
						visited[id] = true
					}
				}
				if !r.Is(targets[key.ID], TypeRef{Authority: r.prefixes["memory"], Type: "Constraint"}) {
					return ErrInvalidValue
				}
			}
			var obj Object
			if json.Unmarshal(data, &obj) != nil {
				return ErrInvalidValue
			}
			for _, k := range []string{"scope", "rev"} {
				if string(obj[k]) == "null" {
					delete(obj, k)
				}
			}
			values[i], _ = json.Marshal(obj)
		}
		if set {
			sort.Slice(values, func(i, j int) bool { return string(values[i]) < string(values[j]) })
			b.Body[name], _ = json.Marshal(values)
		} else {
			b.Body[name] = values[0]
		}
	}
	return nil
}
