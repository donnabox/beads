package bdpbead

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/workspacegate"
)

func TestGenericIndexServer(t *testing.T) {
	testutil.RequireDoltBinary(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	dir := t.TempDir()
	cfg := dolt.Config{Path: filepath.Join(dir, "dolt"), BeadsDir: dir, Database: "index_test", ServerMode: true, ServerHost: "127.0.0.1", ServerPort: port, ServerUser: "root", CreateIfMissing: true, MaxOpenConns: 3}
	db, err := dolt.New(ctx, &cfg)
	check(err)
	defer db.Close()
	check(db.SetConfig(ctx, "issue_prefix", "bd"))
	check(db.SetConfig(ctx, "types.custom", `["bdp"]`))
	check(db.SetConfig(ctx, OwnerKey, "generic-v1:fixture"))
	node := TypeRef{"urn:test:node", "Node"}
	reg, err := Compile([]Definition{{TypeRef: node, Closure: "v1", Fields: []Field{{Name: "peer", Stored: true, Declaration: "ref<Node>"}}, Validate: func(o Object) error { return nil }}})
	check(err)
	for i := 0; i < 5; i++ {
		key := fmt.Sprintf("bd-%03d", i)
		data := fmt.Sprintf(`{"$bdp":{"id":"nodes/%d","authority":"urn:test:node","type":"Node","v":1,"titleState":"missing","bodyState":"missing","properties":{"peer":{"id":"nodes/0"}}}}`, i)
		_, err = db.DB().ExecContext(ctx, "INSERT INTO issues(id,title,description,issue_type,status,priority,created_at,updated_at,metadata,design,acceptance_criteria,notes) VALUES (?,?,'','bdp','open',2,now(),now(),?,'','','')", key, key, data)
		check(err)
	}
	if _, err := OpenReader(ctx, db, reg, "fixture"); err == nil {
		t.Fatal("accepted writable store")
	}
	check(db.Close())
	cfg.ReadOnly = true
	cfg.CreateIfMissing = false
	db, err = dolt.New(ctx, &cfg)
	check(err)
	defer db.Close()
	root := func() string {
		var rev string
		check(db.DB().QueryRowContext(ctx, "SELECT DOLT_HASHOF_DB()").Scan(&rev))
		return rev
	}
	before := root()
	if _, err := OpenReader(ctx, db, reg, "wrong"); err == nil {
		t.Fatal("accepted mismatched ownership")
	}
	w, err := OpenReader(ctx, db, reg, "fixture")
	check(err)
	defer w.Close()
	if _, err := OpenReader(ctx, db, reg, "fixture"); err == nil {
		t.Fatal("second owner admitted")
	}
	gate, err := workspacegate.ForWorkspace(dir)
	check(err)
	if h, err := gate.Acquire(ctx, workspacegate.Shared, workspacegate.Options{}); err == nil {
		_ = h.Release()
		t.Fatal("shared workspace admitted")
	}
	row, err := w.Read(ctx, "nodes/1")
	check(err)
	var peer struct{ ID string }
	check(json.Unmarshal(row.Body["peer"], &peer))
	if peer.ID != "nodes/0" {
		t.Fatal(row)
	}
	check(w.withView(ctx, func(v *readView) error {
		var count int
		err := v.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM bead_refs r JOIN bead_identity i ON i.issue_id=r.source_id JOIN bead_type_ancestors a ON a.type_id=i.bdp_type_id JOIN bead_types t ON t.type_id=a.ancestor_id WHERE t.type_path='Node' AND r.local_target_id='bd-000'`).Scan(&count)
		if err == nil && count != 5 {
			t.Fatalf("incorrect graph %d", count)
		}
		return err
	}))
	page := func() ([]Bead, error) {
		return w.List(ctx, "nodes/0", 1, func(b Bead) bool { return b.ID == "nodes/4" })
	}
	rows, err := page()
	check(err)
	if len(rows) != 1 || rows[0].ID != "nodes/4" || w.index.builds != 1 {
		t.Fatal(rows)
	}
	check(w.index.conn.Close())
	if _, err := page(); err == nil || w.index.conn != nil {
		t.Fatal("lost session silently succeeded")
	}
	_, err = w.Read(ctx, "nodes/1")
	check(err)
	if w.index.builds != 2 {
		t.Fatal("missing reconnect rebuild")
	}
	results := make(chan error, 8)
	for range 4 {
		go func() { _, e := page(); results <- e }()
		go func() { _, e := w.Read(ctx, "nodes/1"); results <- e }()
	}
	for range 8 {
		check(<-results)
	}
	w.Close()
	if root() != before {
		t.Fatal("reader changed persistent state")
	}
	h, err := gate.Acquire(ctx, workspacegate.Shared, workspacegate.Options{})
	check(err)
	check(h.Release())
	if _, err := page(); err == nil {
		t.Fatal("closed index permitted list")
	}
	if _, err := w.Read(ctx, "nodes/1"); err == nil {
		t.Fatal("closed index permitted show")
	}
}
