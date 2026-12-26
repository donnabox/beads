package bdpbead

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/storage"
)

type snapshotStore interface {
	DB() *sql.DB
	GenericServerMode() bool
	GenericWorkspaceDir() string
	IsReadOnly() bool
	OpenGenericReader(context.Context) (*sql.DB, *sql.Conn, error)
	GenericSnapshot(*sql.Tx) storage.GenericReader
}

// Each index belongs to one exclusive loopback workspace. No per-user
// visibility, historical reads or write decisions can share this index.
type generation struct {
	store              *sql.DB
	registry           *Registry
	marker, visibility string
	stamp
}

type readIndex struct {
	pool   *sql.DB
	conn   *sql.Conn
	valid  generation
	src    snapshotStore
	builds int
}

func (i *readIndex) discard() {
	i.valid = generation{}

	if i.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := i.conn.ExecContext(ctx, dropGraph); err != nil {
		_ = i.conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = i.conn.Close()
	_ = i.pool.Close()
	i.pool = nil
	i.conn = nil
}

func (i *readIndex) view(ctx context.Context, w *Workspace, fn func(*readView) error) error {
	db := i.src.DB()
	if i.conn != nil && i.valid.store != db {
		i.discard()
	}
	if i.conn == nil {
		pool, conn, err := i.src.OpenGenericReader(ctx)
		if err != nil {
			return err
		}
		i.pool = pool
		i.conn = conn
	}
	success := false
	defer func() {
		if !success {
			i.discard()
		}
	}()
	tx, err := i.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	s := i.src.GenericSnapshot(tx)
	if err = w.verifyMarker(ctx, s); err != nil {
		return err
	}
	g := generation{store: db, registry: w.registry, marker: w.marker, visibility: "local-exclusive"}
	if err = tx.QueryRowContext(ctx, "SELECT ACTIVE_BRANCH(), DOLT_HASHOF_DB()").Scan(&g.branch, &g.root); err != nil {
		return err
	}
	if g.branch == "" || g.root == "" {
		return errors.New("missing graph snapshot identity")
	}
	var branch string
	if err = db.QueryRowContext(ctx, "SELECT ACTIVE_BRANCH()").Scan(&branch); err != nil || branch != g.branch {
		return errors.New("read session branch mismatch")
	}
	if i.valid != g {
		i.valid = generation{}
		v, err := w.registry.inventory(ctx, s)
		if err != nil {
			return err
		}
		if err = v.load(ctx, tx, w.registry); err != nil {
			return fmt.Errorf("build read index: %w", err)
		}
		i.builds++
	}
	view := &readView{ctx: ctx, registry: w.registry, tx: s, sql: tx}
	// A semantic refusal does not invalidate an otherwise successful build.
	result := fn(view)
	if result != nil && !errors.Is(result, ErrMissing) {
		return result
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	i.valid = g
	success = true
	return result
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Use the same clone-stable key as the 2.0 storage design. Check the
// complete pair during installation; the hash is not an authorization token.
func graphTypeKey(t TypeRef) int64 {
	b, _ := json.Marshal([]any{"bdp-type-v1", nullable(t.Authority), t.Type})
	h := sha256.Sum256(b)
	return int64(binary.BigEndian.Uint64(h[:8])) //nolint:gosec // signed bit pattern by design
}

const dropGraph = "DROP TEMPORARY TABLE IF EXISTS bead_refs, bead_identity, bead_type_ancestors, bead_types"

// Keep ordinary secondary indexes. The pinned Dolt 2.6.0 with a temporary
// primary key can return incomplete joins after lookups. The registry and
// inventory enforce uniqueness before publication. See TestGenericIndexServer.
func (v inventory) load(ctx context.Context, tx *sql.Tx, r *Registry) error {
	for _, stmt := range []string{
		dropGraph,
		`CREATE TEMPORARY TABLE bead_types (
 type_id BIGINT NOT NULL, authority VARBINARY(1024), type_path VARBINARY(1024) NOT NULL, KEY by_id(type_id))`,
		`CREATE TEMPORARY TABLE bead_type_ancestors (
 type_id BIGINT NOT NULL,ancestor_id BIGINT NOT NULL,depth INT UNSIGNED NOT NULL, KEY by_ancestor(ancestor_id), KEY by_type(type_id))`,
		`CREATE TEMPORARY TABLE bead_identity (
 issue_id VARCHAR(255) NOT NULL, bdp_id VARBINARY(1024) NOT NULL,
 bdp_type_id BIGINT NOT NULL, KEY by_public(bdp_id), KEY by_type(bdp_type_id), KEY by_issue(issue_id)) COLLATE=utf8mb4_bin`,
		`CREATE TEMPORARY TABLE bead_refs (
 source_id VARCHAR(255) NOT NULL, occurrence_path VARBINARY(1024) NOT NULL,
 edge_type_id BIGINT, target_scope VARBINARY(512),target_id VARBINARY(1024) NOT NULL,
 target_rev VARBINARY(255),local_target_id VARCHAR(255),metadata JSON, KEY by_source(source_id), KEY by_target(target_id), KEY by_local(local_target_id), KEY by_kind(edge_type_id)) COLLATE=utf8mb4_bin`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	seen := map[int64]TypeRef{}
	for t, c := range r.types {
		key := graphTypeKey(t)
		if prev, ok := seen[key]; ok && prev != t {
			return errors.New("conflicting graph type keys")
		}
		if len(t.Authority) > 1024 || len(t.Type) > 1024 {
			return errors.New("graph type exceeds index capacity")
		}
		seen[key] = t
		if _, err := tx.ExecContext(ctx, "INSERT INTO bead_types VALUES (?,?,?)", key, nullable(t.Authority), t.Type); err != nil {
			return err
		}
		for a := range c.ancestors {
			// Single inheritance means each parent removes one entry from the closure.
			depth := len(c.ancestors) - len(r.types[a].ancestors)
			if _, err := tx.ExecContext(ctx, "INSERT INTO bead_type_ancestors VALUES (?,?,?)", key, graphTypeKey(a), depth); err != nil {
				return err
			}
		}
	}
	return v.populate(ctx, tx)
}

func (v inventory) populate(ctx context.Context, tx *sql.Tx) error {
	batch := func(prefix, tuple string, width int) func(...any) error {
		var args []any
		return func(row ...any) error {
			args = append(args, row...)
			if len(args) == 0 || len(row) > 0 && len(args) < width*250 {
				return nil
			}
			var q strings.Builder
			q.WriteString(prefix)
			for n := 0; n < len(args); n += width {
				if n != 0 {
					q.WriteByte(',')
				}
				q.WriteString(tuple)
			}
			_, err := tx.ExecContext(ctx, q.String(), args...)
			args = nil
			return err
		}
	}
	id := batch("INSERT INTO bead_identity VALUES ", "(?,?,?)", 3)
	for name, key := range v.ids {
		if len(name) > 1024 || len(key) > 255 {
			return errors.New("identity exceeds temporary index capacity")
		}
		if err := id(key, name, graphTypeKey(v.types[key])); err != nil {
			return err
		}
	}
	if err := id(); err != nil {
		return err
	}
	ref := batch("INSERT INTO bead_refs VALUES ", "(?,?,?,?,?,?,?,?)", 8)
	for _, e := range v.edges {
		if len(e.path) > 1024 || len(e.target) > 1024 || len(e.scope) > 512 || len(e.rev) > 255 {
			return errors.New("reference exceeds temporary index capacity")
		}
		var local any
		if e.scope == "" && e.rev == "" {
			if key := v.ids[e.target]; key != "" {
				local = key
			}
		}
		var edgeType any
		if e.relationship.Type != "" {
			edgeType = graphTypeKey(e.relationship)
		}
		if err := ref(e.owner, e.path, edgeType, nullable(e.scope), e.target, nullable(e.rev), local, nullable(e.payload)); err != nil {
			return err
		}
	}
	return ref()
}

type stamp struct{ branch, root string }
