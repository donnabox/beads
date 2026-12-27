package bdpbead

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-sql-driver/mysql"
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

func TestAtomicJournal(t *testing.T) {
	testutil.RequireDoltBinary(t)
	ctx := t.Context()
	p := testutil.StartDoltSQLServer(t, t.TempDir())
	dir := t.TempDir()
	if j, err := OpenJournal(ctx, dir, p, false); err == nil {
		j.Close()
		t.Fatal("unmarked")
	}
	j, err := OpenJournal(ctx, dir, p, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if j != nil {
			j.Close()
		}
	}()
	copyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(copyDir, ".rc81-owner"), []byte(j.epoch), 0600); err != nil {
		t.Fatal(err)
	}
	if copied, e := OpenJournal(ctx, copyDir, p, false); e == nil {
		copied.Close()
		t.Fatal("adopted another directory's marker")
	}
	entry := func(id, rev string, n int) Entry {
		state := json.RawMessage(fmt.Sprintf(`{"id":{"id":%q,"rev":%q},"type":"Note","body":{},"provenance":{"principals":[],"inception":"create","committedAt":"2026-01-01T00:00:00Z"}}`, id, rev))
		event := json.RawMessage(fmt.Sprintf(`{"epoch":%q,"ordinal":%d,"kind":"created","subject":{"id":%q,"rev":%q},"representation":%s,"at":"2026-01-01T00:00:00Z","transaction":"tx%d","lastInTransaction":true}`, j.epoch, n, id, rev, state, n))
		return Entry{ID: id, Rev: rev, State: state, Event: event}
	}
	a, b := entry("a", "r1", 1), entry("b", "r2", 2)
	put := func(entries ...Entry) error {
		return j.Apply(ctx, true, func(Cut) ([]Entry, error) { return entries, nil })
	}
	if err = put(a); err != nil {
		t.Fatal(err)
	}
	err = put(b, entry("c", "r1", 3))
	var duplicate *mysql.MySQLError
	if !errors.As(err, &duplicate) || duplicate.Number != 1062 {
		t.Fatalf("expected duplicate revision 1062, got %v", err)
	}
	t.Log("second insert rejected", err)
	j.Close()
	j, err = OpenJournal(ctx, dir, p, false)
	if err != nil {
		t.Fatal(err)
	}
	err = j.Apply(ctx, true, func(c Cut) ([]Entry, error) {
		if c.Ordinal != 1 || len(c.Heads) != 1 || len(c.History) != 1 || string(c.Heads["a"].State) != string(a.State) || string(c.History[0].Event) != string(a.Event) {
			return nil, fmt.Errorf("rollback failure %+v", c)
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = put(b); err != nil {
		t.Fatal(err)
	}
	if err = j.Apply(ctx, true, func(c Cut) ([]Entry, error) {
		if c.Ordinal != 2 || len(c.Heads) != 2 || len(c.History) != 2 || string(c.History[1].Event) != string(b.Event) {
			return nil, fmt.Errorf("bad recovery %+v", c)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	// A warm read must not silently fall back to the durable tables.
	if _, err := j.conn.ExecContext(ctx, "DELETE FROM bead_identity WHERE bdp_id=?", []byte("a")); err != nil {
		t.Fatal(err)
	}
	err = j.Apply(ctx, false, func(Cut) ([]Entry, error) {
		t.Fatal("incomplete index reached plan")
		return nil, nil
	})
	if err == nil || err.Error() != "incomplete index" {
		t.Fatalf("lost index: %v", err)
	}
}

func TestJournalRelativeOwner(t *testing.T) {
	testutil.RequireDoltBinary(t)
	ctx := t.Context()
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	a, b := t.TempDir(), t.TempDir()
	t.Chdir(a)
	j, err := OpenJournal(ctx, ".", port, true)
	if err != nil {
		t.Fatal(err)
	}
	epoch := j.epoch
	j.Close()
	t.Chdir(b)
	if err := os.WriteFile(".rc81-owner", []byte(epoch), 0600); err != nil {
		t.Fatal(err)
	}
	other, err := OpenJournal(ctx, ".", port, false)
	if err == nil {
		other.Close()
		t.Fatal("copied marker admitted from another working directory")
	}
	if err.Error() != "unowned journal" {
		t.Fatal(err)
	}
	t.Chdir(a)
	link := filepath.Join(b, "original")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".", a, link} {
		owner, err := OpenJournal(ctx, path, port, false)
		if err != nil {
			t.Fatal(path, err)
		}
		if owner.epoch != epoch {
			owner.Close()
			t.Fatal("owner changed")
		}
		for _, alias := range []string{".", a, link} {
			other, err := OpenJournal(ctx, alias, port, false)
			if err == nil {
				other.Close()
				owner.Close()
				t.Fatal("second owner", path, alias)
			}
			if !errors.Is(err, workspacegate.ErrBusy) {
				owner.Close()
				t.Fatal(path, alias, err)
			}
		}
		owner.Close()
	}
}

func TestJournalCatalogOwner(t *testing.T) {
	testutil.RequireDoltBinary(t)
	ctx := t.Context()
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	dir := t.TempDir()
	a := fmt.Sprintf("%064x", 10)
	b := fmt.Sprintf("%064x", 11)
	for _, hash := range []string{"", a[:63], a + "0", fmt.Sprintf("%064X", 10)} {
		if j, e := OpenBoundJournal(ctx, dir, port, true, hash); e == nil {
			j.Close()
			t.Fatal("accepted invalid digest", hash)
		}
	}
	j, e := OpenBoundJournal(ctx, dir, port, true, a)
	if e != nil {
		t.Fatal(e)
	}
	epoch := j.epoch
	j.Close()
	if j, e := OpenJournal(ctx, dir, port, false); e == nil {
		j.Close()
		t.Fatal("unbound reopen")
	}
	if j, e := OpenBoundJournal(ctx, dir, port, false, b); e == nil {
		j.Close()
		t.Fatal("changed catalog")
	}
	j, e = OpenBoundJournal(ctx, dir, port, false, a)
	if e != nil {
		t.Fatal(e)
	}
	if j.epoch != epoch {
		t.Fatal("changed epoch")
	}
	if _, e = j.conn.ExecContext(ctx, "DELETE FROM installation"); e != nil {
		t.Fatal(e)
	}
	j.Close()
	if j, e := OpenBoundJournal(ctx, dir, port, false, a); e == nil {
		j.Close()
		t.Fatal("missing binding")
	}
	other := t.TempDir()
	j, e = OpenJournal(ctx, other, port, true)
	if e != nil {
		t.Fatal(e)
	}
	j.Close()
	if j, e := OpenBoundJournal(ctx, other, port, false, a); e == nil {
		j.Close()
		t.Fatal("adopted unbound journal")
	}
}

func TestInstallationTransaction(t *testing.T) {
	testutil.RequireDoltBinary(t)
	ctx := t.Context()
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	dir := t.TempDir()
	digest := fmt.Sprintf("%064x", 10)
	var epoch string
	duplicate := true
	seed := func(token string) []Entry {
		epoch = token
		var rows []Entry
		for i, kind := range []string{"PackageDefinition", "Package"} {
			id := "sys/" + kind
			rev := fmt.Sprintf("%064x", i+1)
			if duplicate {
				rev = fmt.Sprintf("%064x", 1)
			}
			ref := map[string]string{"id": id, "rev": rev}
			state, _ := json.Marshal(map[string]any{"id": ref, "type": kind, "body": map[string]string{}})
			event, _ := json.Marshal(map[string]any{"subject": ref, "epoch": token, "ordinal": i + 1, "kind": "created", "representation": json.RawMessage(state)})
			rows = append(rows, Entry{ID: id, Rev: rev, State: state, Event: event})
		}
		return rows
	}
	j, err := CreateInstalledJournal(ctx, dir, port, digest, seed)
	if j != nil {
		j.Close()
		t.Fatal("published a partial installation")
	}
	var sqlErr *mysql.MySQLError
	if !errors.As(err, &sqlErr) || sqlErr.Number != 1062 {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dir, ".rc81-owner")); !os.IsNotExist(err) {
		t.Fatal("marker published on failure")
	}
	failed := epoch
	duplicate = false
	j, err = CreateInstalledJournal(ctx, dir, port, digest, seed)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if !epochName.MatchString(failed) {
		t.Fatal("bad epoch")
	}
	for _, table := range []string{"scope_log", "installation", "resource_log", "resource_heads"} {
		var n int
		if err = j.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM rc811_"+failed+"."+table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d %v", table, n, err)
		}
	}
	j.Close()
	reopened, err := OpenBoundJournal(ctx, dir, port, false, digest)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err = reopened.Apply(ctx, true, func(c Cut) ([]Entry, error) {
		if c.Epoch != epoch || c.Ordinal != 2 || len(c.Heads) != 2 || len(c.History) != 2 {
			t.Fatal("incomplete installation")
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMixedFeed(t *testing.T) {
	event := func(n int, kind, fields string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"kind":%q,"at":"2026-12-26T01:02:03Z","epoch":"e","ordinal":%d,"callId":"c","cause":"root",%s}`, kind, n, fields))
	}
	enter := event(1, "call-enter", `"operation":{"id":"op"},"outputFormat":"json"`)
	leave := func(n int) json.RawMessage {
		return event(n, "call-leave", `"outcome":{"kind":"fault","problem":{}},"outputFormat":"json"`)
	}
	rows := []Entry{
		{ID: "a", Rev: "r1", Event: event(2, "created", `"transaction":"tx","lastInTransaction":false,"subject":{"id":"a","rev":"r1"}`)},
		{ID: "b", Rev: "r2", Event: event(3, "created", `"transaction":"tx","lastInTransaction":true,"subject":{"id":"b","rev":"r2"}`)},
	}
	slots := []feedSlot{{seq: 1, frame: enter}, {seq: 2, revision: "r1"}, {seq: 3, revision: "r2"}, {seq: 4, frame: leave(4)}}
	full, err := validateFeed("e", 4, slots, rows, true)
	if err != nil || len(full) != 4 || string(full[2]) != string(rows[1].Event) {
		t.Fatal(err)
	}
	if _, err = validateFeed("e", 2, []feedSlot{slots[0], {seq: 2, frame: leave(2)}}, nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err = validateFeed("e", 3, slots[:3], rows, false); err != nil {
		t.Fatal(err)
	}
	reject := func(in []feedSlot, entries []Entry) {
		t.Helper()
		if _, err := validateFeed("e", int64(len(in)), in, entries, true); !errors.Is(err, errFeed) {
			t.Fatal("accepted inconsistent feed")
		}
	}
	reject(slots[:3], rows)
	reject(slots[1:], rows)
	reject(slots, rows[:1])
	reject(slots, []Entry{rows[1], rows[0]})
	reject(slots[:2], rows[:1])
	for _, bad := range []feedSlot{
		{seq: 4}, {seq: 4, frame: leave(3)}, {seq: 4, revision: "r2", frame: leave(4)},
		{seq: 4, frame: event(4, "call-leave", `"outputFormat":"json"`)},
		{seq: 4, frame: event(4, "call-enter", `"operation":{"id":"op"},"outputFormat":"json"`)},
	} {
		reject(append(slots[:3:3], bad), rows)
	}
	for _, k := range []string{"epoch", "cause", "transaction", "callId", "subject", "lastInTransaction"} {
		var doc map[string]any
		if err := json.Unmarshal(rows[1].Event, &doc); err != nil {
			t.Fatal(err)
		}
		doc[k] = "wrong"
		altered := append([]Entry(nil), rows...)
		altered[1].Event, _ = json.Marshal(doc)
		reject(slots, altered)
	}
}

func TestTracedJournal(t *testing.T) {
	testutil.RequireDoltBinary(t)
	ctx := t.Context()
	dir, port := t.TempDir(), testutil.StartDoltSQLServer(t, t.TempDir())
	digest := fmt.Sprintf("%064x", 12)
	entry := func(epoch, id, rev string, n int, last bool, tx, call string) Entry {
		ref := map[string]string{"id": id, "rev": rev}
		state, _ := json.Marshal(map[string]any{"id": ref, "type": "Note", "body": map[string]string{}})
		evt := map[string]any{"epoch": epoch, "ordinal": n, "at": "2026-01-01T00:00:00Z", "kind": "created", "transaction": tx, "lastInTransaction": last, "subject": ref, "representation": json.RawMessage(state)}
		if call != "" {
			evt["callId"] = call
			evt["cause"] = "work"
		}
		event, _ := json.Marshal(evt)
		return Entry{ID: id, Rev: rev, State: state, Event: event}
	}
	seed := func(epoch string) []Entry { return []Entry{entry(epoch, "seed", "r1", 1, true, "install", "")} }
	j, err := OpenTracedJournal(ctx, dir, port, digest, seed)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if j != nil {
			j.Close()
		}
	}()
	frame := func(id string, enter bool) error {
		return j.AppendFrame(ctx, func(epoch string, n int64) json.RawMessage {
			f := map[string]any{"epoch": epoch, "ordinal": n, "at": "2026-01-01T00:00:01Z", "cause": "work", "callId": id}
			if enter {
				f["kind"] = "call-enter"
				f["operation"] = map[string]string{"id": "operation"}
				f["outputFormat"] = "markdown"
			} else {
				f["kind"] = "call-leave"
				f["outcome"] = map[string]any{"kind": "fault", "problem": map[string]string{"code": "revision-mismatch"}}
				f["outputFormat"] = "json"
			}
			raw, _ := json.Marshal(f)
			return raw
		})
	}
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(pos, records int) {
		t.Helper()
		require(j.Apply(ctx, true, func(c Cut) ([]Entry, error) {
			if c.Ordinal != int64(pos) || len(c.Feed) != pos || len(c.History) != records || len(c.Heads) != records {
				t.Fatalf("cut %d %d %d %d", c.Ordinal, len(c.Feed), len(c.History), len(c.Heads))
			}
			return nil, nil
		}))
	}
	check(1, 1)
	if !errors.Is(frame("a", false), errFeed) {
		t.Fatal("orphan settlement")
	}
	check(1, 1)
	require(frame("a", true))
	// This single-dispatch profile cannot interleave work from another
	// call or lose the correlation on a resource-only commit.
	if !errors.Is(frame("nested", true), errFeed) {
		t.Error("concurrent call accepted")
	}
	for _, caller := range []string{"", "nested"} {
		e := j.Apply(ctx, true, func(c Cut) ([]Entry, error) {
			return []Entry{entry(c.Epoch, "bad", "r9", int(c.Ordinal+1), true, "other", caller)}, nil
		})
		if !errors.Is(e, errFeed) {
			t.Errorf("accepted uncorrelated write %q", caller)
		}
	}
	check(2, 1)
	commit := func(pin string) error {
		return j.Apply(ctx, true, func(c Cut) ([]Entry, error) {
			return []Entry{entry(c.Epoch, "x", "r2", 3, false, "batch", "a"), entry(c.Epoch, "y", pin, 4, true, "batch", "a")}, nil
		})
	}
	var dup *mysql.MySQLError
	if err := commit("r1"); !errors.As(err, &dup) || dup.Number != 1062 {
		t.Fatal(err)
	}
	check(2, 1)
	require(commit("r3"))
	check(4, 3)
	if !errors.Is(frame("wrong", false), errFeed) {
		t.Fatal("mismatched leave")
	}
	check(4, 3)
	require(frame("a", false))
	require(frame("b", true))
	require(frame("b", false))
	check(7, 3)
	j.Close()
	if other, e := OpenBoundJournal(ctx, dir, port, false, digest); e == nil {
		other.Close()
		t.Fatal("opened untraced")
	}
	j, err = OpenTracedJournal(ctx, dir, port, digest, nil)
	require(err)
	check(7, 3)
	// Refuse a valid revision pointer at the wrong ordinal. Restore
	// the test fixture before exercising a separate interrupted writer.
	_, err = j.conn.ExecContext(ctx, "UPDATE mixed_feed SET revision='r3' WHERE seq=3")
	require(err)
	if e := j.Apply(ctx, false, func(Cut) ([]Entry, error) { t.Fatal("planned on corrupt feed"); return nil, nil }); !errors.Is(e, errFeed) {
		t.Fatal(e)
	}
	_, err = j.conn.ExecContext(ctx, "UPDATE mixed_feed SET revision='r2' WHERE seq=3")
	require(err)
	check(7, 3)
	require(frame("interrupted", true))
	j.Close()
	j, err = OpenTracedJournal(ctx, dir, port, digest, nil)
	if !errors.Is(err, errFeed) {
		t.Fatal("unsettled reopen", err)
	}
}
