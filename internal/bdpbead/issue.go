package bdpbead

import (
	"context"
	"encoding/json"
	"maps"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// Only the pinned combined profile can opt into native Issue storage.
func (r *Registry) WithNativeIssues() *Registry {
	next := *r
	next.issueBase = TypeRef{Authority: r.prefixes["issue"], Type: "Issue"}
	return &next
}
func (r *Registry) native(t TypeRef) bool {
	return r.issueBase.Authority != "" && r.Is(t, r.issueBase)
}
func (r *Registry) nativeType(row *types.Issue) (TypeRef, error) {
	for _, name := range []string{"Task", "Bug", "Feature", "Chore", "Epic", "Decision", "Spike", "Story", "Issue"} {
		t := TypeRef{Authority: r.issueBase.Authority, Type: name}
		if string(row.IssueType) == strings.ToLower(name) && r.native(t) {
			return t, nil
		}
	}
	return TypeRef{}, ErrInvalidValue
}

type IssueRef struct {
	ID string `json:"id"`
}
type Link struct {
	Class     dependencyClass `json:"kind"`
	Target    IssueRef        `json:"target"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	ThreadID  string          `json:"threadId,omitempty"`
	CreatedBy string          `json:"createdBy,omitempty"`
	CreatedAt string          `json:"createdAt,omitempty"`
}
type Edge struct {
	Source     IssueRef `json:"source"`
	Dependency Link     `json:"dependency"`
}

func outgoing(ctx context.Context, tx storage.Transaction, id string) ([]Link, error) {
	ds, err := tx.GetDependencyRecords(ctx, id)
	if err != nil {
		return nil, err
	}
	return nativeLinks(ds)
}

func nativeLinks(ds []*types.Dependency) ([]Link, error) {
	seen := make(map[string]bool, len(ds))
	links := make([]Link, 0, len(ds))
	for _, d := range ds {
		if d == nil || d.DependsOnID == "" || seen[d.DependsOnID] {
			return nil, ErrInvalidValue
		}
		seen[d.DependsOnID] = true
		class := dependency(string(d.Type))
		if class.name == "" {
			return nil, ErrInvalidValue
		}
		l := Link{Class: class, Target: IssueRef{d.DependsOnID}, ThreadID: d.ThreadID, CreatedBy: d.CreatedBy}
		if d.Metadata != "" && d.Metadata != "null" && d.Metadata != "{}" {
			l.Metadata = json.RawMessage(d.Metadata)
		}
		if !d.CreatedAt.IsZero() {
			l.CreatedAt = d.CreatedAt.UTC().Format("2006-01-02T15:04:05.999999999Z")
		}
		links = append(links, l)
	}
	sort.Slice(links, func(i, j int) bool { return links[i].Target.ID < links[j].Target.ID })
	return links, nil
}

func (r *Registry) projectIssue(ctx context.Context, tx Tx, row *types.Issue) (Bead, error) {
	t, err := r.nativeType(row)
	if err != nil {
		return Bead{}, err
	}
	tr, ok := tx.(storage.Transaction)
	if !ok {
		return Bead{}, ErrInvalidValue
	}
	links, err := outgoing(ctx, tr, row.ID)
	if err != nil {
		return Bead{}, err
	}
	body := Object{}
	fields := map[string]any{"title": row.Title, "priority": row.Priority, "status": row.Status}
	if row.Description != "" {
		fields["description"] = row.Description
	}
	if row.Assignee != "" {
		fields["assignee"] = row.Assignee
	}
	deps := make([]Link, 0, len(links))
	for _, l := range links {
		if l.Class.name == "ParentChild" {
			if fields["parent"] != nil {
				return Bead{}, ErrInvalidValue
			}
			fields["parent"] = l.Target
		} else {
			deps = append(deps, l)
		}
	}
	fields["dependencies"] = deps
	for k, v := range fields {
		body[k], err = json.Marshal(v)
		if err != nil {
			return Bead{}, err
		}
	}
	if err = r.types[t].validate(body); err != nil {
		return Bead{}, err
	}
	return Bead{ID: row.ID, TypeRef: t, Body: body}, nil
}

func issueInput(b Bead) (*types.Issue, string, error) {
	row := &types.Issue{ID: b.ID, IssueType: types.IssueType(strings.ToLower(b.Type)), Status: types.StatusOpen, Priority: 2}
	var parent string
	if len(b.Metadata) > 0 || !publicPath(b.ID) || !row.IssueType.IsBuiltIn() {
		return nil, "", ErrInvalidValue
	}
	slots := map[string]any{"title": &row.Title, "status": &row.Status, "priority": &row.Priority, "description": &row.Description, "assignee": &row.Assignee}
	for k, data := range b.Body {
		if k == "parent" {
			var ref Object
			if json.Unmarshal(data, &ref) != nil || len(ref) != 1 || json.Unmarshal(ref["id"], &parent) != nil || !publicPath(parent) || parent == b.ID {
				return nil, "", ErrInvalidValue
			}
			continue
		}
		if slots[k] == nil || string(data) == "null" || json.Unmarshal(data, slots[k]) != nil {
			return nil, "", ErrInvalidValue
		}
	}
	if row.Validate() != nil {
		return nil, "", ErrInvalidValue
	}
	return row, parent, nil
}

func (r *Registry) insertIssue(ctx context.Context, tx storage.Transaction, actor string, b Bead) (Bead, error) {
	row, parent, err := issueInput(b)
	if err != nil {
		return Bead{}, err
	}
	prefix, err := tx.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return Bead{}, err
	}
	if prefix == "" || !strings.HasPrefix(b.ID, prefix+"-") || strings.Contains(b.ID, "/") {
		return Bead{}, ErrInvalidValue
	}
	prior, err := r.lookup(ctx, tx, b.ID)
	if err != nil {
		return Bead{}, err
	}
	if prior != nil {
		return Bead{}, ErrNameTaken
	}
	if err = tx.CreateIssue(storage.WithGenericWrite(ctx, b.ID), row, actor); err != nil {
		return Bead{}, err
	}
	if parent != "" {
		if err = r.changeLink(ctx, tx, actor, Change{Source: b.ID, Target: parent, Kind: "parent-child"}); err != nil {
			return Bead{}, err
		}
	}
	return r.Read(ctx, tx, b.ID)
}

type Change struct {
	Source, Target, Kind string
	Thread               *string
	Metadata             json.RawMessage
	Remove               bool
}
type DependencyFailure map[string]any

func (f DependencyFailure) Error() string { return "dependency conflict" }

// Reachability is checked inside the transaction, including ordinary parent
// edits. Only scheduling arcs participate, irrespective of display direction.
func reaches(ctx context.Context, tx storage.Transaction, from, to string, parents bool) (bool, error) {
	seen := map[string]bool{}
	q := []string{from}
	for len(q) > 0 {
		id := q[0]
		q = q[1:]
		if id == to {
			return true, nil
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		links, err := outgoing(ctx, tx, id)
		if err != nil {
			return false, err
		}
		for _, l := range links {
			if l.Class.scheduling() && (!parents || l.Class.name == "ParentChild") {
				q = append(q, l.Target.ID)
			}
		}
	}
	return false, nil
}

func (r *Registry) changeLink(ctx context.Context, tx storage.Transaction, actor string, c Change) error {
	if c.Source == c.Target {
		return DependencyFailure{"kind": "self-link"}
	}
	if c.Remove && c.Kind != "" {
		return ErrInvalidValue
	}
	if !c.Remove && c.Kind == "" {
		c.Kind = "blocks"
	}
	class := dependency(c.Kind)
	if !c.Remove && class.name == "" {
		return ErrInvalidValue
	}
	for _, id := range []string{c.Source, c.Target} {
		row, err := r.lookup(ctx, tx, id)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrMissing
		}
		if _, err = r.nativeType(row); err != nil {
			return ErrInvalidValue
		}
	}
	links, err := outgoing(ctx, tx, c.Source)
	if err != nil {
		return err
	}
	var old Link
	parent := false
	for _, l := range links {
		if l.Target.ID == c.Target {
			old = l
		}
		if l.Class.name == "ParentChild" && l.Target.ID != c.Target {
			parent = true
		}
	}
	if c.Remove {
		if old.Class.tag == "" {
			return ErrMissing
		}
		class = old.Class
	} else {
		if old.Class.tag != "" && old.Class != class {
			return DependencyFailure{"kind": "already-exists", "existingType": old.Class.tag, "requestedType": c.Kind}
		}
		if class.name == "ParentChild" {
			if c.Thread != nil || c.Metadata != nil {
				return ErrInvalidValue
			}
			if parent {
				return DependencyFailure{"kind": "existing-parent"}
			}
		}
		if class.name == "WaitsFor" && c.Metadata != nil {
			var m map[string]any
			if json.Unmarshal(c.Metadata, &m) != nil {
				return ErrInvalidValue
			}
			if gate, ok := m["gate"]; ok && gate != "all-children" && gate != "any-children" {
				return ErrInvalidValue
			}
			if flag, ok := m["also_blocks"]; ok {
				if _, ok := flag.(bool); !ok {
					return ErrInvalidValue
				}
			}
		}
		if class.scheduling() {
			cycle, err := reaches(ctx, tx, c.Target, c.Source, false)
			if err != nil {
				return err
			}
			if cycle {
				ancestor, err := reaches(ctx, tx, c.Source, c.Target, true)
				if err != nil {
					return err
				}
				return DependencyFailure{"kind": "would-cycle", "source": IssueRef{c.Source}, "blocker": IssueRef{c.Target}, "blockerIsAncestor": ancestor}
			}
		}
	}
	if class.name == "RelatesTo" {
		back, err := outgoing(ctx, tx, c.Target)
		if err != nil {
			return err
		}
		var reverse Link
		for _, l := range back {
			if l.Target.ID == c.Source {
				reverse = l
			}
		}
		if reverse.Class.tag != "" && reverse.Class != class {
			return DependencyFailure{"kind": "already-exists", "existingType": reverse.Class.tag, "requestedType": c.Kind}
		}
		if err = putLink(ctx, tx, actor, c, c.Target, c.Source, reverse); err != nil {
			return err
		}
	}
	return putLink(ctx, tx, actor, c, c.Source, c.Target, old)
}

func putLink(ctx context.Context, tx storage.Transaction, actor string, c Change, from, to string, old Link) error {
	if c.Remove {
		return tx.RemoveDependency(ctx, from, to, actor)
	}
	d := types.Dependency{IssueID: from, DependsOnID: to, Type: types.DependencyType(c.Kind), ThreadID: old.ThreadID, Metadata: string(old.Metadata)}
	if c.Thread != nil {
		d.ThreadID = *c.Thread
	}
	if c.Metadata != nil {
		d.Metadata = string(c.Metadata)
	}
	if old.Class.tag != "" && d.ThreadID == old.ThreadID && d.Metadata == string(old.Metadata) {
		return nil
	}
	return tx.AddDependency(ctx, &d, actor)
}

// Validate the projected response before commit. A malformed owner must not
// turn a failed Call into a successful mutation.
func (w *Workspace) ChangeDependency(ctx context.Context, actor string, c Change, check func(Bead) error) error {
	owner := graphOwner{public: c.Source, key: c.Source}
	// A removal discovers the actual kind inside the transaction. A
	// relates-to mutation can affect both owners.
	if c.Remove || dependency(c.Kind).name == "RelatesTo" {
		owner.other = c.Target
	}
	return w.runOwned(ctx, "change Issue dependency", &owner, func(tx storage.Transaction) error {
		if err := w.registry.changeLink(ctx, tx, actor, c); err != nil {
			return err
		}
		owner, err := w.registry.Read(ctx, tx, c.Source)
		if err != nil {
			return err
		}
		return check(owner)
	})
}

// DependencyView uses a single read transaction for the graph and its
// projected owners. The traversal order is stable across store row orders.
type DependencyView struct {
	Edges  []Edge
	Issues map[string]Bead
	order  []string
	links  map[string][]Link
}

func (w *Workspace) Dependencies(ctx context.Context, source, kind string) (DependencyView, error) {
	filter := dependency(kind)
	if kind != "" && filter.name == "" {
		return DependencyView{}, ErrInvalidValue
	}
	g := DependencyView{Edges: []Edge{}, Issues: map[string]Bead{}, links: map[string][]Link{}}
	var err error
	if w.index != nil {
		err = w.withView(ctx, func(v *readView) error { return v.issueGraph(&g) })
	} else {
		err = w.run(ctx, "read Issue dependencies", func(tx storage.Transaction) error {
			rows, err := identityRows(ctx, tx)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.IssueType == Marker {
					continue
				}
				if _, err = w.registry.nativeType(row); err != nil {
					return err
				}
				g.order = append(g.order, row.ID)
			}
			sort.Strings(g.order)
			for _, id := range g.order {
				row, err := tx.GetIssue(ctx, id)
				if err != nil {
					return err
				}
				if row == nil || row.ID != id {
					return ErrMissing
				}
				b, err := w.registry.projectIssue(ctx, tx, row)
				if err != nil {
					return err
				}
				g.Issues[id] = b
				links, err := outgoing(ctx, tx, id)
				if err != nil {
					return err
				}
				g.links[id] = links
			}
			return nil
		})
	}
	if err != nil {
		return DependencyView{}, err
	}
	if source != "" && g.Issues[source].ID == "" {
		return DependencyView{}, ErrMissing
	}
	for _, id := range g.order {
		if source != "" && source != id {
			continue
		}
		for _, l := range g.links[id] {
			if g.Issues[l.Target.ID].ID == "" {
				return DependencyView{}, ErrMissing
			}
			if kind == "" || l.Class == filter {
				g.Edges = append(g.Edges, Edge{IssueRef{id}, l})
			}
		}
	}

	return g, nil
}

func (g DependencyView) Tree(root string, depth int) ([]Bead, error) {
	seen := map[string]bool{root: true}
	var result []Bead
	q := []string{root}
	for len(q) > 0 && depth >= 0 {
		level := q
		q = nil
		for _, id := range level {
			if g.Issues[id].ID == "" {
				return nil, ErrMissing
			}
			result = append(result, g.Issues[id])
			for _, l := range g.links[id] {
				if !seen[l.Target.ID] {
					q = append(q, l.Target.ID)
					seen[l.Target.ID] = true
				}
			}
		}
		depth--
	}
	return result, nil
}

// Return the scheduling cycles witnessed by back edges, ignoring soft links.
func (g DependencyView) Cycles() [][]Bead {
	var cycles [][]Bead
	seen := map[string]bool{}
	active := map[string]int{}
	var stack []Bead
	var walk func(string)
	walk = func(id string) {
		if i, ok := active[id]; ok {
			cycles = append(cycles, append([]Bead{}, stack[i:]...))
			return
		}
		if seen[id] {
			return
		}
		seen[id] = true
		active[id] = len(stack)
		stack = append(stack, g.Issues[id])
		for _, l := range g.links[id] {
			if l.Class.scheduling() {
				walk(l.Target.ID)
			}
		}
		stack = stack[:len(stack)-1]
		delete(active, id)
	}
	for _, id := range g.order {
		walk(id)
	}
	return cycles
}

func (w *Workspace) NativeIssue(t TypeRef) bool { return w.registry.native(t) }

func (r *Registry) editIssue(ctx context.Context, tx storage.Transaction, actor string, before, after Bead) error {
	if before.TypeRef != after.TypeRef || !equal(Bead{Body: Object{"dependencies": before.Body["dependencies"]}}, Bead{Body: Object{"dependencies": after.Body["dependencies"]}}) {
		return ErrInvalidValue
	}
	parse := func(b Bead) (*types.Issue, string, error) {
		b.Body = maps.Clone(b.Body)
		delete(b.Body, "dependencies")
		return issueInput(b)
	}
	old, prior, err := parse(before)
	if err != nil {
		return err
	}
	row, parent, err := parse(after)
	if err != nil {
		return err
	}
	if prior != parent {
		if prior != "" {
			if err = tx.RemoveDependency(ctx, before.ID, prior, actor); err != nil {
				return err
			}
		}
		if parent != "" {
			if err = r.changeLink(ctx, tx, actor, Change{Source: before.ID, Target: parent, Kind: "parent-child"}); err != nil {
				return err
			}
		}
	}
	updates := map[string]any{}
	if row.Title != old.Title {
		updates["title"] = row.Title
	}
	if row.Description != old.Description {
		updates["description"] = row.Description
	}
	if row.Assignee != old.Assignee {
		updates["assignee"] = row.Assignee
	}
	if row.Priority != old.Priority {
		updates["priority"] = row.Priority
	}
	if row.Status != old.Status {
		return ErrInvalidValue
	}
	if len(updates) > 0 {
		if err = tx.UpdateIssue(storage.WithGenericWrite(ctx, row.ID), row.ID, updates, actor); err != nil {
			return err
		}
	}
	got, err := r.Read(ctx, tx, before.ID)
	if err != nil {
		return err
	}
	if !equal(got, after) {
		return ErrInvalidValue
	}
	return nil
}
