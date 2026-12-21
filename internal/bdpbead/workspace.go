package bdpbead

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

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
	_, err := w.ReplaceAndRead(ctx, actor, before, guard, typ, body, metadata, nil)
	return err
}

// StateGuard tests the public view of a bead in the mutation transaction.
// It must not re-enter the workspace. A nil guard skips graph projection.
type StateGuard func(Bead) (bool, error)

func (w *Workspace) checkState(ctx context.Context, tx storage.Transaction, b Bead, check StateGuard) error {
	if check == nil {
		return nil
	}
	// Incoming links and blocker state can change without changing the
	// owner's stored value. Use the same transaction-local views as receipts.
	var err error
	if w.NativeIssue(b.TypeRef) {
		b, err = w.registry.issueReceipt(ctx, tx, b.ID)
	} else {
		b, err = w.memoryReceipt(ctx, tx, b)
	}
	if err != nil {
		return err
	}
	ok, err := check(b)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPrecondition
	}
	return nil
}

// ReplaceAndRead projects the resulting Issue graph before committing.
func (w *Workspace) ReplaceAndRead(ctx context.Context, actor string, before Bead, guard, typ TypeRef, body, metadata Object, check StateGuard) (Bead, error) {
	after := Bead{ID: before.ID, TypeRef: typ, Body: body, Metadata: metadata}
	if c, ok := w.registry.types[typ]; !ok || c.abstract {
		return Bead{}, ErrInvalidValue
	}
	err := w.runOwned(ctx, "update generic bead", &graphOwner{public: before.ID}, func(tx storage.Transaction) error {
		current, err := w.registry.Read(ctx, tx, before.ID)
		if err != nil {
			return err
		}
		if !equal(current, before) || !w.registry.Is(current.TypeRef, guard) {
			return fmt.Errorf("%w for %s", ErrPrecondition, before.ID)
		}
		if err := w.checkState(ctx, tx, current, check); err != nil {
			return err
		}
		if w.NativeIssue(current.TypeRef) || w.NativeIssue(typ) {
			if err := w.registry.editIssue(ctx, tx, actor, current, after); err != nil {
				return err
			}
			after, err = w.registry.issueReceipt(ctx, tx, before.ID)
			return err
		}
		if err = w.registry.prepareReferences(ctx, tx, Bead{ID: before.ID, TypeRef: typ, Body: body}); err != nil {
			return err
		}
		if err = w.registry.updateAs(ctx, tx, before.ID, actor, guard, typ, body, metadata); err != nil {
			return err
		}
		after, err = w.memoryReceipt(ctx, tx, after)
		return err
	})
	if err != nil {
		return Bead{}, err
	}
	return after, nil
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
	ids, err := nativeIDs(rows)
	if err != nil {
		return nil, err
	}
	native, err := w.registry.loadNativeIssues(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	if err = w.registry.projectAnnotations(rows, native); err != nil {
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
			b = native[row.ID]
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
	return w.insert(ctx, actor, b, insertExact)
}

// Mint assigns a public name in the same transaction as identity checks and
// creation. For native Issues the public name must also be a valid row key.
func (w *Workspace) Mint(ctx context.Context, actor string, b Bead, prefix string) (Bead, error) {
	if b.ID != "" {
		return Bead{}, ErrInvalidValue
	}
	b.ID = prefix
	return w.insert(ctx, actor, b, insertMint)
}

// InsertAbsent commits a fresh update only while its public ID is free.
// The caller's earlier read chooses an edit shape, never authorizes a write.
func (w *Workspace) InsertAbsent(ctx context.Context, actor string, b Bead) (Bead, error) {
	return w.insert(ctx, actor, b, insertAbsent)
}

type insertMode int

const (
	insertExact insertMode = iota
	insertMint
	insertAbsent
)

func (w *Workspace) insert(ctx context.Context, actor string, b Bead, mode insertMode) (Bead, error) {
	found, err := w.registry.ResolveType(b.TypeRef)
	if err != nil || w.registry.types[found].abstract {
		return Bead{}, ErrInvalidValue
	}
	b.TypeRef = found
	owner := graphOwner{public: b.ID}
	err = w.runOwned(ctx, "insert generic bead", &owner, func(tx storage.Transaction) error {
		if mode == insertAbsent {
			prior, e := w.registry.lookup(ctx, tx, b.ID)
			if e != nil {
				return e
			}
			if prior != nil {
				return ErrPrecondition
			}
		}
		if mode == insertMint {
			if b.ID == "" {
				prefix, e := tx.GetConfig(ctx, "issue_prefix")
				if e != nil {
					return e
				}
				if prefix == "" {
					return ErrInvalidValue
				}
				b.ID = prefix + "-"
			}
			var suffix [12]byte
			if _, e := rand.Read(suffix[:]); e != nil {
				return e
			}
			b.ID += fmt.Sprintf("%x", suffix)
			owner.public = b.ID
		}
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
		if err = w.registry.Create(ctx, tx, key, actor, b); err != nil {
			return err
		}
		b, err = w.memoryReceipt(ctx, tx, b)
		return err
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
	_, err := w.DeleteWithAttachments(ctx, before, preview, false, nil)
	return err
}

func (w *Workspace) DeleteWithAttachments(ctx context.Context, before Bead, preview, cascade bool, check StateGuard) ([]IssueRef, error) {
	var affected []IssueRef
	err := w.run(ctx, "delete generic bead", func(tx storage.Transaction) error {
		row, err := w.registry.lookup(ctx, tx, before.ID)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrMissing
		}
		plan := retirement{preview: preview, cascade: cascade}
		var current Bead
		if row.IssueType == Marker {
			current, err = w.registry.Decode(row)
		} else {
			if !w.NativeIssue(before.TypeRef) || row.ID != before.ID {
				return ErrPrecondition
			}
			// Check for private annotations that cannot be disclosed in affected.
			if _, err := w.registry.visibleIssue(ctx, tx, row); err != nil {
				return err
			}
			current, err = w.registry.projectIssue(ctx, tx, row)
			plan.issue = row.ID
		}
		if err != nil {
			return err
		}
		if !equal(current, before) {
			return ErrPrecondition
		}
		if err := w.checkState(ctx, tx, current, check); err != nil {
			return err
		}
		affected, err = w.retire(ctx, tx, []string{before.ID}, plan)
		return err
	})
	return affected, err
}

var ErrCascadeRequired = errors.New("retiring attachments requires cascade consent")

var ErrRestricted = errors.New("surviving relationship targets this bead")

var ErrUnmappedAnnotation = errors.New("native annotation has no public identity")

var ErrLinked = errors.New("generic bead has native links")

// Markdown renders only the properties remaining after selection.
func (w *Workspace) Markdown(id TypeRef, visible Object) (string, error) {
	return w.registry.Markdown(id, visible)
}

// Comment order is a private append position, never a public identity,
// timestamp or target revision. The writer serializes allocation with the
// endpoint check. The scan also serves as the reference implementation for
// the temporary index, where identity rows can be selected by type.
type discussionEntry struct {
	ordinal             uint64
	public, target, key string
}

func (r *Registry) discussionRows(rows []*types.Issue) ([]discussionEntry, error) {
	typ := TypeRef{Authority: r.prefixes["annotation"], Type: "Comment"}
	if typ.Authority == "" {
		return nil, nil
	}
	var entries []discussionEntry
	seen := map[uint64]bool{}
	for _, row := range rows {
		if row == nil {
			return nil, ErrInvalidValue
		}
		if row.IssueType != Marker {
			continue
		}
		_, e, err := privateData(row.Metadata)
		if err != nil {
			return nil, err
		}
		if !r.Is(e.TypeRef, typ) {
			continue
		}
		var target struct{ ID, Scope, Rev string }
		if e.CommentOrder == 0 || seen[e.CommentOrder] || json.Unmarshal(e.Properties["target"], &target) != nil || target.ID == "" || target.Scope != "" || target.Rev != "" {
			return nil, ErrInvalidValue
		}
		seen[e.CommentOrder] = true
		entries = append(entries, discussionEntry{e.CommentOrder, e.ID, target.ID, row.ID})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ordinal < entries[j].ordinal })
	return entries, nil
}

func (r *Registry) projectAnnotations(rows []*types.Issue, issues map[string]Bead) error {
	entries, err := r.discussionRows(rows)
	if err != nil {
		return err
	}
	refs := map[string][]IssueRef{}
	for _, entry := range entries {
		if _, ok := issues[entry.target]; ok {
			refs[entry.target] = append(refs[entry.target], IssueRef{ID: entry.public})
		}
	}
	for id, ids := range refs {
		data, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		issues[id].Body["comments"] = data
	}
	labels := map[string][]IssueRef{}
	typ := TypeRef{Authority: r.prefixes["annotation"], Type: "Label"}
	for _, row := range rows {
		if row.IssueType != Marker || typ.Authority == "" {
			continue
		}
		_, e, err := privateData(row.Metadata)
		if err != nil {
			return err
		}
		if !r.Is(e.TypeRef, typ) {
			continue
		}
		var target IssueRef
		if json.Unmarshal(e.Properties["target"], &target) != nil || target.ID == "" {
			return ErrInvalidValue
		}
		if _, ok := issues[target.ID]; ok {
			labels[target.ID] = append(labels[target.ID], IssueRef{ID: e.ID})
		}
	}
	for id, ids := range labels {
		sort.Slice(ids, func(i, j int) bool { return ids[i].ID < ids[j].ID })
		data, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		issues[id].Body["labels"] = data
	}
	return nil
}

// AppendIssueComment only accepts native Issues in the dedicated profile.
// The target row is never updated. Attribution defaults to the caller.
func (w *Workspace) AppendIssueComment(ctx context.Context, actor, target, body, author string, check func(Bead) error) error {
	return w.appendComment(ctx, actor, target, body, author, true, check)
}

// AppendComment accepts a public bead identity. The older Issue operation
// continues to require a native Issue even when a generic target exists.
func (w *Workspace) AppendComment(ctx context.Context, actor, target, body, author string, check func(Bead) error) error {
	return w.appendComment(ctx, actor, target, body, author, false, check)
}

func (w *Workspace) appendComment(ctx context.Context, actor, target, body, author string, issueOnly bool, check func(Bead) error) error {
	typ := TypeRef{Authority: w.registry.prefixes["annotation"], Type: "Comment"}
	if actor == "" || target == "" || typ.Authority == "" || author != "" && author != actor {
		return ErrInvalidValue
	}
	owner := graphOwner{}
	return w.runOwned(ctx, "append comment", &owner, func(tx storage.Transaction) error {
		row, err := w.registry.lookup(ctx, tx, target)
		if err != nil {
			return err
		}
		if row == nil || issueOnly && row.IssueType == Marker {
			return ErrMissing
		}
		if row.IssueType == Marker {
			if _, err := w.registry.Decode(row); err != nil {
				return err
			}
		} else if _, err = w.registry.visibleIssue(ctx, tx, row); err != nil {
			return err
		}
		rows, err := identityRows(ctx, tx)
		if err != nil {
			return err
		}
		entries, err := w.registry.discussionRows(rows)
		if err != nil {
			return err
		}
		var n uint64 = 1
		if len(entries) > 0 {
			n = entries[len(entries)-1].ordinal + 1
		}
		if n == 0 {
			return ErrInvalidValue
		}
		prefix, err := tx.GetConfig(ctx, "issue_prefix")
		if err != nil {
			return err
		}
		if prefix == "" {
			return ErrInvalidValue
		}
		var nonce [28]byte
		if _, err = rand.Read(nonce[:]); err != nil {
			return err
		}
		ref, err := json.Marshal(IssueRef{ID: target})
		if err != nil {
			return err
		}
		attribution, err := json.Marshal(actor)
		if err != nil {
			return err
		}
		text, err := json.Marshal(body)
		if err != nil {
			return err
		}
		b := Bead{ID: fmt.Sprintf("%s-%x", prefix, nonce[:12]), TypeRef: typ, Body: Object{"target": ref, "author": attribution, "body": text}}
		key := fmt.Sprintf("%s-%x", prefix, nonce[12:])
		owner.public = b.ID
		owner.key = key
		if err = w.registry.createOrdered(ctx, tx, key, actor, b, n); err != nil {
			return err
		}
		persisted, err := tx.GetIssue(ctx, key)
		if err != nil {
			return err
		}
		if persisted == nil {
			return ErrMissing
		}
		_, saved, err := privateData(persisted.Metadata)
		if err != nil || saved.CommentOrder != n {
			return ErrInvalidValue
		}
		return check(b)
	})
}

func (w *Workspace) Comments(ctx context.Context, target string) ([]Bead, error) {
	results := []Bead{}
	err := w.run(ctx, "read Annotation comments", func(tx storage.Transaction) error {
		rows, err := identityRows(ctx, tx)
		if err != nil {
			return err
		}
		entries, err := w.registry.discussionRows(rows)
		if err != nil {
			return err
		}
		inv, err := w.registry.indexRows(rows)
		if err != nil {
			return err
		}
		if target != "" && inv.ids[target] == "" {
			return ErrMissing
		}
		for _, entry := range entries {
			if target != "" && entry.target != target {
				continue
			}
			if inv.ids[entry.target] == "" || inv.ids[entry.public] != entry.key {
				return ErrMissing
			}
			row, err := tx.GetIssue(ctx, entry.key)
			if err != nil {
				return err
			}
			b, err := w.registry.Decode(row)
			if err != nil || b.ID != entry.public {
				return ErrInvalidValue
			}
			results = append(results, b)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// ListTitle returns the designated title slot after inheritance. It never
// fetches a value the caller did not select.
func (w *Workspace) ListTitle(id TypeRef) string {
	return w.registry.types[id].slots[0].Name
}
