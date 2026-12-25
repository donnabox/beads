package bdpbead

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/workspacegate"
)

var ErrMissing = errors.New("bead not found")

const OwnerKey = storage.GenericOwnerKey

// Workspace owns a private session for one already provisioned server store.
// Close drops the pinned session before releasing exclusive access.
type Workspace struct {
	hold     *workspacegate.Handle
	marker   string
	registry *Registry
	gate     chan struct{}
	index    *readIndex
}

func OpenReader(ctx context.Context, src snapshotStore, r *Registry, digest string) (*Workspace, error) {
	if src == nil || !src.GenericServerMode() || !src.IsReadOnly() || src.GenericWorkspaceDir() == "" || r == nil || len(r.types) == 0 || digest == "" {
		return nil, errors.New("expected dedicated pinned server workspace")
	}
	gate, err := workspacegate.ForWorkspace(src.GenericWorkspaceDir())
	if err != nil {
		return nil, err
	}
	hold, err := gate.Acquire(ctx, workspacegate.Exclusive, workspacegate.Options{})
	if err != nil {
		return nil, err
	}
	w := &Workspace{hold: hold, marker: "generic-v1:" + digest, registry: r, gate: make(chan struct{}, 1), index: &readIndex{src: src}}
	if err := w.withView(ctx, func(*readView) error { return nil }); err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}

func (w *Workspace) Close() {
	w.gate <- struct{}{}
	defer func() { <-w.gate }()
	if w.index != nil {
		w.index.discard()
		w.index = nil
		_ = w.hold.Release()
	}
}

func (w *Workspace) withView(ctx context.Context, fn func(*readView) error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case w.gate <- struct{}{}:
	}
	defer func() { <-w.gate }()
	if w.index == nil {
		return errors.New("read index unavailable")
	}
	return w.index.view(ctx, w, fn)
}

func (r *Registry) inventory(ctx context.Context, tx storage.GenericReader) (inventory, error) {
	rows, err := tx.GenericBodies(storage.WithGenericScan(ctx))
	if err != nil {
		return inventory{}, err
	}
	for _, row := range rows {
		if _, err := r.Decode(row); err != nil {
			return inventory{}, err
		}
	}
	return r.indexRows(rows)
}

func (w *Workspace) Read(ctx context.Context, id string) (Bead, error) {
	var b Bead
	err := w.withView(ctx, func(v *readView) error { var e error; b, e = v.read(id); return e })
	if err != nil {
		return Bead{}, err
	}
	return b, nil
}

// List reads the first matching public IDs strictly after the cursor.
// A caller filter runs inside the same snapshot, before applying the limit.
func (w *Workspace) List(ctx context.Context, after string, limit int, include func(Bead) bool) ([]Bead, error) {
	if limit < 1 || limit > 1001 {
		return nil, errors.New("invalid page size")
	}
	out := []Bead{}
	err := w.withView(ctx, func(v *readView) error {
		for len(out) < limit {
			rows, err := v.sql.QueryContext(ctx, "SELECT bdp_id FROM bead_identity WHERE bdp_id > ? ORDER BY bdp_id LIMIT ?", []byte(after), limit-len(out))
			if err != nil {
				return err
			}
			var ids []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return err
				}
				ids = append(ids, id)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			for _, id := range ids {
				if id <= after {
					return errors.New("invalid index order")
				}
				after = id
				b, err := v.read(id)
				if err != nil {
					return err
				}
				if include == nil || include(b) {
					out = append(out, b)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (w *Workspace) verifyMarker(ctx context.Context, tx storage.GenericReader) error {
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
