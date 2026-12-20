package bdpbead

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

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
		keys, err := v.predecessors(id)
		if err != nil {
			return err
		}
		for _, key := range keys {
			row, err := v.tx.GetIssue(ctx, key)
			if err != nil {
				return err
			}
			if row == nil || row.ID != key {
				return ErrMissing
			}
			b, err := v.registry.Decode(row)
			if err != nil {
				return err
			}
			if !v.registry.Is(b.TypeRef, base) {
				continue
			}
			next, err := v.successor(b, base)
			if err != nil || next != id {
				return ErrEndpoint
			}
			out = append(out, b)
		}
		return nil
	})
	if err != nil {
		return nil, err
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
		b.Body = body
		out = b
		return nil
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
	if err != nil || !v.registry.Is(b.TypeRef, base) {
		return b, err
	}
	terminal, err := v.currentID(base, id, budget)
	if err != nil {
		return Bead{}, err
	}
	b.Body["current"], err = json.Marshal(map[string]string{"id": terminal})
	return b, err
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
	for _, b := range rows {
		if !w.registry.Is(b.TypeRef, base) {
			continue
		}
		id, err := v.successor(b, base)
		if err != nil {
			return err
		}
		next[b.ID] = id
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
	for _, b := range rows {
		if raw, ok := terminal[b.ID]; ok {
			b.Body["current"] = raw
		}
	}
	return nil
}
