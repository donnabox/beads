package bdpbead

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/storage"
)

var (
	ErrExistingSuccessor = errors.New("existing-successor")
	ErrCycle             = errors.New("would-cycle")
	ErrEndpoint          = errors.New("ineligible-endpoint")
	ErrBudget            = errors.New("succession budget exhausted")
)

// The caller supplies the installed Memory TypeRef, never a type guessed
// from a display name. Only the exclusive local workspace has this view.
func (v *readView) memory(id string, base TypeRef) (Bead, string, error) {
	b, err := v.read(id)
	if errors.Is(err, ErrMissing) {
		return Bead{}, "", ErrEndpoint
	}
	if err != nil {
		return Bead{}, "", err
	}
	next, err := v.successor(b, base)
	return b, next, err
}
func (v *readView) successor(b Bead, base TypeRef) (string, error) {
	field := v.registry.types[b.TypeRef].fields["supersededBy"]
	if !v.registry.Is(b.TypeRef, base) || !field.Stored || field.Declaration != "ref<Memory>" {
		return "", ErrEndpoint
	}
	raw, ok := b.Body["supersededBy"]
	if !ok {
		return "", nil
	}
	var ref struct {
		Scope, Rev *string
		ID         string
	}
	if json.Unmarshal(raw, &ref) != nil || ref.Scope != nil || ref.Rev != nil || !publicPath(ref.ID) {
		return "", ErrEndpoint
	}
	return ref.ID, nil
}

// Walk checks every hop before exposing a terminal result. No prefix of a
// failed walk can be returned as current.
func (v *readView) walk(base TypeRef, id, forbid string, budget int) ([]Bead, error) {
	var path []Bead
	seen := map[string]bool{}
	for {
		if seen[id] || id == forbid {
			return nil, ErrCycle
		}
		if len(path) > budget {
			return nil, ErrBudget
		}
		seen[id] = true
		b, next, err := v.memory(id, base)
		if err != nil {
			return nil, err
		}
		path = append(path, b)
		if next == "" {
			return path, nil
		}
		id = next
	}
}

// Current resolves a page in input order using one snapshot.
func (w *Workspace) Current(ctx context.Context, base TypeRef, ids []string, budget int) ([]string, error) {
	out := make([]string, len(ids))
	err := w.withView(ctx, func(v *readView) error {
		for n, id := range ids {
			terminal, err := v.currentID(base, id, budget)
			if err != nil {
				return err
			}
			out[n] = terminal
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (w *Workspace) SuccessorChain(ctx context.Context, base TypeRef, id string, budget int) ([]Bead, error) {
	var out []Bead
	err := w.withView(ctx, func(v *readView) error {
		path, err := v.walk(base, id, "", budget)
		if err != nil {
			return err
		}
		out = path[1:]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (v *readView) predecessors(id string) ([]string, error) {
	var keys []string
	if v.sql != nil {
		rows, err := v.sql.QueryContext(v.ctx, `SELECT source_id FROM bead_refs WHERE target_id=? AND target_scope IS NULL AND target_rev IS NULL AND occurrence_path='/supersededBy'`, id)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return nil, err
			}
			keys = append(keys, key)
		}
		return keys, rows.Err()
	}

	for _, e := range v.scan.edges {
		if e.path == "/supersededBy" && e.target == id && e.scope == "" && e.rev == "" {
			keys = append(keys, e.owner)
		}
	}
	return keys, nil
}
func (w *Workspace) Supersedes(ctx context.Context, base TypeRef, id string) ([]Bead, error) {
	out := []Bead{}
	err := w.withView(ctx, func(v *readView) error {
		if _, _, err := v.memory(id, base); err != nil {
			return err
		}
		var err error
		out, err = v.inverseMemory(base, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (v *readView) inverseMemory(base TypeRef, id string) ([]Bead, error) {
	out := []Bead{}
	keys, err := v.predecessors(id)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		row, err := v.tx.GetIssue(v.ctx, key)
		if err != nil {
			return nil, err
		}
		if row == nil || row.ID != key {
			return nil, ErrMissing
		}
		b, err := v.registry.Decode(row)
		if err != nil {
			return nil, err
		}
		if !v.registry.Is(b.TypeRef, base) {
			continue
		}
		next, err := v.successor(b, base)
		if err != nil || next != id {
			return nil, ErrEndpoint
		}
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b Bead) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// SupersedeMemory checks eligibility and edits within the writer transaction.
// Always validate against the current writer snapshot.
func (w *Workspace) SupersedeMemory(ctx context.Context, base TypeRef, actor, oldID, newID string, budget int) (Bead, error) {
	var out Bead
	err := w.runOwned(ctx, "supersede memory", &graphOwner{public: oldID}, func(tx storage.Transaction) error {
		inv, err := w.registry.inventory(ctx, tx)
		if err != nil {
			return err
		}
		v := readView{ctx: ctx, registry: w.registry, tx: tx, scan: &inv}
		b, next, err := v.memory(oldID, base)
		if err != nil {
			return err
		}
		if next != "" {
			return ErrExistingSuccessor
		}
		if _, err = v.walk(base, newID, oldID, budget); err != nil {
			return err
		}
		body := maps.Clone(b.Body)
		ref, err := json.Marshal(map[string]string{"id": newID})
		if err != nil {
			return err
		}
		body["supersededBy"] = ref
		if err = w.registry.updateResolved(ctx, tx, inv.ids[oldID], b, actor, base, b.TypeRef, body, nil); err != nil {
			return err
		}
		out, err = w.memoryReceipt(ctx, tx, b)
		return err
	})
	if err != nil {
		return Bead{}, err
	}
	return out, nil
}

// ReadCurrent projects a terminal reference from the same snapshot as the body.
func (w *Workspace) ReadCurrent(ctx context.Context, base TypeRef, id string, budget int) (Bead, error) {
	var b Bead
	err := w.withView(ctx, func(v *readView) error {
		var err error
		b, err = v.readCurrent(base, id, budget)
		return err
	})
	if err != nil {
		return Bead{}, err
	}
	return b, nil
}

func (v *readView) readCurrent(base TypeRef, id string, budget int) (Bead, error) {
	b, err := v.read(id)
	if err == nil && v.registry.native(b.TypeRef) {
		return v.readProjectedIssue(id)
	}
	if err != nil || !v.registry.Is(b.TypeRef, base) {
		return b, err
	}
	terminal, err := v.currentID(base, id, budget)
	if err != nil {
		return Bead{}, err
	}
	var sources []string
	if v.registry.computesInverse(b) {
		rows, err := v.inverseMemory(base, id)
		if err != nil {
			return Bead{}, err
		}
		for _, row := range rows {
			sources = append(sources, row.ID)
		}
	}
	raw, err := json.Marshal(map[string]string{"id": terminal})
	if err != nil {
		return Bead{}, err
	}
	if err := v.readConstraint(b); err != nil {
		return Bead{}, err
	}
	v.registry.projectSuccession(b, raw, sources)
	return b, nil
}

// Constraint inverses are direct incoming local edges only. Neither
// direction contains the other side's transitive closure.
type constraintInverse struct{ requires, children []string }

func (r *Registry) computedField(b Bead, name string) bool {
	f, ok := r.types[b.TypeRef].fields[name]
	return ok && !f.Stored
}

func (r *Registry) projectConstraint(b Bead, inv constraintInverse) {
	for name, ids := range map[string][]string{"requiredBy": inv.requires, "subrequirements": inv.children} {
		if !r.computedField(b, name) {
			continue
		}
		slices.Sort(ids)
		refs := make([]IssueRef, 0, len(ids))
		for _, id := range slices.Compact(ids) {
			refs = append(refs, IssueRef{ID: id})
		}
		b.Body[name], _ = json.Marshal(refs)
	}
}

func (v *readView) readConstraint(b Bead) error {
	if !v.registry.computedField(b, "requiredBy") && !v.registry.computedField(b, "subrequirements") {
		return nil
	}
	var ids map[string]string
	var edges []occurrence
	if v.sql != nil {
		var err error
		ids, edges, err = v.incident(b.ID)
		if err != nil {
			return err
		}
	} else {
		ids, edges = v.scan.ids, v.scan.edges
	}
	owners := make(map[string]string, len(ids))
	for id, key := range ids {
		owners[key] = id
	}
	var inv constraintInverse
	for _, e := range edges {
		if e.target != b.ID || e.scope != "" || e.rev != "" {
			continue
		}
		owner := owners[e.owner]
		if owner == "" {
			return ErrEndpoint
		}
		switch {
		case strings.HasPrefix(e.path, "/requirements/"):
			inv.requires = append(inv.requires, owner)
		case e.path == "/subrequirementOf":
			inv.children = append(inv.children, owner)
		}
	}
	v.registry.projectConstraint(b, inv)
	return nil
}

func (r *Registry) computesInverse(b Bead) bool {
	f, ok := r.types[b.TypeRef].fields["supersedes"]
	return ok && !f.Stored
}

// Only project declared computed fields. Older profiles expose current alone.
func (r *Registry) projectSuccession(b Bead, current json.RawMessage, sources []string) {
	b.Body["current"] = current
	if f, ok := r.types[b.TypeRef].fields["isSuperseded"]; ok && !f.Stored {
		_, present := b.Body["supersededBy"]
		if present {
			b.Body["isSuperseded"] = json.RawMessage("true")
		} else {
			b.Body["isSuperseded"] = json.RawMessage("false")
		}
	}
	if r.computesInverse(b) {
		slices.Sort(sources)
		refs := make([]struct {
			ID string `json:"id"`
		}, len(sources))
		for i, id := range sources {
			refs[i].ID = id
		}
		b.Body["supersedes"], _ = json.Marshal(refs)
	}
}

// ListCurrent returns the full scan unless a positive ID-ordered prefix
// suffices. The caller still merges system resources before the final limit.
func (w *Workspace) ListCurrent(ctx context.Context, base TypeRef, budget, limit int) ([]Bead, error) {
	if w.index == nil || limit <= 0 || limit > 1000 || base.Type == "" {
		rows, err := w.Snapshot(ctx)
		if err == nil && base.Type != "" {
			err = w.ProjectCurrent(rows, base, budget)
		}
		if err != nil {
			return nil, err
		}
		return rows, nil
	}
	var rows []Bead
	err := w.withView(ctx, func(v *readView) error {
		p := &w.index.prefix
		if p.base == base && p.budget == budget && p.limit >= limit {
			for _, id := range p.ids[:min(limit, len(p.ids))] {
				b, err := v.readCurrent(base, id, budget)
				if err != nil {
					return err
				}
				rows = append(rows, b)
			}
			return nil
		}
		all, err := w.snapshot(ctx, v.tx)
		if err != nil {
			return err
		}
		if err := w.ProjectCurrent(all, base, budget); err != nil {
			return err
		}
		slices.SortFunc(all, func(a, b Bead) int { return strings.Compare(a.ID, b.ID) })
		rows = slices.Clone(all[:min(limit, len(all))])
		ids := make([]string, len(rows))
		for i, b := range rows {
			ids[i] = b.ID
		}
		*p = validatedPrefix{base: base, budget: budget, limit: limit, ids: ids}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// ProjectCurrent computes current from a single full inventory before
// filtering or paging. Results are applied only after all paths resolve.
func (w *Workspace) ProjectCurrent(rows []Bead, base TypeRef, budget int) error {
	v := readView{registry: w.registry}
	next := make(map[string]string)
	inverse := make(map[string][]string)
	requiredBy, children := map[string][]string{}, map[string][]string{}
	constraint := TypeRef{Authority: base.Authority, Type: "Constraint"}
	g := DependencyView{Issues: map[string]Bead{}, links: map[string][]Link{}}
	for _, b := range rows {
		if w.registry.native(b.TypeRef) {
			if err := g.addProjected(b); err != nil {
				return err
			}
			continue
		}
		if !w.registry.Is(b.TypeRef, base) {
			continue
		}
		id, err := v.successor(b, base)
		if err != nil {
			return err
		}
		if w.registry.Is(b.TypeRef, constraint) {
			var refs []struct{ ID, Scope, Rev string }
			if raw := b.Body["requirements"]; raw != nil {
				if json.Unmarshal(raw, &refs) != nil {
					return ErrEndpoint
				}
				for _, ref := range refs {
					if ref.Scope != "" || ref.Rev != "" || ref.ID == "" {
						return ErrEndpoint
					}
					requiredBy[ref.ID] = append(requiredBy[ref.ID], b.ID)
				}
			}
			if raw := b.Body["subrequirementOf"]; raw != nil {
				var ref struct{ ID, Scope, Rev string }
				if json.Unmarshal(raw, &ref) != nil || ref.Scope != "" || ref.Rev != "" || ref.ID == "" {
					return ErrEndpoint
				}
				children[ref.ID] = append(children[ref.ID], b.ID)
			}
		}
		next[b.ID] = id
		if id != "" {
			inverse[id] = append(inverse[id], b.ID)
		}
	}
	terminal := make(map[string]json.RawMessage, len(next))
	for root := range next {
		seen := make(map[string]bool)
		for id := root; ; {
			if seen[id] {
				return ErrCycle
			}
			if len(seen) > budget {
				return ErrBudget
			}
			seen[id] = true
			to, ok := next[id]
			if !ok {
				return ErrEndpoint
			}
			if to == "" {
				data, err := json.Marshal(map[string]string{"id": id})
				if err != nil {
					return err
				}
				terminal[root] = data
				break
			}
			id = to
		}
	}
	if err := g.projectWork(time.Now()); err != nil {
		return err
	}
	for _, b := range rows {
		if raw, ok := terminal[b.ID]; ok {
			w.registry.projectSuccession(b, raw, inverse[b.ID])
			w.registry.projectConstraint(b, constraintInverse{requiredBy[b.ID], children[b.ID]})
		}
	}
	return nil
}

// Resolve both directions against the transaction containing the new row.
// Never consult the cached read index for an uncommitted successor.
func (w *Workspace) memoryReceipt(ctx context.Context, tx storage.Transaction, b Bead) (Bead, error) {
	base := TypeRef{Authority: w.registry.prefixes["memory"], Type: "Memory"}
	if base.Authority == "" || !w.registry.Is(b.TypeRef, base) {
		return b, nil
	}
	inv, err := w.registry.inventory(ctx, tx)
	if err != nil {
		return Bead{}, err
	}
	v := readView{ctx: ctx, registry: w.registry, tx: tx, scan: &inv}
	return v.readCurrent(base, b.ID, 256)
}
