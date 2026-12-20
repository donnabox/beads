package bdpbead

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// Store is the existing Beads transaction boundary. It must be exclusively
// owned by this process. A separate server or an older client can bypass it.
type Store interface {
	RunInTransaction(context.Context, string, func(storage.Transaction) error) error
	GetCustomTypes(context.Context) ([]string, error)
}

// OwnerKey reserves an adapter workspace against native issue commands.
const OwnerKey = storage.GenericOwnerKey
const ownerVersion = "generic-v1"

var ErrPrecondition = errors.New("generic bead precondition failed")
var ErrNameTaken = errors.New("public ID already in use")
var ErrHistoryUnavailable = errors.New("generic history requires a complete metadata snapshot")

// Workspace serializes the scan, mutation, verification and commit as a
// unit. Share one handle across all callers of an exclusively owned store.
type Workspace struct {
	marker   string
	store    Store
	registry *Registry
	gate     chan struct{}
	index    *readIndex
}

// Open never infers ownership from an existing type named bdp. Provision
// only on a fresh workspace, then require both the reservation and the type.
func Open(ctx context.Context, store Store, r *Registry, provision bool) (*Workspace, error) {
	return openWorkspace(ctx, store, r, provision, ownerVersion)
}

// OpenPinned binds the workspace to one verified compiler manifest.
// Changing package definitions requires an explicit migration.
func OpenPinned(ctx context.Context, store Store, r *Registry, provision bool, digest string) (*Workspace, error) {
	if digest == "" {
		return nil, errors.New("missing package digest")
	}
	return openWorkspace(ctx, store, r, provision, ownerVersion+":"+digest)
}

func openWorkspace(ctx context.Context, store Store, r *Registry, provision bool, marker string) (*Workspace, error) {
	if store == nil || r == nil || len(r.types) == 0 {
		return nil, errors.New("missing store or registry")
	}
	effective, err := store.GetCustomTypes(ctx)
	if err != nil {
		return nil, err
	}
	if !provision && !slices.Contains(effective, string(Marker)) {
		return nil, errors.New("missing effective bdp type")
	}
	w := &Workspace{marker: marker, store: store, registry: r, gate: make(chan struct{}, 1)}
	err = store.RunInTransaction(ctx, "verify generic bead marker", func(tx storage.Transaction) error {
		if provision {
			prior, err := tx.GetConfig(ctx, OwnerKey)
			if err != nil {
				return err
			}
			if prior != "" {
				return errors.New("adapter marker already configured")
			}
			if err := RegisterFresh(ctx, tx, effective); err != nil {
				return err
			}
			if err := tx.SetConfig(ctx, OwnerKey, marker); err != nil {
				return err
			}
		}
		return w.verifyMarker(ctx, tx)
	})
	if err != nil {
		return nil, err
	}
	// Existing stores may have been opened by an older writer. Reject
	// damaged rows before the listener accepts any request. Snapshot errors
	// identify the physical row for the operator only.
	if !provision {
		if _, err := w.Snapshot(ctx); err != nil {
			return nil, fmt.Errorf("validate reserved workspace: %w", err)
		}
	}
	return w, nil
}

func (w *Workspace) verifyMarker(ctx context.Context, tx storage.Transaction) error {
	owner, err := tx.GetConfig(ctx, OwnerKey)
	if err != nil {
		return err
	}
	custom, err := tx.GetConfig(ctx, "types.custom")
	if err != nil {
		return err
	}
	var names []string
	if owner != w.marker || json.Unmarshal([]byte(custom), &names) != nil || !slices.Contains(names, string(Marker)) {
		return errors.New("unowned or disabled bdp marker")
	}
	return nil
}

func (w *Workspace) run(ctx context.Context, message string, fn func(storage.Transaction) error) error {
	return w.runOwned(ctx, message, nil, fn)
}

// One writer transaction changes one authoritative graph owner. The index is
// never consulted by the writer to decide whether a mutation is allowed.
func (w *Workspace) runOwned(ctx context.Context, message string, owner *graphOwner, fn func(storage.Transaction) error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case w.gate <- struct{}{}:
	}
	defer func() { <-w.gate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	var change graphChange
	err := w.store.RunInTransaction(ctx, message, func(tx storage.Transaction) error {
		if err := w.verifyMarker(ctx, tx); err != nil {
			return err
		}
		if w.index == nil || owner == nil {
			return fn(tx)
		}
		stamp, ok := tx.(rootReader)
		if !ok {
			return fn(tx)
		}
		before, err := rootOf(ctx, stamp)
		if err != nil {
			return err
		}
		if err = fn(tx); err != nil {
			return err
		}
		after, err := rootOf(ctx, stamp)
		if err != nil {
			return err
		}
		change = graphChange{before: before, after: after, owner: *owner}
		return nil
	})
	if w.index != nil && owner != nil {
		if err != nil {
			w.index.discard()
		} else if change.before != change.after && change.before == w.index.valid.stamp && change.owner.public != "" {
			// A cache failure cannot undo or replay a committed mutation.
			_ = w.index.view(ctx, w, &change, func(*readView) error { return nil })
		}
	}
	return err
}

func (w *Workspace) Read(ctx context.Context, id, revision string) (Bead, error) {
	if revision != "" {
		return Bead{}, ErrHistoryUnavailable
	}
	if w.index == nil {
		return w.ReadForWrite(ctx, id)
	}
	var b Bead
	err := w.withView(ctx, func(v *readView) error {
		var err error
		b, err = v.read(id)
		return err
	})
	if err != nil {
		return Bead{}, err
	}
	return b, nil
}

// ReadForWrite bypasses every cache. Mutations still compare the complete
// prior value inside the actual write transaction.
func (w *Workspace) ReadForWrite(ctx context.Context, id string) (Bead, error) {
	var b Bead
	err := w.run(ctx, "read generic bead", func(tx storage.Transaction) error {
		var err error
		b, err = w.registry.Read(ctx, tx, id)
		return err
	})
	if err != nil {
		return Bead{}, err
	}
	return b, nil
}

func (w *Workspace) Create(ctx context.Context, key, actor string, b Bead) error {
	return w.runOwned(ctx, "create generic bead", &graphOwner{public: b.ID, key: key}, func(tx storage.Transaction) error {
		if err := w.registry.prepareReferences(ctx, tx, b); err != nil {
			return err
		}
		return w.registry.Create(ctx, tx, key, actor, b)
	})
}

// Replace checks the complete prior value under the same transaction as
// the edit. Value equality does not prove revision identity after an ABA.
func (w *Workspace) Replace(ctx context.Context, actor string, before Bead, guard TypeRef, body, metadata Object) error {
	return w.ReplaceAs(ctx, actor, before, guard, before.TypeRef, body, metadata)
}

// ReplaceAs validates the resulting concrete type and projection in the
// same transaction as the guard. It cannot rename the public or private ID.
func (w *Workspace) ReplaceAs(ctx context.Context, actor string, before Bead, guard, typ TypeRef, body, metadata Object) error {
	if c, ok := w.registry.types[typ]; !ok || c.abstract {
		return ErrInvalidValue
	}
	return w.runOwned(ctx, "update generic bead", &graphOwner{public: before.ID}, func(tx storage.Transaction) error {
		current, err := w.registry.Read(ctx, tx, before.ID)
		if err != nil {
			return err
		}
		if !equal(current, before) || !w.registry.Is(current.TypeRef, guard) {
			return fmt.Errorf("%w for %s", ErrPrecondition, before.ID)
		}
		if w.NativeIssue(current.TypeRef) || w.NativeIssue(typ) {
			return w.registry.editIssue(ctx, tx, actor, current, Bead{ID: before.ID, TypeRef: typ, Body: body, Metadata: metadata})
		}
		if err = w.registry.prepareReferences(ctx, tx, Bead{ID: before.ID, TypeRef: typ, Body: body}); err != nil {
			return err
		}
		return w.registry.updateAs(ctx, tx, before.ID, actor, guard, typ, body, metadata)
	})
}

// Snapshot includes native Issues only for the combined profile. Lite rows
// omit descriptions, so hydrate the complete inventory before returning it.
func (w *Workspace) Snapshot(ctx context.Context) ([]Bead, error) {
	var out []Bead
	err := w.run(ctx, "read generic bead inventory", func(tx storage.Transaction) error {
		var err error
		out, err = w.snapshot(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (w *Workspace) snapshot(ctx context.Context, tx storage.Transaction) ([]Bead, error) {
	var rows []*types.Issue
	var err error
	if fast, ok := tx.(interface {
		GenericBodies(context.Context) ([]*types.Issue, error)
	}); ok {
		rows, err = fast.GenericBodies(storage.WithGenericScan(ctx))
	} else {
		rows, err = tx.SearchIssues(storage.WithGenericScan(ctx), "", types.IssueFilter{})
	}
	if err != nil {
		return nil, err
	}
	out := make([]Bead, 0, len(rows))
	names := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row == nil {
			return nil, errors.New("missing inventory row")
		}
		var b Bead
		if row.IssueType != Marker {
			full, loadErr := tx.GetIssue(ctx, row.ID)
			if loadErr != nil {
				return nil, loadErr
			}
			if full == nil || full.ID != row.ID {
				return nil, ErrMissing
			}
			b, err = w.registry.projectIssue(ctx, tx, full)
		} else {
			b, err = w.registry.Decode(row)
		}
		if err != nil {
			return nil, err
		}
		name := b.ID
		out = append(out, b)
		if names[name] {
			return nil, fmt.Errorf("ambiguous public ID on row %s", row.ID)
		}
		names[name] = true
	}
	return out, nil
}

// ResolveType binds an argument before iterating over candidate values.
func (w *Workspace) ResolveType(arg TypeRef) (TypeRef, error) {
	id, err := w.registry.ResolveType(arg)
	if err != nil {
		return TypeRef{}, ErrInvalidValue
	}
	return id, nil
}

// MatchesType follows declared parents across authorities. An omitted
// authority compares the relative name along the chain.
func (w *Workspace) MatchesType(actual, want TypeRef, exact bool) bool {
	for id := range w.registry.types[actual].ancestors {
		if (!exact || id == actual) && want.Type == id.Type && (want.Authority == "" || want.Authority == id.Authority) {
			return true
		}
	}
	return false
}

// Insert allocates the physical key independently of the caller's public ID.
// All types in this private workspace are visible to its sole principal.
func (w *Workspace) Insert(ctx context.Context, actor string, b Bead) (Bead, error) {
	found, err := w.registry.ResolveType(b.TypeRef)
	if err != nil || w.registry.types[found].abstract {
		return Bead{}, ErrInvalidValue
	}
	b.TypeRef = found
	owner := graphOwner{public: b.ID}
	err = w.runOwned(ctx, "insert generic bead", &owner, func(tx storage.Transaction) error {
		if w.registry.native(found) {
			owner.key = b.ID
			var insertErr error
			b, insertErr = w.registry.insertIssue(ctx, tx, actor, b)
			return insertErr
		}
		prefix, err := tx.GetConfig(ctx, "issue_prefix")
		if err != nil {
			return err
		}
		if prefix == "" {
			return errors.New("missing issue prefix")
		}
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		key := fmt.Sprintf("%s-%x", prefix, nonce)
		owner.key = key
		if err := w.registry.prepareReferences(ctx, tx, b); err != nil {
			return err
		}
		return w.registry.Create(ctx, tx, key, actor, b)
	})
	if err != nil {
		return Bead{}, err
	}
	return b, nil
}

var ErrInvalidValue = errors.New("invalid generic bead")
var ErrMissing = errors.New("generic bead not found")

// Delete rechecks the complete incoming managed graph in the writer
// snapshot for both preview and commit. Ordinary citations can dangle.
func (w *Workspace) Delete(ctx context.Context, before Bead, preview bool) error {
	return w.runOwned(ctx, "delete generic bead", &graphOwner{public: before.ID, remove: true}, func(tx storage.Transaction) error {
		row, err := w.registry.lookup(ctx, tx, before.ID)
		if err != nil {
			return err
		}
		if row == nil || row.IssueType != Marker {
			return ErrMissing
		}
		current, err := w.registry.Decode(row)
		if err != nil {
			return err
		}
		if !equal(current, before) {
			return ErrPrecondition
		}
		rows, err := identityRows(ctx, tx)
		if err != nil {
			return err
		}
		inv, err := w.registry.indexRows(rows)
		if err != nil {
			return err
		}
		for _, e := range inv.edges {
			if e.relationship.Type != "" && e.owner != row.ID && e.scope == "" && e.rev == "" && e.target == before.ID {
				return ErrRestricted
			}
		}
		for _, candidate := range rows {
			links, err := tx.GetDependencyRecords(ctx, candidate.ID)
			if err != nil {
				return err
			}
			for _, link := range links {
				if candidate.ID == row.ID || link.DependsOnID == row.ID {
					return ErrLinked
				}
			}
		}
		if preview {
			return nil
		}
		if err := tx.DeleteIssue(storage.WithGenericWrite(ctx, row.ID), row.ID); err != nil {
			return err
		}
		remaining, err := w.registry.lookup(ctx, tx, before.ID)
		if err != nil {
			return err
		}
		if remaining != nil {
			return errors.New("generic deletion did not persist")
		}
		return nil
	})
}

var ErrRestricted = errors.New("surviving relationship targets this bead")

var ErrLinked = errors.New("generic bead has native links")

// Markdown renders only the properties remaining after selection.
func (w *Workspace) Markdown(id TypeRef, visible Object) (string, error) {
	return w.registry.Markdown(id, visible)
}
