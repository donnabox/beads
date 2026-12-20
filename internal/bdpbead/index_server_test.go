package bdpbead

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/testutil"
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
	db, err := dolt.New(ctx, &dolt.Config{Path: filepath.Join(dir, "dolt"), BeadsDir: dir, Database: "index_test", ServerMode: true, ServerHost: "127.0.0.1", ServerPort: port, ServerUser: "root", CreateIfMissing: true, MaxOpenConns: 3})
	check(err)
	defer db.Close()
	check(db.SetConfig(ctx, "issue_prefix", "bd"))
	defs := definitions()
	defs[0].Fields = append(defs[0].Fields, Field{Name: "supersededBy", Stored: true, Declaration: "ref<Memory>"})
	r, err := Compile(defs)
	check(err)
	w, err := OpenPinned(ctx, db, r, true, "fixture")
	check(err)
	count := 105
	if os.Getenv("BDP_INDEX_SCALE") == "10000" {
		count = 10000
	}
	id := func(i int) string { return fmt.Sprintf("memory/%06d", i) }
	for start := 0; start < count; start += 200 {
		var args []any
		var tuples []string
		for j := start; j < min(start+200, count); j++ {
			body := Object{"heading": json.RawMessage(`"Title"`), "text": json.RawMessage(`"Body"`)}
			if j < 100 || j == 101 {
				to := min(j+1, 100)
				body["supersededBy"] = json.RawMessage(fmt.Sprintf(`{"id":%q}`, id(to)))
			}
			row, err := r.Encode(fmt.Sprintf("bd-%06d", j), Bead{id(j), memory, body, nil})
			check(err)
			tuples = append(tuples, "(?,?,?,'bdp','open',2,now(),now(),?,'','','')")
			args = append(args, row.ID, row.Title, row.Description, string(row.Metadata))
		}
		//nolint:gosec // only fixed placeholder tuples are repeated
		_, err = db.DB().ExecContext(ctx, "INSERT INTO issues(id,title,description,issue_type,status,priority,created_at,updated_at,metadata,design,acceptance_criteria,notes) VALUES "+strings.Join(tuples, ","), args...)
		check(err)
	}
	page := []string{id(99), id(90), id(0), id(101), id(103)}
	want, err := w.Current(ctx, memory, page, 100)
	check(err)
	check(w.EnableLocalIndex(ctx))
	defer w.CloseIndex()
	if w.index.builds != 1 {
		t.Fatal("startup build missing")
	}
	for range 2 {
		got, err := w.Current(ctx, memory, page, 100)
		check(err)
		if !slices.Equal(got, want) || !slices.Equal(got, []string{id(100), id(100), id(100), id(100), id(103)}) {
			t.Fatal(got)
		}
		check(w.withView(ctx, func(v *readView) error {
			var n int
			if err := v.sql.QueryRowContext(ctx, "SELECT COUNT(*) FROM bead_identity i JOIN bead_type_ancestors a ON a.type_id=i.bdp_type_id").Scan(&n); err != nil {
				return err
			}
			if n != count*2 {
				return fmt.Errorf("identity closure join returned %d, expected %d", n, count*2)
			}
			// Exercise all four tables after reads, including a non-prefix ancestor.
			if err := v.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM bead_refs r
 JOIN bead_identity i ON i.issue_id=r.source_id
 JOIN bead_type_ancestors a ON i.bdp_type_id=a.type_id
 JOIN bead_types t ON a.ancestor_id=t.type_id
 WHERE t.authority=? AND t.type_path=? AND a.depth=1 AND r.target_id=?`, card.Authority, card.Type, id(100)).Scan(&n); err != nil {
				return err
			}
			if n != 2 {
				return fmt.Errorf("typed inverse join returned %d rows", n)
			}
			return nil
		}))
	}
	pageCurrent := func(want string) {
		t.Helper()
		rows, err := w.ListCurrent(ctx, memory, 256, 2)
		check(err)
		if len(rows) != 2 || rows[0].ID != id(0) || rows[1].ID != id(1) || string(rows[0].Body["current"]) != `{"id":"`+want+`"}` {
			t.Fatalf("wrong prefix %v", rows)
		}
		rows[0].Body["current"] = nil
	}
	pageCurrent(id(100))
	pageCurrent(id(100))
	if partial, err := w.ListCurrent(ctx, memory, 1, 1); !errors.Is(err, ErrBudget) || partial != nil {
		t.Fatal("changed budget", partial, err)
	}
	inv, err := w.Supersedes(ctx, memory, id(100))
	check(err)
	if len(inv) != 2 || inv[0].ID != id(99) || inv[1].ID != id(101) {
		t.Fatal(inv)
	}
	_, err = w.SupersedeMemory(ctx, memory, "test", id(100), id(102), 100)
	check(err)
	pageCurrent(id(102))
	pageCurrent(id(102))
	if w.index.builds != 1 || w.index.patches != 1 {
		t.Fatalf("wanted incremental update, builds %d patches %d valid %v", w.index.builds, w.index.patches, w.index.valid.root)
	}
	current, err := w.Current(ctx, memory, []string{id(99)}, 2)
	check(err)
	if !slices.Equal(current, []string{id(102)}) {
		t.Fatal("stale terminal", current)
	}
	var stored string
	check(db.DB().QueryRowContext(ctx, `SELECT JSON_UNQUOTE(JSON_EXTRACT(metadata, '$."$bdp".properties.supersededBy.id')) FROM issues WHERE id='bd-000100'`).Scan(&stored))
	if stored != id(102) {
		t.Fatal(stored)
	}
	if partial, err := w.Current(ctx, memory, []string{id(99)}, 1); !errors.Is(err, ErrBudget) || partial != nil {
		t.Fatal(partial, err)
	}
	change := func(title string) error {
		_, err := db.DB().ExecContext(ctx, "UPDATE issues SET title=? WHERE id='bd-000099'", title)
		return err
	}
	check(w.withView(ctx, func(v *readView) error {
		if v.sql == nil {
			return errors.New("expected SQL view")
		}
		if err := change("outside"); err != nil {
			return err
		}
		row, err := v.read(id(99))
		if err != nil {
			return err
		}
		if string(row.Body["heading"]) != `"Title"` {
			return errors.New("hydration escaped snapshot")
		}
		return nil
	}))
	row, err := w.Read(ctx, id(99), "")
	check(err)
	if string(row.Body["heading"]) != `"outside"` {
		t.Fatal("missed external edit")
	}
	rows, err := w.Snapshot(ctx)
	check(err)
	check(w.ProjectCurrent(rows, memory, 101))
	for _, b := range rows {
		if b.ID == id(0) && string(b.Body["current"]) != `{"id":"memory/000102"}` {
			t.Fatal(b)
		}
	}
	if w.index.builds != 2 {
		t.Fatalf("expected one rebuild after external edit, got %d builds", w.index.builds)
	}
	// A stale writer must neither publish new links nor leave a partial view.
	_, err = w.SupersedeMemory(ctx, memory, "test", id(102), id(99), 100)
	if !errors.Is(err, ErrCycle) || w.index.conn != nil {
		t.Fatalf("rollback did not invalidate index: %v", err)
	}
	after, err := w.Current(ctx, memory, []string{id(99)}, 2)
	check(err)
	if !slices.Equal(after, []string{id(102)}) || w.index.builds != 3 {
		t.Fatal("lost committed successor", after)
	}
	check(w.index.conn.Close())
	if _, err = w.Read(ctx, id(99), ""); err == nil || w.index.conn != nil {
		t.Fatal("connection loss left a published generation")
	}
	_, err = w.Read(ctx, id(99), "")
	check(err)
	if w.index.builds != 4 {
		t.Fatal("missing reconnect rebuild")
	}
	var absent int
	check(db.DB().QueryRowContext(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name IN ('bead_refs','bead_identity','bead_types','bead_type_ancestors')").Scan(&absent))
	if absent != 0 {
		t.Fatal("temporary tables leaked")
	}

	// Both writers see legitimate endpoints. Exactly one may close the
	// gap, and the losing transaction must leave no inverse occurrence.
	result := make(chan error, 2)
	for _, pair := range [][2]int{{103, 104}, {104, 103}} {
		go func() { _, err := w.SupersedeMemory(ctx, memory, "test", id(pair[0]), id(pair[1]), 2); result <- err }()
	}
	first, second := <-result, <-result
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrCycle) {
		t.Fatalf("opposing writes: %v and %v", first, second)
	}
	ends, err := w.Current(ctx, memory, []string{id(103), id(104)}, 1)
	check(err)
	if ends[0] != ends[1] {
		t.Fatal("inconsistent committed graph", ends)
	}
	owners, err := w.Supersedes(ctx, memory, ends[0])
	check(err)
	if len(owners) != 1 || owners[0].ID == ends[0] {
		t.Fatal("invalid reverse occurrence", owners)
	}

	// Off-page corruption must fail even after validating a smaller prefix.
	pageCurrent(id(102))
	_, err = db.DB().ExecContext(ctx, `UPDATE issues SET metadata=JSON_SET(metadata, '$."$bdp".properties.supersededBy',JSON_OBJECT('id','memory/missing')) WHERE id='bd-000101'`)
	check(err)
	if partial, err := w.ListCurrent(ctx, memory, 256, 1); err == nil || partial != nil {
		t.Fatal("off-page corruption escaped validation", partial, err)
	}
}
