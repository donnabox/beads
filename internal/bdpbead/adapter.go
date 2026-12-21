package bdpbead

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

// Tx is the subset of a native transaction needed by this adapter. The caller
// must return any failure to RunInTransaction to roll back a lossy write.
type Tx interface {
	SearchIssues(context.Context, string, types.IssueFilter) ([]*types.Issue, error)
	GetIssue(context.Context, string) (*types.Issue, error)
	CreateIssue(context.Context, *types.Issue, string) error
	UpdateIssue(context.Context, string, map[string]any, string) error
}

// lookup is a 1.5 scan. It returns the native key only inside the adapter.
// Refuse ambiguous IDs even if one of the rows is an ordinary Issue.
func (r *Registry) lookup(ctx context.Context, tx Tx, public string) (*types.Issue, error) {
	if !publicPath(public) {
		return nil, fmt.Errorf("%w: invalid public ID", ErrInvalidValue)
	}
	rows, err := identityRows(ctx, tx)
	if err != nil {
		return nil, err
	}
	var match *types.Issue
	for _, row := range rows {
		if row == nil {
			return nil, fmt.Errorf("missing inventory row")
		}
		name := row.ID
		if row.IssueType == Marker {
			_, key, err := privateData(row.Metadata)
			if err != nil {
				return nil, fmt.Errorf("damaged row %s: %w", row.ID, err)
			}
			name = key.ID
		}
		if name == public {
			if match != nil {
				return nil, fmt.Errorf("ambiguous public ID")
			}
			match = row
		}
	}
	if match == nil {
		return nil, nil
	}
	// Lite keeps the metadata but omits the description. Read the complete
	// matching row under the same transaction before projecting or editing it.
	full, err := tx.GetIssue(ctx, match.ID)
	if err != nil {
		return nil, err
	}
	if full == nil || full.ID != match.ID || full.IssueType != match.IssueType {
		return nil, fmt.Errorf("row changed during lookup")
	}
	if full.IssueType == Marker {
		_, e, err := privateData(full.Metadata)
		if err != nil || e.ID != public {
			return nil, fmt.Errorf("identity changed during lookup")
		}
	}
	return full, nil
}

// Read resolves only public names. A generic row's physical ID is never an alias.
func (r *Registry) Read(ctx context.Context, tx Tx, public string) (Bead, error) {
	row, err := r.lookup(ctx, tx, public)
	if err != nil {
		return Bead{}, err
	}
	if row != nil && row.IssueType != Marker && r.issueBase.Authority != "" {
		return r.projectIssue(ctx, tx, row)
	}
	if row == nil || row.IssueType != Marker {
		return Bead{}, ErrMissing
	}
	return r.Decode(row)
}

// Create requires serialized name allocation in a single-writer workspace.
func (r *Registry) Create(ctx context.Context, tx Tx, id, actor string, b Bead) error {
	return r.createOrdered(ctx, tx, id, actor, b, 0)
}
func (r *Registry) createOrdered(ctx context.Context, tx Tx, id, actor string, b Bead, ordinal uint64) error {
	row, err := r.encodeOrdered(id, b, ordinal)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidValue, err)
	}
	existing, err := r.lookup(ctx, tx, b.ID)
	if err != nil {
		return err
	}
	if existing != nil {
		return ErrNameTaken
	}
	if err := tx.CreateIssue(storage.WithGenericWrite(ctx, id), row, actor); err != nil {
		return err
	}
	return r.verify(ctx, tx, id, b)
}

// Update checks the stored type before applying either replacement. A nil
// object preserves that part, an empty object replaces it with an empty one.
func (r *Registry) Update(ctx context.Context, tx Tx, public, actor string, guard TypeRef, body, metadata Object) error {
	return r.updateAs(ctx, tx, public, actor, guard, TypeRef{}, body, metadata)
}
func (r *Registry) updateAs(ctx context.Context, tx Tx, public, actor string, guard, typ TypeRef, body, metadata Object) error {
	row, err := r.lookup(ctx, tx, public)
	if err != nil {
		return err
	}
	current, err := r.Decode(row)
	if err != nil {
		return err
	}
	return r.updateResolved(ctx, tx, row.ID, current, actor, guard, typ, body, metadata)
}

// The current value and key must come from this write transaction. Never
// use an indexed reader or a previously returned representation here.
func (r *Registry) updateResolved(ctx context.Context, tx Tx, id string, current Bead, actor string, guard, typ TypeRef, body, metadata Object) error {
	public := current.ID
	if !r.Is(current.TypeRef, guard) {
		return fmt.Errorf("type precondition failed for %s", public)
	}
	next := current
	if typ != (TypeRef{}) {
		next.TypeRef = typ
	}
	if body != nil {
		next.Body = body
	}
	if metadata != nil {
		next.Metadata = metadata
	}
	replacement, err := r.Encode(id, next)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidValue, err)
	}
	if equal(current, next) {
		return nil
	}
	patch := map[string]any{"title": replacement.Title, "description": replacement.Description, "metadata": replacement.Metadata}
	if err := tx.UpdateIssue(storage.WithGenericWrite(ctx, id), id, patch, actor); err != nil {
		return err
	}
	return r.verify(ctx, tx, id, next)
}

// Ignore object order and whitespace but never compare via rounded floats.
func equal(a, b Bead) bool {
	return equalJSONValues(a, b, false)
}

// Dolt's JSON column can return 1 for 1.0, including in nested metadata.
// Only tolerate redundant fractional zeroes when verifying a stored write.
// Never round through float64 or change comparison policy for CAS or guards.
func storedIssueEqual(got, want Bead) bool {
	gm, wm := got.Metadata, want.Metadata
	got.Metadata, want.Metadata = nil, nil
	return equal(got, want) && equalJSONValues(Bead{Metadata: gm}, Bead{Metadata: wm}, true)
}

func stripFractionZeros(value any) any {
	switch v := value.(type) {
	case json.Number:
		s := v.String()
		if strings.Contains(s, ".") && !strings.ContainsAny(s, "eE") {
			return json.Number(strings.TrimSuffix(strings.TrimRight(s, "0"), "."))
		}
	case map[string]any:
		for key, item := range v {
			v[key] = stripFractionZeros(item)
		}
	case []any:
		for i, item := range v {
			v[i] = stripFractionZeros(item)
		}
	}
	return value
}

func equalJSONValues(a, b any, storedMetadata bool) bool {
	var data [2]any
	for i, v := range []any{a, b} {
		raw, err := json.Marshal(v)
		if err != nil {
			return false
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&data[i]) != nil {
			return false
		}
		if storedMetadata {
			data[i] = stripFractionZeros(data[i])
		}
	}
	return reflect.DeepEqual(data[0], data[1])
}

func (r *Registry) verify(ctx context.Context, tx Tx, id string, want Bead) error {
	row, err := tx.GetIssue(ctx, id)
	if err != nil {
		return err
	}
	got, err := r.Decode(row)
	if err != nil {
		return err
	}
	if row.ID != id || !equal(got, want) {
		return fmt.Errorf("lossy storage projection for %s", id)
	}
	return nil
}

// SetupTx runs only during exclusive provisioning of an empty workspace.
type SetupTx interface {
	GetConfig(context.Context, string) (string, error)
	SetConfig(context.Context, string, string) error
	SearchIssueIDs(context.Context, string, types.IssueFilter) ([]string, error)
}

// RegisterFresh refuses to claim existing data or replace an existing type
// configuration. The caller supplies the store's effective custom types, including
// YAML. Existing workspaces need a separate ownership and migration check.
func RegisterFresh(ctx context.Context, tx SetupTx, effective []string) error {
	value, err := tx.GetConfig(ctx, "types.custom")
	if err != nil {
		return err
	}
	if len(effective) != 0 || value != "" {
		return fmt.Errorf("custom types already configured")
	}
	ids, err := tx.SearchIssueIDs(ctx, "", types.IssueFilter{Limit: 1})
	if err != nil {
		return err
	}
	if len(ids) != 0 {
		return fmt.Errorf("workspace already contains issues")
	}
	return tx.SetConfig(ctx, "types.custom", `["bdp"]`)
}

// Match operates on caller-visible rows. Apply predicates to the reconstructed
// body, never the native workflow status, placeholder title or private metadata.
func (r *Registry) Match(row *types.Issue, want TypeRef, where func(Bead) bool) (bool, error) {
	if !r.Is(want, want) {
		return false, fmt.Errorf("unknown filter type %v", want)
	}
	if row == nil || row.IssueType != Marker {
		return false, nil
	}
	b, err := r.Decode(row)
	if err != nil {
		return false, err
	}
	return r.Is(b.TypeRef, want) && (where == nil || where(b)), nil
}

func identityRows(ctx context.Context, tx Tx) ([]*types.Issue, error) {
	ctx = storage.WithGenericScan(ctx)
	if fast, ok := tx.(interface {
		GenericInventory(context.Context) ([]*types.Issue, error)
	}); ok {
		return fast.GenericInventory(ctx)
	}
	return tx.SearchIssues(ctx, "", types.IssueFilter{Lite: true})
}
