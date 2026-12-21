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
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

type snapshotStore interface {
	DB() *sql.DB
	GenericServerMode() bool
	OpenGenericReader(context.Context) (*sql.DB, *sql.Conn, error)
	GenericSnapshot(*sql.Tx) storage.Transaction
}

// Each index belongs to one exclusive loopback workspace. No per-user
// visibility, historical reads or write decisions can share this index.
type generation struct {
	store              *sql.DB
	registry           *Registry
	marker, visibility string
	stamp
}

// A prefix is reusable only after every owner and successor in this exact
// generation has validated. Keep no bodies or caller projections here.
type validatedPrefix struct {
	base          TypeRef
	budget, limit int
	ids           []string
}

type readIndex struct {
	prefix          validatedPrefix
	terminals       map[chainStart]terminal
	typeRefs        map[int64]TypeRef
	pool            *sql.DB
	conn            *sql.Conn
	valid           generation
	src             snapshotStore
	builds, patches int
}

func (w *Workspace) SupportsLocalIndex() bool {
	store, ok := w.store.(storage.DoltStorage)
	if !ok {
		return false
	}
	s, ok := storage.UnwrapStore(store).(snapshotStore)
	return ok && s.GenericServerMode()
}

func (w *Workspace) EnableLocalIndex(ctx context.Context) error {
	store, ok := w.store.(storage.DoltStorage)
	if !ok {
		return errors.New("local index requires server storage")
	}
	s, ok := storage.UnwrapStore(store).(snapshotStore)
	if !ok || !s.GenericServerMode() || w.index != nil || w.marker == ownerVersion {
		return fmt.Errorf("local index requires a pinned server workspace and a separate SQL connection (store %T)", storage.UnwrapStore(store))
	}
	w.index = &readIndex{src: s}
	return w.withView(ctx, func(*readView) error { return nil })
}

func (w *Workspace) CloseIndex() {
	w.gate <- struct{}{}
	defer func() { <-w.gate }()
	if w.index != nil {
		w.index.discard()
	}
}

func (i *readIndex) discard() {
	i.valid = generation{}
	i.prefix = validatedPrefix{}
	i.terminals = nil
	i.typeRefs = nil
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

func (i *readIndex) view(ctx context.Context, w *Workspace, change *graphChange, fn func(*readView) error) error {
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
		prior := i.valid
		i.valid = generation{}
		i.prefix = validatedPrefix{}
		i.terminals = make(map[chainStart]terminal)
		i.typeRefs = make(map[int64]TypeRef, len(w.registry.types))
		for t := range w.registry.types {
			i.typeRefs[graphTypeKey(t)] = t
		}
		if change != nil && change.before == prior.stamp && change.after == g.stamp && prior.branch == g.branch && prior.store == g.store && prior.registry == g.registry && prior.marker == g.marker && prior.visibility == g.visibility {
			if err = i.patch(ctx, tx, s, w.registry, change.owner); err != nil {
				return err
			}
			if other := change.owner.other; other != "" {
				if err = i.patch(ctx, tx, s, w.registry, graphOwner{key: other, public: other}); err != nil {
					return err
				}
			}
			i.patches++
		} else {
			v, err := w.registry.inventory(ctx, s)
			if err != nil {
				return err
			}
			if err = v.addNative(ctx, s, w.registry); err != nil {
				return err
			}
			if err = v.load(ctx, tx, w.registry); err != nil {
				return fmt.Errorf("build read index: %w", err)
			}
			i.builds++
		}
	}
	view := &readView{ctx: ctx, registry: w.registry, tx: s, sql: tx, typeRefs: i.typeRefs, terminals: i.terminals}
	// A semantic refusal does not invalidate an otherwise successful build.
	result := fn(view)
	if err = tx.Commit(); err != nil {
		return err
	}
	i.valid = g
	success = true
	return result
}

// Only stored native links are indexed. The parent projection and a dependency
// target are mutually exclusive occurrences of the same authoritative row.
func (v *inventory) addNative(ctx context.Context, tx storage.Transaction, r *Registry) error {
	var keys []string
	for key, t := range v.types {
		if r.native(t) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	reader, ok := tx.(interface {
		GenericDependencies(context.Context, []string) (map[string][]*types.Dependency, error)
	})
	if !ok {
		return errors.New("graph snapshot lacks dependency reader")
	}
	links, err := reader.GenericDependencies(ctx, keys)
	if err != nil {
		return err
	}
	for owner, ds := range links {
		n := 0
		decoded, err := nativeLinks(ds)
		if err != nil {
			return err
		}
		for _, l := range decoded {
			path := "/parent"
			if l.Class.name != "ParentChild" {
				path = fmt.Sprintf("/dependencies/%d/target", n)
				n++
			}
			data, err := json.Marshal(l)
			if err != nil {
				return err
			}
			var fields Object
			if err = json.Unmarshal(data, &fields); err != nil {
				return err
			}
			delete(fields, "target")
			data, err = json.Marshal(fields)
			if err != nil {
				return err
			}
			v.edges = append(v.edges, occurrence{relationship: r.issueRelationship(l.Class), owner: owner, path: path, target: l.Target.ID, payload: string(data)})
		}
	}
	return nil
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
	return v.populate(ctx, tx, false)
}

func (v inventory) populate(ctx context.Context, tx *sql.Tx, delta bool) error {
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
			} else if delta {
				var key string
				err := tx.QueryRowContext(ctx, "SELECT issue_id FROM bead_identity WHERE bdp_id=?", e.target).Scan(&key)
				if err == nil {
					local = key
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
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

type chainStart struct {
	base TypeRef
	id   string
}
type terminal struct {
	id   string
	hops int
}

// currentID only needs the terminal ID. Keep intermediate bodies out of
// the query. Use bounded point reads to avoid recursive temporary-table joins.
func (v *readView) currentID(base TypeRef, id string, budget int) (string, error) {
	if v.sql == nil {
		path, err := v.walk(base, id, "", budget)
		if err != nil {
			return "", err
		}
		return path[len(path)-1].ID, nil
	}
	if !publicPath(id) {
		return "", ErrInvalidValue
	}
	if _, ok := v.registry.types[base]; !ok {
		return "", ErrEndpoint
	}
	// Memoize only fully validated suffixes of this exact generation.
	// The writer uses walk() on its own transaction, never these entries.
	seen := map[string]bool{}
	var path []string
	finish := func(result terminal) string {
		for n := len(path) - 1; n >= 0; n-- {
			result.hops++
			v.terminals[chainStart{base, path[n]}] = result
		}
		return result.id
	}
	for {
		if seen[id] {
			return "", ErrCycle
		}
		if budget < 0 {
			return "", ErrBudget
		}
		if hit, ok := v.terminals[chainStart{base, id}]; ok {
			if hit.hops > budget {
				return "", ErrBudget
			}
			return finish(hit), nil
		}
		seen[id] = true
		var typ int64
		var target, local sql.NullString
		var key string
		err := v.sql.QueryRowContext(v.ctx, "SELECT issue_id,bdp_type_id FROM bead_identity WHERE bdp_id=?", id).Scan(&key, &typ)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrEndpoint
		}
		if err != nil {
			return "", err
		}
		t := v.typeRefs[typ]
		if !v.registry.Is(t, base) {
			return "", ErrEndpoint
		}
		field := v.registry.types[t].fields["supersededBy"]
		if !field.Stored || field.Declaration != "ref<Memory>" {
			return "", ErrEndpoint
		}
		err = v.sql.QueryRowContext(v.ctx, "SELECT target_id,local_target_id FROM bead_refs WHERE source_id=? AND occurrence_path='/supersededBy'", key).Scan(&target, &local)
		if errors.Is(err, sql.ErrNoRows) {
			end := terminal{id: id}
			v.terminals[chainStart{base, id}] = end
			return finish(end), nil
		}
		if err != nil {
			return "", err
		}
		if !target.Valid || !local.Valid || !publicPath(target.String) {
			return "", ErrEndpoint
		}
		path = append(path, id)
		id = target.String
		budget--
	}
}

// Use both directions without duplicating an edge in storage. Exclude
// nonlocal incoming edges even when the public spelling happens to match.
func (v *readView) incident(id string) (map[string]string, []occurrence, error) {
	rows, err := v.sql.QueryContext(v.ctx, `SELECT i.bdp_id,r.source_id,r.occurrence_path,
 COALESCE(r.target_scope,''),r.target_id,COALESCE(r.target_rev,'')
 FROM bead_identity i JOIN bead_refs r ON i.issue_id=r.source_id
 WHERE i.bdp_id=? OR (r.target_scope IS NULL AND r.target_id=? AND r.target_rev IS NULL)`, id, id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ids := map[string]string{}
	var edges []occurrence
	for rows.Next() {
		var name string
		var e occurrence
		if err := rows.Scan(&name, &e.owner, &e.path, &e.scope, &e.target, &e.rev); err != nil {
			return nil, nil, err
		}
		ids[name] = e.owner
		edges = append(edges, e)
	}
	return ids, edges, rows.Err()
}

type rootReader interface {
	GenericRoot(context.Context) (string, string, error)
}
type stamp struct{ branch, root string }

func rootOf(ctx context.Context, reader rootReader) (stamp, error) {
	branch, root, err := reader.GenericRoot(ctx)
	return stamp{branch, root}, err
}

type graphOwner struct {
	public string
	other  string // second native owner of symmetric links
	key    string // required on insert, where there is no former identity
	remove bool
}
type graphChange struct {
	before, after stamp
	owner         graphOwner
}

// Refresh exactly the authoritative owner and any incoming resolutions.
// No publication until the dedicated read transaction succeeds. Temporary
// changes survive a Dolt rollback, so the caller discards on every error.
func (i *readIndex) patch(ctx context.Context, tx *sql.Tx, s storage.Transaction, r *Registry, owner graphOwner) error {
	key := owner.key
	if key == "" {
		if err := tx.QueryRowContext(ctx, "SELECT issue_id FROM bead_identity WHERE bdp_id=?", owner.public).Scan(&key); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM bead_refs WHERE source_id=?", key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM bead_identity WHERE issue_id=?", key); err != nil {
		return err
	}
	if owner.remove {
		_, err := tx.ExecContext(ctx, "UPDATE bead_refs SET local_target_id=NULL WHERE local_target_id=?", key)
		return err
	}
	row, err := s.GetIssue(ctx, key)
	if err != nil {
		return err
	}
	v, err := r.indexRows([]*types.Issue{row})
	if err != nil {
		return err
	}
	if v.ids[owner.public] != key {
		return errors.New("owner identity changed")
	}
	if err = v.addNative(ctx, s, r); err != nil {
		return err
	}
	if err = v.populate(ctx, tx, true); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE bead_refs SET local_target_id=? WHERE target_scope IS NULL AND target_id=? AND target_rev IS NULL AND local_target_id IS NULL", key, owner.public)
	return err
}

// issueGraph joins by the installed Issue ancestor, independent of type
// spelling. Only native links have a payload. A Memory citing an Issue
// never participates in scheduling or dependency counts.
func (v *readView) issueGraph(g *DependencyView) error {
	base := v.registry.issueBase
	rows, err := v.sql.QueryContext(v.ctx, `SELECT i.issue_id FROM bead_identity i
 JOIN bead_type_ancestors a ON a.type_id=i.bdp_type_id
 JOIN bead_types t ON t.type_id=a.ancestor_id
 WHERE t.type_id=? AND t.authority=? AND t.type_path=?`, graphTypeKey(base), base.Authority, base.Type)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		g.order = append(g.order, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	sort.Strings(g.order)
	g.Issues, err = v.registry.loadNativeIssues(v.ctx, v.tx, g.order)
	if err != nil {
		return err
	}
	if authority := v.registry.prefixes["annotation"]; authority != "" {
		typ := TypeRef{Authority: authority, Type: "Annotation"}
		keys, err := v.sql.QueryContext(v.ctx, `SELECT i.issue_id FROM bead_identity i
 JOIN bead_type_ancestors a ON a.type_id=i.bdp_type_id
 JOIN bead_types t ON t.type_id=a.ancestor_id
 WHERE t.type_id=? AND t.authority=? AND t.type_path=?`, graphTypeKey(typ), authority, typ.Type)
		if err != nil {
			return err
		}
		var selected []string
		for keys.Next() {
			var key string
			if e := keys.Scan(&key); e != nil {
				_ = keys.Close()
				return e
			}
			selected = append(selected, key)
		}
		if e := keys.Close(); e != nil {
			return e
		}
		if e := keys.Err(); e != nil {
			return e
		}
		var annotations []*types.Issue
		for _, key := range selected {
			row, e := v.tx.GetIssue(v.ctx, key)
			if e != nil {
				return e
			}
			annotations = append(annotations, row)
		}
		if e := v.registry.projectAnnotations(annotations, g.Issues); e != nil {
			return e
		}
	}
	edges, err := v.sql.QueryContext(v.ctx, "SELECT source_id,target_id,edge_type_id,metadata FROM bead_refs WHERE metadata IS NOT NULL ORDER BY source_id,target_id")
	if err != nil {
		return err
	}
	defer edges.Close()
	for edges.Next() {
		var source, target string
		var typ int64
		var payload []byte
		if err := edges.Scan(&source, &target, &typ, &payload); err != nil {
			return err
		}
		var l Link
		if err := json.Unmarshal(payload, &l); err != nil {
			return err
		}
		if l.Class.name == "" || g.Issues[source].ID == "" || typ != graphTypeKey(v.registry.issueRelationship(l.Class)) {
			return ErrEndpoint
		}
		l.Target = IssueRef{target}
		g.links[source] = append(g.links[source], l)
	}
	return edges.Err()
}
