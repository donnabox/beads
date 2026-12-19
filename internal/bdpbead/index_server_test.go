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
	got, err := w.Current(ctx, memory, page, 100)
	check(err)
	if !slices.Equal(got, []string{id(100), id(100), id(100), id(100), id(103)}) {
		t.Fatal(got)
	}
	inv, err := w.Supersedes(ctx, memory, id(100))
	check(err)
	if len(inv) != 2 || inv[0].ID != id(99) || inv[1].ID != id(101) {
		t.Fatal(inv)
	}
	_, err = w.SupersedeMemory(ctx, memory, "test", id(100), id(102), 100)
	check(err)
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
		if v.scan == nil {
			return errors.New("expected cold scan")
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
}
