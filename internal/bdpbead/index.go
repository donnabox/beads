package bdpbead

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

type inventory struct {
	ids   map[string]string
	types map[string]TypeRef
	edges []occurrence
}
type occurrence struct {
	owner, path, scope, target, rev string
	payload                         string
	relationship                    TypeRef
}

// These bindings belong to the RC7 profile. An ordinary ref, even to a
// Memory or Issue, has no relationship semantics of its own.
func (r *Registry) memoryRelationship(owner TypeRef, field string) TypeRef {
	if rel := r.types[owner].fields[field].Relationship; rel.Type != "" {
		return rel
	}
	// The original built-in preview predates the explicit annotations.
	authority := r.prefixes["memory"]
	if authority == "" || !r.Is(owner, TypeRef{authority, "Memory"}) {
		return TypeRef{}
	}
	var name string
	switch field {
	case "supersededBy":
		name = "Supersession"
	case "subjectTo":
		name = "Governance"
	case "requirements", "subrequirementOf":
		if !r.Is(owner, TypeRef{authority, "Constraint"}) {
			return TypeRef{}
		}
		name = "Requires"
		if field == "subrequirementOf" {
			name = "Containment"
		}
	default:
		return TypeRef{}
	}
	return TypeRef{authority, name}
}

// Decode the native row or JSON tag at the boundary. Only concrete Issue
// descendants are representable. Grouping types never occupy a graph edge.
type dependencyClass struct{ tag, name string }

var dependencyNames = map[string]string{
	"blocks":             "Blocks",
	"conditional-blocks": "ConditionalBlocks",
	"parent-child":       "ParentChild",
	"waits-for":          "WaitsFor",
	"related":            "Related",
	"discovered-from":    "DiscoveredFrom",
	"replies-to":         "RepliesTo",
	"relates-to":         "RelatesTo",
	"duplicates":         "Duplicates",
	"supersedes":         "Supersedes",
	"authored-by":        "AuthoredBy",
	"assigned-to":        "AssignedTo",
	"approved-by":        "ApprovedBy",
	"attests":            "Attests",
	"tracks":             "Tracks",
	"until":              "Until",
	"caused-by":          "CausedBy",
	"validates":          "Validates",
	"delegated-from":     "DelegatedFrom",
}

func dependency(tag string) dependencyClass {
	return dependencyClass{tag, dependencyNames[tag]}
}
func (d dependencyClass) MarshalText() ([]byte, error) {
	if d.name == "" || dependencyNames[d.tag] != d.name {
		return nil, ErrInvalidValue
	}
	return []byte(d.tag), nil
}
func (d *dependencyClass) UnmarshalText(text []byte) error {
	*d = dependency(string(text))
	if d.name == "" {
		return ErrInvalidValue
	}
	return nil
}
func (d dependencyClass) scheduling() bool {
	return d.name == "Blocks" || d.name == "ConditionalBlocks" || d.name == "ParentChild"
}

// ValidDependencyBinding checks a compiler-provided tag and its declared ancestry.
func ValidDependencyBinding(tag, name string, parent TypeRef, authority string) bool {
	d := dependency(tag)
	expected := "Dependency"
	if d.scheduling() {
		expected = "SchedulingDependency"
	}
	return authority != "" && d.name != "" && d.name == name && parent == (TypeRef{authority, expected})
}
func (r *Registry) issueRelationship(d dependencyClass) TypeRef {
	return TypeRef{r.issueBase.Authority, d.name}
}

func (r *Registry) inventory(ctx context.Context, tx Tx) (inventory, error) {
	rows, err := identityRows(ctx, tx)
	if err != nil {
		return inventory{}, err
	}
	return r.indexRows(rows)
}
func (r *Registry) indexRows(rows []*types.Issue) (inventory, error) {
	v := inventory{ids: make(map[string]string, len(rows)), types: make(map[string]TypeRef, len(rows))}
	for _, row := range rows {
		if row != nil && row.IssueType != Marker && r.issueBase.Authority != "" {
			typ, err := r.nativeType(row)
			if err != nil {
				return inventory{}, err
			}
			if _, dup := v.ids[row.ID]; dup {
				return inventory{}, errors.New("ambiguous public ID")
			}
			v.ids[row.ID] = row.ID
			v.types[row.ID] = typ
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
		v.types[row.ID] = e.TypeRef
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
				v.edges = append(v.edges, occurrence{relationship: r.memoryRelationship(e.TypeRef, name), owner: row.ID, path: path, scope: a.Scope, target: a.ID, rev: a.Rev})
			}
		}
	}
	return v, nil
}

type readView struct {
	projectedIssues map[string]Bead
	typeRefs        map[int64]TypeRef
	terminals       map[chainStart]terminal
	ctx             context.Context
	registry        *Registry
	tx              storage.Transaction

	sql  *sql.Tx
	scan *inventory
}

func (v *readView) read(id string) (Bead, error) {
	if !publicPath(id) {
		return Bead{}, ErrInvalidValue
	}
	var key string
	if v.sql != nil {
		err := v.sql.QueryRowContext(v.ctx, "SELECT issue_id FROM bead_identity WHERE bdp_id=?", []byte(id)).Scan(&key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Bead{}, err
		}
	} else {
		key = v.scan.ids[id]
	}
	if key == "" {
		return Bead{}, ErrMissing
	}
	row, err := v.tx.GetIssue(v.ctx, key)
	if err != nil {
		return Bead{}, err
	}
	if row != nil && row.ID == key && row.IssueType != Marker && id == key {
		return v.registry.visibleIssue(v.ctx, v.tx, row)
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
	if w.index != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case w.gate <- struct{}{}:
		}
		defer func() { <-w.gate }()
		return w.index.view(ctx, w, nil, fn)
	}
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
	var inv inventory
	var prior map[string]map[ref]bool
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
			citation := name == "references" || name == "externalSources"
			if (citation || decl == "ref<Constraint>") && inv.ids == nil {
				var err error
				inv, err = r.inventory(ctx, tx)
				if err != nil {
					return err
				}
				prior = map[string]map[ref]bool{"references": {}, "externalSources": {}}
				for _, e := range inv.edges {
					if e.path == "/subrequirementOf" && e.relationship.Type == "Containment" {
						parents[e.owner] = e.target
					}
					if e.owner == inv.ids[b.ID] {
						field, _, _ := strings.Cut(strings.TrimPrefix(e.path, "/"), "/")
						if set := prior[field]; set != nil {
							set[ref{e.scope, e.target, e.rev}] = true
						}
					}
				}
			}
			if citation && !prior[name][key] {
				// Previously validated citations may survive retirement. A
				// new local citation must resolve, and only its Memory source
				// may own it if both endpoints are Memories.
				if key.Scope == "" && key.Rev == "" {
					t, ok := inv.types[inv.ids[key.ID]]
					if !ok || b.ID == key.ID || (name == "externalSources" && r.Is(t, TypeRef{r.prefixes["memory"], "Memory"})) {
						return ErrInvalidValue
					}
				} else if r.types[b.TypeRef].fields["supersededBy"].Relationship.Type != "" {
					// The linked profile requires proof of endpoint visibility.
					return ErrHistoryUnavailable
				}
			}
			if decl == "ref<Constraint>" {
				if key.Scope != "" || key.Rev != "" || key.ID == b.ID {
					return ErrInvalidValue
				}
				if name == "subrequirementOf" {
					visited := map[string]bool{b.ID: true}
					for id := key.ID; id != ""; id = parents[inv.ids[id]] {
						if visited[id] {
							return ErrCycle
						}
						visited[id] = true
					}
				}
				if !r.Is(inv.types[inv.ids[key.ID]], TypeRef{Authority: r.prefixes["memory"], Type: "Constraint"}) {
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
