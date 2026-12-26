package rc8read

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/testutil"
	"github.com/steveyegge/beads/internal/types"
)

func TestIndexedHTTP(t *testing.T) {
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
	check(db.SetConfig(ctx, bdpbead.OwnerKey, "generic-v1:fixture"))
	node := bdpbead.TypeRef{Authority: "urn:test:node", Type: "Node"}
	reg, err := bdpbead.Compile([]bdpbead.Definition{{TypeRef: node, Closure: "v1", Fields: []bdpbead.Field{{Name: "peer", Stored: true, Declaration: "ref<Node>"}}, Validate: func(o bdpbead.Object) error { return nil }}})
	check(err)
	size := 5
	switch os.Getenv("BDP_TEST_ROWS") {
	case "105":
		size = 105
	case "10000":
		size = 10000
	case "":
	default:
		t.Fatal("expected BDP_TEST_ROWS 105 or 10000")
	}
	for start := 0; start < size; start += 100 {
		var tuples []string
		var args []any
		for i := start; i < min(size, start+100); i++ {
			key := fmt.Sprintf("bd-%05d", i)
			id := fmt.Sprintf("nodes/%d", i)
			if i >= 5 {
				id = fmt.Sprintf("tail/%d", i)
			}
			data := fmt.Sprintf(`{"$bdp":{"id":"%s","authority":"urn:test:node","type":"Node","v":1,"titleState":"missing","bodyState":"missing","properties":{"peer":{"id":"nodes/2"}}}}`, id)
			tuples = append(tuples, "(?,?,'','bdp','open',2,now(),now(),?,'','','')")
			args = append(args, key, key, data)
		}
		_, err = db.DB().ExecContext(ctx, "INSERT INTO issues(id,title,description,issue_type,status,priority,created_at,updated_at,metadata,design,acceptance_criteria,notes) VALUES "+strings.Join(tuples, ","), args...)
		check(err)
	}
	if _, err := bdpbead.OpenReader(ctx, db, reg, "fixture"); err == nil {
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
	source := &recordingStore{DoltStore: db}
	cold := time.Now()
	w, err := bdpbead.OpenReader(ctx, source, reg, "fixture")
	check(err)
	defer w.Close()
	t.Log("cold", size, time.Since(cold))
	for _, mount := range []string{"/", "/v-bdp/"} {
		srv := httptest.NewUnstartedServer(nil)
		handler, err := New(srv.Listener.Addr(), mount, w, func(b bdpbead.Bead) bool { return b.ID == "nodes/2" || b.ID == "nodes/4" })
		check(err)
		srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Log("wire", r.Method, r.URL.RequestURI(), r.Header.Get("BDP-Version"), r.Header.Get("Accept"))
			handler.ServeHTTP(w, r)
		})
		srv.Start()
		defer srv.Close()
		base := srv.URL + mount
		get := func(method, path, version, accept string, status int) object {
			t.Helper()
			req, err := http.NewRequestWithContext(ctx, method, base+path, nil)
			check(err)
			req.Header.Set("Accept", accept)
			if version != "" {
				req.Header.Set("BDP-Version", version)
			}
			resp, err := srv.Client().Do(req)
			check(err)
			defer resp.Body.Close()
			var body object
			check(json.NewDecoder(resp.Body).Decode(&body))
			t.Log(method, mount+path, status, body)
			if resp.StatusCode != status || !strings.Contains(resp.Header.Get("Vary"), "BDP-Version") {
				t.Fatal(resp.Status, body)
			}
			if status == 200 && resp.Header.Get("BDP-Version") != Version {
				t.Fatal(resp.Header)
			}
			return body
		}
		const media = "application/json"
		if get("GET", "", "", media, 200)["version"] != Version {
			t.Fatal("wrong version")
		}
		get("GET", "-/capabilities", Version, media, 200)
		get("GET", "", "0.2.3", media, 406)
		get("GET", "nodes/2", "bad", media, 400)
		get("GET", "nodes/1", Version, media, 404)
		get("GET", "-/operations", Version, pageMedia, 200)
		get("GET", "-/types", Version, pageMedia, 200)
		get("GET", "nodes/2", Version, "text/html", 406)
		get("POST", "nodes/2", Version, media, 405)
		get("GET", "-/list?limit=1&limit=1", Version, media, 400)
		scans, reads := source.scans.Load(), source.reads.Load()
		start := time.Now()
		one := get("GET", "nodes/2", Version, media, 200)
		if one["id"].(object)["id"] != "nodes/2" {
			t.Fatal(one)
		}
		page := "-/list?limit=2&bdp-page-size=1"
		first := get("GET", page, Version, pageMedia, 200)
		next, ok := strings.CutPrefix(first["next"].(string), base)
		if !ok || !strings.HasPrefix(next, "-/pages/") {
			t.Fatal(first)
		}
		last := get("GET", next, Version, pageMedia, 200)
		if first["items"].([]any)[0].(object)["id"].(object)["id"] != "nodes/2" || last["items"].([]any)[0].(object)["id"].(object)["id"] != "nodes/4" || last["next"] != nil {
			t.Fatal(first, last)
		}
		t.Log("warm", size, time.Since(start), "hydrations", source.reads.Load()-reads, "scans", source.scans.Load()-scans)
		if scans == 0 || source.scans.Load() != scans || source.reads.Load()-reads != 8 {
			t.Fatal("expected one Show and 5+2 page hydrations with no warm inventory scan")
		}
		if get("GET", page, Version, pageMedia, 200)["next"] != first["next"] {
			t.Fatal("unstable continuation")
		}
		get("GET", next+"?limit=1", Version, pageMedia, 400)
		get("GET", next, "0.2.3", pageMedia, 400)
		if os.Getenv("BDP_TEST_RC8_PEER") == "1" {
			checkPeer(t, base)
		}
		if source.opens.Load() != 1 && mount == "/" {
			t.Fatal("unexpected session replacement")
		}
		for _, path := range []string{"nodes/2", page} {
			accept := media
			if path == page {
				accept = pageMedia
			}
			check(source.active.Load().Close())
			get("GET", path, Version, accept, 503)
			get("GET", path, Version, accept, 200)
		}
		w.Close()
		get("GET", "nodes/2", Version, media, 503)
		get("GET", page, Version, pageMedia, 503)
		srv.Close()
		if mount == "/" {
			w, err = bdpbead.OpenReader(ctx, source, reg, "fixture")
			check(err)
			defer w.Close()
		}
	}
	if root() != before {
		t.Fatal("persistent working root changed")
	}
}

type recordingStore struct {
	*dolt.DoltStore
	opens        atomic.Int32
	scans, reads atomic.Int32
	active       atomic.Pointer[sql.Conn]
}

func (s *recordingStore) OpenGenericReader(ctx context.Context) (*sql.DB, *sql.Conn, error) {
	pool, conn, err := s.DoltStore.OpenGenericReader(ctx)
	if err == nil {
		s.opens.Add(1)
		s.active.Store(conn)
	}
	return pool, conn, err
}

// checkPeer is opt-in. Ordinary builds do not require the separate bdp CLI.
func checkPeer(t *testing.T, base string) {
	t.Helper()
	home := t.TempDir()
	run := func(args ...string) object {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "bdp", append([]string{"--rc8-read", "--scope", base}, args...)...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home}
		out, err := cmd.CombinedOutput()
		t.Logf("bdp %q -> %s", args, out)
		var reply object
		if err != nil || json.Unmarshal(out, &reply) != nil {
			t.Fatalf("invalid bdp response %v: %s", err, out)
		}
		return reply
	}
	if run("scope")["intrinsics"] == nil {
		t.Fatal("missing scope")
	}
	one := run("show", "nodes/2")
	first := run("list", "--limit", "2", "--page-size", "1")
	last := run("page", first["next"].(string))
	if one["id"].(object)["id"] != "nodes/2" || first["items"].([]any)[0].(object)["id"].(object)["id"] != "nodes/2" || last["items"].([]any)[0].(object)["id"].(object)["id"] != "nodes/4" || last["next"] != nil {
		t.Fatal(one, first, last)
	}
}

type countedSnapshot struct {
	storage.GenericReader
	s *recordingStore
}

func (s *recordingStore) GenericSnapshot(tx *sql.Tx) storage.GenericReader {
	return countedSnapshot{s.DoltStore.GenericSnapshot(tx), s}
}
func (c countedSnapshot) GenericBodies(ctx context.Context) ([]*types.Issue, error) {
	c.s.scans.Add(1)
	return c.GenericReader.GenericBodies(ctx)
}
func (c countedSnapshot) GetIssue(ctx context.Context, id string) (*types.Issue, error) {
	c.s.reads.Add(1)
	return c.GenericReader.GetIssue(ctx, id)
}

func TestReadListenerScope(t *testing.T) {
	for _, tc := range []struct {
		ip      string
		allowed bool
	}{
		{"127.0.0.1", true}, {"::1", true}, {"0.0.0.0", false}, {"::", false}, {"192.0.2.1", false},
	} {
		_, err := New(&net.TCPAddr{IP: net.ParseIP(tc.ip), Port: 8080}, "/", &bdpbead.Workspace{}, func(bdpbead.Bead) bool { return false })
		if (err == nil) != tc.allowed {
			t.Errorf("bind %s: %v", tc.ip, err)
		}
	}
}
