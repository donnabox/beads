package bdpbead

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/steveyegge/beads/internal/workspacegate"
)

// Journal is confined to a fresh, adapter-owned database. It never opens a
// native workspace. The pinned session owns the disposable graph projection.
type Journal struct {
	db        *sql.DB
	conn      *sql.Conn
	hold      *workspacegate.Handle
	gate      chan struct{}
	epoch     string
	indexed   bool
	traced    bool
	liveCount int
}

// Entry contains one immutable resource revision and its matching change event.
type Entry struct {
	ID, Rev              string
	State, Event, Source json.RawMessage
}

// Cut is the current visible state and optionally its ordered revision history.
type Cut struct {
	Epoch   string
	Ordinal int64
	Heads   map[string]Entry
	History []Entry
	Feed    []json.RawMessage
}

var journalName = regexp.MustCompile("^rc81(1t?)?_[A-Z2-7]{26}$")
var epochName = regexp.MustCompile("^[A-Z2-7]{26}$")

// OpenJournal requires a dedicated loopback Dolt server and an exclusive
// workspace. Creation is explicit. Reopening verifies epoch and owner path.
func OpenJournal(ctx context.Context, dir string, port int, create bool) (*Journal, error) {
	return openJournal(ctx, dir, port, create, "", nil, false)
}

var installationHash = regexp.MustCompile("^[a-f0-9]{64}$")

// OpenBoundJournal isolates catalog-bound scopes from earlier disposable
// scopes. The caller verifies the catalog before opening or creating a store.
func OpenBoundJournal(ctx context.Context, dir string, port int, create bool, digest string) (*Journal, error) {
	if !installationHash.MatchString(digest) {
		return nil, errors.New("expected lowercase installation SHA-256")
	}
	return openJournal(ctx, dir, port, create, digest, nil, false)
}

// CreateInstalledJournal commits a verified operator snapshot with its
// binding. The callback receives the new epoch to stamp the first events.
// It must never consume transfer data.
func CreateInstalledJournal(ctx context.Context, dir string, port int, digest string, seed func(string) []Entry) (*Journal, error) {
	if seed == nil || !installationHash.MatchString(digest) {
		return nil, errors.New("missing installation or invalid digest")
	}
	return openJournal(ctx, dir, port, true, digest, seed, false)
}

// OpenTracedJournal uses a separate database family. Supply a verified
// seed only for initialization. Never admit an unbound or ordinary database.
func OpenTracedJournal(ctx context.Context, dir string, port int, digest string, seed func(string) []Entry) (*Journal, error) {
	if !installationHash.MatchString(digest) {
		return nil, errors.New("invalid installation digest")
	}
	return openJournal(ctx, dir, port, seed != nil, digest, seed, true)
}

func openJournal(ctx context.Context, dir string, port int, create bool, digest string, seed func(string) []Entry, traced bool) (*Journal, error) {
	if port < 1 || port > 65535 {
		return nil, errors.New("invalid Dolt port")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	marker := filepath.Join(dir, ".rc81-owner")
	if _, e := os.Lstat(filepath.Join(dir, ".beads")); !os.IsNotExist(e) {
		return nil, errors.New("native workspace forbidden")
	}
	if create {
		files, e := os.ReadDir(dir)
		if e != nil || len(files) != 0 {
			return nil, errors.New("expected empty workspace")
		}
	}
	g, err := workspacegate.ForWorkspace(dir)
	if err != nil {
		return nil, err
	}
	h, err := g.Acquire(ctx, workspacegate.Exclusive, workspacegate.Options{})
	if err != nil {
		return nil, err
	}
	j := &Journal{traced: traced, hold: h, gate: make(chan struct{}, 1)}
	ok := false
	defer func() {
		if !ok {
			j.Close()
		}
	}()
	if create {
		j.epoch = rand.Text()
	} else {
		info, e := os.Lstat(marker)
		if e != nil || !info.Mode().IsRegular() {
			return nil, errors.New("invalid workspace marker")
		}
		raw, e := os.ReadFile(marker)
		if e != nil || !epochName.Match(raw) {
			return nil, errors.New("missing workspace marker")
		}
		j.epoch = string(raw)
	}
	cfg := mysql.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = fmt.Sprintf("127.0.0.1:%d", port)
	cfg.User = "root"
	cfg.Timeout = 4 * time.Second
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	j.db = sql.OpenDB(connector)
	j.conn, err = j.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	name := "rc81_" + j.epoch
	// An unbound opener must never be able to bypass the digest check.
	if digest != "" {
		name = "rc811_" + j.epoch
		if traced {
			name = "rc811t_" + j.epoch
		}
	}
	if create {
		// Never initialize a database alongside an existing native store.
		dbs, e := j.conn.QueryContext(ctx, "SHOW DATABASES")
		if e != nil {
			return nil, e
		}
		defer dbs.Close()
		for dbs.Next() {
			var db string
			if e = dbs.Scan(&db); e != nil {
				return nil, e
			}
			if db != "mysql" && db != "information_schema" && !journalName.MatchString(db) {
				return nil, errors.New("expected dedicated disposable Dolt server")
			}
		}
		if e = dbs.Err(); e != nil {
			return nil, e
		}
		// Only a generated identifier can reach DDL. Never adopt an existing DB.
		if _, err = j.conn.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
			return nil, err
		}
	}
	if _, err = j.conn.ExecContext(ctx, "USE "+name); err != nil {
		return nil, err
	}
	if create {
		for _, stmt := range []string{
			"CREATE TABLE scope_log (epoch varchar(64) PRIMARY KEY, position_id bigint NOT NULL, owner_path text NOT NULL)",
			"CREATE TABLE resource_heads (rid varbinary(1024) PRIMARY KEY, revision varchar(64) NOT NULL)",
			"CREATE TABLE resource_log (seq bigint PRIMARY KEY, rid varbinary(1024) NOT NULL, revision varchar(64) NOT NULL UNIQUE, state_bytes longblob NOT NULL, event_bytes longblob NOT NULL, source_record longblob)"} {
			if _, err = j.conn.ExecContext(ctx, stmt); err != nil {
				return nil, err
			}
		}
		if digest != "" {
			if traced {
				if _, err = j.conn.ExecContext(ctx, "CREATE TABLE mixed_feed (seq bigint PRIMARY KEY, revision varbinary(64), frame_bytes longblob)"); err != nil {
					return nil, err
				}
			}
			if _, err = j.conn.ExecContext(ctx, "CREATE TABLE installation (epoch varchar(64) PRIMARY KEY, catalog_sha256 char(64) NOT NULL)"); err != nil {
				return nil, err
			}
		}
		// Dolt DDL precedes the transaction. An interrupted setup can leave
		// an empty database but cannot publish a partial installation.
		tx, e := j.conn.BeginTx(ctx, nil)
		if e != nil {
			return nil, e
		}
		defer func() { _ = tx.Rollback() }()
		if _, err = tx.ExecContext(ctx, "INSERT INTO scope_log VALUES (?,0,?)", j.epoch, dir); err != nil {
			return nil, err
		}
		if digest != "" {
			if _, err = tx.ExecContext(ctx, "INSERT INTO installation VALUES (?,?)", j.epoch, digest); err != nil {
				return nil, err
			}
		}
		if seed != nil {
			changes := seed(j.epoch)
			if len(changes) == 0 {
				return nil, errors.New("empty installation")
			}
			if err = j.appendEntries(ctx, tx, 0, changes); err != nil {
				return nil, err
			}
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		if err = os.WriteFile(marker, []byte(j.epoch), 0600); err != nil {
			return nil, err
		}
	}
	var owner string
	if err = j.conn.QueryRowContext(ctx, "SELECT owner_path FROM scope_log WHERE epoch=?", j.epoch).Scan(&owner); err != nil || owner != dir {
		return nil, errors.New("unowned journal")
	}
	if digest != "" {
		var stored string
		if err = j.conn.QueryRowContext(ctx, "SELECT catalog_sha256 FROM installation WHERE epoch=?", j.epoch).Scan(&stored); err != nil || stored != digest {
			return nil, errors.New("journal installation mismatch")
		}
	}
	if traced && !create {
		if err = j.apply(ctx, true, func(Cut) ([]Entry, error) { return nil, nil }, nil, true); err != nil {
			return nil, err
		}
	}
	ok = true
	return j, nil
}

// Close releases the pinned connection and exclusive workspace lease.
func (j *Journal) Close() {
	if j.conn != nil {
		_ = j.conn.Close()
	}
	if j.db != nil {
		_ = j.db.Close()
	}
	_ = j.hold.Release()
}

// Rebuild only from committed heads. A lost or corrupt index fails the read.
func (j *Journal) rebuild(ctx context.Context) error {
	tx, err := j.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT l.rid,l.state_bytes FROM resource_heads h JOIN resource_log l ON h.revision=l.revision AND h.rid=l.rid")
	if err != nil {
		return err
	}
	defer rows.Close()
	v := inventory{ids: map[string]string{}, types: map[string]TypeRef{}}
	r := &Registry{types: map[TypeRef]compiled{}}
	for rows.Next() {
		var id string
		var raw []byte
		var rep struct {
			TypeRef
			Retired bool
		}
		if err = rows.Scan(&id, &raw); err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &rep); err != nil {
			return err
		}
		if rep.Retired {
			continue
		}
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
		v.ids[id] = key
		v.types[key] = rep.TypeRef
		r.types[rep.TypeRef] = compiled{ancestors: map[TypeRef]bool{rep.TypeRef: true}}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = v.load(ctx, tx, r); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	j.liveCount = len(v.ids)
	j.indexed = true
	return nil
}

// Apply serializes guard evaluation, immutable records and publication. A
// callback returning no entries never advances the durable position.
func (j *Journal) Apply(ctx context.Context, history bool, plan func(Cut) ([]Entry, error)) error {
	return j.apply(ctx, history, plan, nil, false)
}

// AppendFrame commits one admitted, schema-checked frame using the same
// sequence and writer gate as resource changes. The encoder gets the next
// ordinal under the gate and may not initiate another journal operation.
func (j *Journal) AppendFrame(ctx context.Context, encode func(string, int64) json.RawMessage) error {
	if !j.traced || encode == nil {
		return errFeed
	}
	return j.apply(ctx, true, nil, encode, false)
}

func (j *Journal) apply(ctx context.Context, history bool, plan func(Cut) ([]Entry, error), frame func(string, int64) json.RawMessage, reopening bool) error {
	select {
	case j.gate <- struct{}{}:
		defer func() { <-j.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if !j.indexed {
		if err := j.rebuild(ctx); err != nil {
			return err
		}
	}
	tx, err := j.conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cut := Cut{Epoch: j.epoch, Heads: map[string]Entry{}}
	if err = tx.QueryRowContext(ctx, "SELECT position_id FROM scope_log WHERE epoch=?", j.epoch).Scan(&cut.Ordinal); err != nil {
		return err
	}
	read := func(q string, live bool) error {
		rows, e := tx.QueryContext(ctx, q)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var a Entry
			var body, event []byte
			if e = rows.Scan(&a.ID, &a.Rev, &body, &event); e != nil {
				return e
			}
			a.State = body
			a.Event = event
			if live {
				cut.Heads[a.ID] = a
			} else {
				cut.History = append(cut.History, a)
			}
		}
		return rows.Err()
	}
	if err = read("SELECT l.rid,l.revision,l.state_bytes,l.event_bytes FROM bead_identity i JOIN resource_heads h ON h.rid=i.bdp_id JOIN resource_log l ON l.revision=h.revision AND l.rid=h.rid", true); err != nil {
		return err
	}
	if len(cut.Heads) != j.liveCount {
		return errors.New("incomplete index")
	}
	if history || j.traced {
		var indexed int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM resource_heads").Scan(&indexed); err != nil {
			return err
		}
		if err = read("SELECT rid,revision,state_bytes,event_bytes FROM resource_log ORDER BY seq", false); err != nil {
			return err
		}
		latest := map[string]string{}
		for _, e := range cut.History {
			latest[e.ID] = e.Rev
		}
		if len(latest) != indexed {
			return errors.New("incomplete heads")
		}
		for id, e := range cut.Heads {
			if latest[id] != e.Rev {
				return errors.New("stale head")
			}
		}
		if j.traced {
			if cut.Feed, err = j.readFeed(ctx, tx, cut.Ordinal, reopening); err != nil {
				return err
			}
		} else if int64(len(cut.History)) != cut.Ordinal {
			return errors.New("incomplete journal")
		}
	}
	if frame != nil {
		raw := frame(j.epoch, cut.Ordinal+1)
		if len(raw) == 0 {
			return errFeed
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO mixed_feed VALUES (?,NULL,?)", cut.Ordinal+1, []byte(raw)); err != nil {
			return err
		}
		if _, err = j.readFeed(ctx, tx, cut.Ordinal+1, false); err != nil {
			return err
		}
		if err = j.advance(ctx, tx, cut.Ordinal, 1); err != nil {
			return err
		}
		return tx.Commit()
	}
	changes, err := plan(cut)
	if err != nil || len(changes) == 0 {
		return err
	}
	if err = j.appendEntries(ctx, tx, cut.Ordinal, changes); err != nil {
		return err
	}
	j.indexed = false
	return tx.Commit()
}

func (j *Journal) appendEntries(ctx context.Context, tx *sql.Tx, ordinal int64, changes []Entry) error {
	var err error
	seen := map[string]bool{}
	for i, a := range changes {
		if seen[a.ID] || a.ID == "" || len(a.ID) > 1024 || a.Rev == "" || !json.Valid(a.State) || !json.Valid(a.Event) {
			return errors.New("invalid journal change")
		}
		seen[a.ID] = true
		if _, err = tx.ExecContext(ctx, "INSERT INTO resource_log VALUES (?,?,?,?,?,?)", ordinal+int64(i)+1, a.ID, a.Rev, []byte(a.State), []byte(a.Event), []byte(a.Source)); err != nil {
			return err
		}
		if j.traced {
			if _, err = tx.ExecContext(ctx, "INSERT INTO mixed_feed VALUES (?,?,NULL)", ordinal+int64(i)+1, a.Rev); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "REPLACE INTO resource_heads VALUES (?,?)", a.ID, a.Rev); err != nil {
			return err
		}
	}
	if j.traced {
		if _, err = j.readFeed(ctx, tx, ordinal+int64(len(changes)), false); err != nil {
			return err
		}
	}
	return j.advance(ctx, tx, ordinal, len(changes))
}
func (j *Journal) advance(ctx context.Context, tx *sql.Tx, ordinal int64, count int) error {
	res, err := tx.ExecContext(ctx, "UPDATE scope_log SET position_id=position_id+? WHERE epoch=? AND position_id=?", count, j.epoch, ordinal)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return errors.New("scope changed")
	}
	return nil
}

// readFeed checks both sides of the join. Missing slots, orphan resources
// and revision pointers moved to a different sequence all fail closed.
func (j *Journal) readFeed(ctx context.Context, tx *sql.Tx, pos int64, reopening bool) ([]json.RawMessage, error) {
	var count int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM resource_log").Scan(&count); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT f.seq,f.revision,f.frame_bytes,l.rid,l.revision,l.event_bytes FROM mixed_feed f LEFT JOIN resource_log l ON l.seq=f.seq ORDER BY f.seq")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var slots []feedSlot
	var entries []Entry
	for rows.Next() {
		var s feedSlot
		var rev, frame, id, pin, event []byte
		if err := rows.Scan(&s.seq, &rev, &frame, &id, &pin, &event); err != nil {
			return nil, err
		}
		if rev == nil {
			if pin != nil || len(frame) == 0 {
				return nil, errFeed
			}
			s.frame = frame
		} else {
			if len(id) == 0 || len(rev) == 0 || frame != nil || !bytes.Equal(pin, rev) {
				return nil, errFeed
			}
			s.revision = string(rev)
			entries = append(entries, Entry{ID: string(id), Rev: string(pin), Event: event})
		}
		slots = append(slots, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if int64(len(entries)) != count {
		return nil, errFeed
	}
	return validateFeed(j.epoch, pos, slots, entries, reopening)
}
