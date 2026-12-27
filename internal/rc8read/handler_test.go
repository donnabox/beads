package rc8read

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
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
	case "1002":
		size = 1002
	case "105":
		size = 105
	case "10000":
		size = 10000
	case "":
	default:
		t.Fatal("expected BDP_TEST_ROWS 105, 1002 or 10000")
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
		for _, path := range []string{"a/%2d", "%2D/list", "a/%40", "a/@", "a/%2f", "a//b", "a/%2e", "a/%2E.", "-/list?includeSystem=", "-/list?includeSystem=True", "-/list?includeSystem=true&includeSystem=true", "-/types?includeSystem=false"} {
			get("GET", path, Version, media, 400)
		}
		get("GET", "", "0.2.3-rc.8", media, 406)
		for _, path := range []string{"nodes/1", "never-created", "sys/capabilities", "-/unknown"} {
			problem := get("GET", path, Version, media, 404)
			if problem["code"] != "resource-not-found" || problem["retry"] != "after-state-change" || problem["status"] != float64(404) {
				t.Fatal(path, problem)
			}
		}
		for _, sel := range []string{`{"expand":["owner"]}`, `{"include":["/body"],"expand":["peer"]}`} {
			if get("GET", "nodes/2?select="+url.QueryEscape(sel), Version, media, 501)["code"] != "capability-not-supported" {
				t.Fatal(sel)
			}
		}
		for _, sel := range []string{`{"expand":[null]}`, `{"expand":["/bad"]}`, `{"expand":["owner"],"omit":["bad"]}`, `{"expand":[],"expand":[]}`} {
			get("GET", "nodes/2?select="+url.QueryEscape(sel), Version, media, 400)
		}
		get("GET", "-/list?limit=1001", Version, media, 400)
		get("GET", "-/list?limit=1001", Version, pageMedia, 400)
		const field = "BDP-Request-Metadata"
		for _, hdr := range []http.Header{
			{"Bdp-Meta-Other": {"true"}}, {field: {`{}`, `{}`}}, {field: {`[]`}}, {field: {`null`}}, {field: {`{"a":{"x":1,"\u0078":2}}`}}, {field: {`{"OutputMode":null}`}}, {field: {`{"x":"π"}`}}, {field: {`{"x":[{"k":1,"k":2}]}`}},
		} {
			req := httptest.NewRequest("GET", base+"-/types", nil)
			for k, vs := range hdr {
				for _, v := range vs {
					req.Header.Add(k, v)
				}
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid-parameter") {
				t.Fatal(hdr, rec.Code)
			}
		}
		if !validMetadata(http.Header{http.CanonicalHeaderKey(field): {`{"X":"\u03c0","x":[null,{"a":1}]}`}}) {
			t.Fatal("valid metadata rejected")
		}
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
			checkPeer(t, "bdp", base)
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
		if size == 1002 {
			all, err := New(srv.Listener.Addr(), mount, w, func(bdpbead.Bead) bool { return true })
			check(err)
			request := func(address, accept string, status int) object {
				req := httptest.NewRequest("GET", address, nil)
				req.Header.Set("Accept", accept)
				rec := httptest.NewRecorder()
				all.ServeHTTP(rec, req)
				if rec.Code != status {
					t.Fatal(address, rec.Code)
				}
				var reply object
				check(json.Unmarshal(rec.Body.Bytes(), &reply))
				return reply
			}
			request(base+"-/list", media, 422)
			for _, query := range []string{"", "?limit=0", "?limit=1000"} {
				path := base + "-/list" + query
				seen := map[string]bool{}
				for path != "" {
					reply := request(path, pageMedia, 200)
					for _, item := range reply["items"].([]any) {
						id := item.(object)["id"].(object)["id"].(string)
						if seen[id] {
							t.Fatal("duplicate", id)
						}
						seen[id] = true
					}
					path, _ = reply["next"].(string)
				}
				want := size
				if query == "?limit=1000" {
					want = 1000
				}
				if len(seen) != want {
					t.Fatal(query, len(seen))
				}
			}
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
func checkPeer(t *testing.T, binary, base string) {
	t.Helper()
	home := t.TempDir()
	run := func(args ...string) object {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, append([]string{"--rc8-read", "--scope", base}, args...)...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home}
		out, err := cmd.CombinedOutput()
		t.Logf("%s %q -> %s", binary, args, out)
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
	firstID, lastID := "nodes/2", "nodes/4"
	if one["type"] == "Note" {
		firstID, lastID = "bdp/notes", "nodes/2"
	}
	first := run("list", "--limit", "2", "--page-size", "1")
	last := run("page", first["next"].(string))
	if one["id"].(object)["id"] != "nodes/2" || first["items"].([]any)[0].(object)["id"].(object)["id"] != firstID || last["items"].([]any)[0].(object)["id"].(object)["id"] != lastID || last["next"] != nil {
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

// Exercise the actual command on a separate, preprovisioned disposable database.
// Neither the command nor the HTTP API provisions the workspace.
func TestNoteListener(t *testing.T) {
	testutil.RequireDoltBinary(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	home := t.TempDir()
	dir := filepath.Join(home, ".beads")
	check(os.Mkdir(dir, 0700))
	metadata := fmt.Sprintf(`{"dolt_mode":"server","dolt_database":"rc8read","dolt_server_host":"127.0.0.1","dolt_server_port":%d,"dolt_server_user":"root"}`, port)
	check(os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(metadata), 0600))
	db, err := dolt.New(ctx, &dolt.Config{Path: filepath.Join(dir, "dolt"), BeadsDir: dir, Database: "rc8read", ServerMode: true, ServerHost: "127.0.0.1", ServerPort: port, ServerUser: "root", CreateIfMissing: true, MaxOpenConns: 3})
	check(err)
	defer db.Close()
	check(db.SetConfig(ctx, "issue_prefix", "bd"))
	check(db.SetConfig(ctx, "types.custom", `["bdp"]`))
	check(db.SetConfig(ctx, bdpbead.OwnerKey, "generic-v1:rc8read-v1"))
	for i, row := range []struct {
		id     string
		public bool
	}{
		{"nodes/1", false}, {"nodes/2", true}, {"nodes/3", false}, {"nodes/4", true},
		{"sys/hidden", false}, {"sys/public", true}, {"sysadmin/x", true},
		{"notes/sys/x", true}, {"z/bdp", true}, {"bdp/notes", true},
	} {
		key := fmt.Sprintf("bd-%05d", i)
		data := fmt.Sprintf(`{"$bdp":{"id":"%s","authority":"urn:test:rc8read","type":"Note","v":1,"titleState":"missing","bodyState":"missing","properties":{"title":"Résumé","public":%t}}}`, row.id, row.public)
		_, err = db.DB().ExecContext(ctx, "INSERT INTO issues(id,title,description,issue_type,status,priority,created_at,updated_at,metadata,design,acceptance_criteria,notes) VALUES (?,?,'','bdp','open',2,now(),now(),?,'','','')", key, key, data)
		check(err)
	}
	root := func() string {
		var rev string
		check(db.DB().QueryRowContext(ctx, "SELECT DOLT_HASHOF_DB()").Scan(&rev))
		return rev
	}
	before := root()
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run("listener"+mount, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			var base string
			if os.Getenv("BDP_TEST_BD") == "1" {
				cmd := exec.CommandContext(ctx, "bd", "--rc8-read", "serve", "--mount", mount)
				cmd.Dir = home
				cmd.Env = []string{"HOME=" + home}
				cmd.Stderr = os.Stderr
				pipe, e := cmd.StdoutPipe()
				if e != nil {
					t.Fatal(e)
				}
				if e = cmd.Start(); e != nil {
					t.Fatal(e)
				}
				defer func() {
					_ = cmd.Process.Signal(os.Interrupt)
					if e := cmd.Wait(); e != nil {
						t.Error(e)
					}
				}()
				line, e := bufio.NewReader(pipe).ReadString('\n')
				if e != nil {
					t.Fatal(e)
				}
				base = strings.TrimSpace(line)
				checkPeer(t, "bd", base)
			} else {
				t.Chdir(home)
				r, w := io.Pipe()
				done := make(chan error, 1)
				go func() { err := serve(ctx, []string{"--mount", mount}, w); _ = w.CloseWithError(err); done <- err }()
				defer func() {
					cancel()
					if err := <-done; err != nil {
						t.Error(err)
					}
				}()
				line, e := bufio.NewReader(r).ReadString('\n')
				if e != nil {
					t.Fatal(e)
				}
				base = strings.TrimSpace(line)
			}
			if os.Getenv("BDP_TEST_RC8_PEER") == "1" {
				checkPeer(t, "bdp", base)
			}
			checkPopulation(t, ctx, base)
			raw, code, err := read(ctx, base, []string{"list"})
			if err != nil || code != 0 || !strings.Contains(string(raw), "Résumé") || strings.Contains(string(raw), "nodes/1") || strings.Contains(string(raw), "nodes/3") {
				t.Fatal(string(raw), code, err)
			}
		})
	}
	if root() != before {
		t.Fatal("listener modified durable state")
	}
}

func checkPopulation(t *testing.T, ctx context.Context, base string) {
	t.Helper()
	for _, system := range []bool{false, true} {
		args := []string{"list", "--page-size", "2"}
		want := "bdp/notes,nodes/2,nodes/4,notes/sys/x,sysadmin/x,z/bdp"
		if system {
			args = append(args, "--include-system")
			want = "bdp/notes,nodes/2,nodes/4,notes/sys/x,sys/public,sysadmin/x,z/bdp"
		}
		var ids []string
		for {
			raw, exit, err := read(ctx, base, args)
			var page struct {
				Items []item
				Next  string
			}
			if err != nil || exit != 0 || json.Unmarshal(raw, &page) != nil || len(page.Items) == 0 || len(page.Items) > 2 {
				t.Fatal(args, exit, err, string(raw))
			}
			for _, row := range page.Items {
				ids = append(ids, row.ID.ID)
			}
			if page.Next == "" {
				break
			}
			if len(ids) >= 7 {
				t.Fatal("extra page", ids)
			}
			args = []string{"page", page.Next}
		}
		if strings.Join(ids, ",") != want {
			t.Fatal(system, ids)
		}
	}
	for id, want := range map[string]int{"sys/public": 0, "sys/hidden": 4, "bdp/notes": 0} {
		if _, code, err := read(ctx, base, []string{"show", id}); err != nil || code != want {
			t.Fatal(id, code, err)
		}
	}
}

func TestReadClient(t *testing.T) {
	for _, args := range [][]string{{"show", "a/-"}, {"show", "a/@b"}, {"list", "--include-system", "--include-system"}} {
		if _, _, err := target("http://127.0.0.1:1/", args); err == nil {
			t.Fatal("accepted", args)
		}
	}
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"ok", "permanent", "permanent-list", "reusable-versioned", "unknown-model", "missing-flag", "false-flag", "missing-show", "missing-list", "missing-index", "denied", "wrong-header", "permanent-unversioned", "old", "missing", "duplicate", "redirect", "wrong-id", "bad-next", "escape"} {
			t.Run(mode+mount, func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					if r.Method != "GET" || r.Header.Get("BDP-Version") != Version || r.Header.Get("Authorization") != "" {
						t.Error(r.Method, r.Header)
					}
					if mode != "missing" {
						w.Header().Set("BDP-Version", Version)
					}
					if mode == "wrong-header" {
						w.Header().Set("BDP-Version", "0.2.3-rc.8")
					}
					if mode == "duplicate" {
						w.Header().Add("BDP-Version", Version)
					}
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.RequestURI() {
					case mount:
						if mode == "redirect" {
							http.Redirect(w, r, mount+"another", 302)
							return
						}
						v := Version
						if mode == "old" {
							v = "0.2.3"
						}
						fmt.Fprintf(w, `{"version":%q}`, v)
					case mount + "-/capabilities":
						if mode == "denied" {
							w.Header().Set("Content-Type", "application/problem+json")
							w.WriteHeader(http.StatusForbidden)
							fmt.Fprint(w, `{"status":403,"code":"forbidden"}`)
							return
						}
						scope := object{"revisionModel": "versioned", "idModel": "permanent", "provenance": true}
						offers := object{"show": object{}, "list": object{}}
						switch mode {
						case "ok", "bad-next", "wrong-id":
							scope = object{"revisionModel": "unversioned", "idModel": "reusable", "provenance": false}
						case "permanent-unversioned":
							scope["revisionModel"] = "unversioned"
						case "reusable-versioned":
							scope["idModel"] = "reusable"
						case "unknown-model":
							scope["revisionModel"] = "future"
						case "missing-flag":
							delete(scope, "provenance")
						case "false-flag":
							scope["provenance"] = false
						case "missing-show":
							delete(offers, "show")
						case "missing-list":
							delete(offers, "list")
						}
						send(w, 200, "application/json", object{"scope": scope, "intrinsics": offers})
					case mount + "-/list":
						fmt.Fprint(w, `[{"id":{"id":"a/%2D","rev":"opaque-01"},"type":"Note","body":{"value":9007199254740993}}]`)
					case mount + "a/%252D":
						if mode == "permanent" {
							fmt.Fprint(w, `{"id":{"id":"a/%2D","rev":"opaque-01"},"type":"Note","body":{"value":9007199254740993}}`)
							return
						}
						id := "a/%2D"
						if mode == "wrong-id" {
							id = "other"
						}
						fmt.Fprintf(w, `{"id":{"id":%q},"type":"Note","body":{"value":9007199254740993}}`, id)
					case mount + "-/list?bdp-page-size=1":
						w.Header().Set("Content-Type", pageMedia)
						fmt.Fprint(w, `{"items":[],"next":"http://127.0.0.1:1/-/pages/elsewhere"}`)
					default:
						t.Error(r.URL)
					}
				}))
				defer srv.Close()
				args := []string{"show", "a/%2D"}
				want, n := 5, int32(1)
				switch mode {
				case "ok", "permanent", "permanent-unversioned":
					want, n = 0, 3
				case "permanent-list":
					want, n = 0, 3
					args = []string{"list"}
				case "denied":
					want, n = 4, 2
				case "missing-index":
					n = 2
					args = []string{"operations"}
				case "unknown-model", "reusable-versioned", "missing-flag", "false-flag", "missing-show", "missing-list":
					n = 2
				case "wrong-id":
					n = 3
				case "bad-next":
					n = 3
					args = []string{"list", "--page-size", "1"}
				case "escape":
					want, n = 1, 0
					args = []string{"page", srv.URL + mount + "-/pages/../x"}
				}
				var out strings.Builder
				code, err := Run(t.Context(), append([]string{"--scope", srv.URL + mount}, args...), &out)
				if mode == "denied" {
					if code != 4 || calls.Load() != 2 || err != nil || !strings.Contains(out.String(), "forbidden") {
						t.Fatal(code, err, calls.Load(), out.String())
					}
					return
				}
				if (mode == "permanent" || mode == "permanent-list") && !strings.Contains(out.String(), `"rev":"opaque-01"`) {
					t.Fatal("lost revision", out.String())
				}
				if code != want || calls.Load() != n || (want == 0) != (err == nil) || (want != 0 && out.Len() != 0) || (want == 0 && !strings.Contains(out.String(), "9007199254740993")) {
					t.Fatal(code, err, calls.Load(), out.String())
				}
			})
		}
	}
}

func TestReadLiveBody(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, op := range []struct {
			name string
			args []string
			path string
		}{
			{"show", []string{"show", "a"}, "a"},
			{"list", []string{"list"}, "-/list"},
			{"first", []string{"list", "--page-size", "2"}, "-/list?bdp-page-size=2"},
			{"resume", []string{"page"}, "-/pages/abc"},
		} {
			for _, test := range []struct {
				name, body string
				ok         bool
			}{
				{"null", "null", false}, {"absent", "", false}, {"false", "false", true}, {"zero", "0", true}, {"empty-string", `""`, true}, {"empty-object", "{}", true}, {"empty-array", "[]", true}, {"nested", `{"value":null,"n":9007199254740993}`, true},
			} {
				t.Run(op.name+mount+test.name, func(t *testing.T) {
					row := `{"id":{"id":"a","rev":"opaque-01"},"type":"Note"`
					if test.body != "" {
						row += `,"body":` + test.body
					}
					row += "}"
					payload, media := row, "application/json"
					if op.name != "show" {
						payload = `[{"id":{"id":"b","rev":"v2"},"type":"Note","body":{}},` + row + "]"
						if op.name != "list" {
							payload = `{"items":` + payload + "}"
							media = pageMedia
						}
					}
					var calls atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						if r.Method != "GET" || r.Header.Get("BDP-Version") != Version {
							t.Error(r.Method, r.Header)
						}
						w.Header().Set("BDP-Version", Version)
						w.Header().Set("Content-Type", "application/json")
						switch r.URL.RequestURI() {
						case mount:
							fmt.Fprintf(w, `{"version":%q}`, Version)
						case mount + "-/capabilities":
							fmt.Fprint(w, `{"scope":{"revisionModel":"versioned","idModel":"permanent","provenance":true},"intrinsics":{"show":{},"list":{},"types":{},"operations":{}},"pages":{"maxPageSize":10,"minLifetimeSeconds":300}}`)
						case mount + op.path:
							w.Header().Set("Content-Type", media)
							fmt.Fprint(w, payload)
						default:
							t.Errorf("unexpected request %q", r.URL.RequestURI())
						}
					}))
					defer srv.Close()
					base := srv.URL + mount
					args := append([]string{"--scope", base}, op.args...)
					if op.name == "resume" {
						args = append(args, base+op.path)
					}
					var out strings.Builder
					code, err := Run(t.Context(), args, &out)
					if calls.Load() != 3 {
						t.Fatalf("got %d requests", calls.Load())
					}
					if test.ok {
						if code != 0 || err != nil || strings.TrimSpace(out.String()) != payload {
							t.Fatal(code, err, out.String())
						}
					} else if code != 5 || err != invalidReply || out.Len() != 0 {
						t.Fatal(code, err, out.String())
					}
				})
			}
		}
	}
}

func TestWorkspaceContract(t *testing.T) {
	if got := fmt.Sprintf("%x", sha256.Sum256(stamped)); got != "877db98d0c479c57cc361d9543b5279addbbab53dd524b7712fe2072b961f414" {
		t.Fatal("unexpected contract digest", got)
	}
	unpack := func(data []byte) any {
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if _, e := compiledContracts(); e != nil {
		t.Fatal(e)
	}
	for name, valid := range map[string]string{
		"show":   `{"target":{"id":"a","rev":"1"},"select":{"include":[]}}`,
		"list":   `{"includeSystem":false}`,
		"update": `{"target":{"id":"a"},"ifRevision":"1"}`,
		"delete": `{"target":{"id":"a"},"dryRun":true}`,
		"create": `{"type":"Note","body":{}}`,
	} {
		key := name + ".arguments"
		if !conforms(key, unpack([]byte(valid))) {
			t.Fatal(name)
		}
		for _, input := range []string{`{"target":null}`, `{"unknown":true}`, `{"includeSystem":null}`, `{"type":4}`, `{"target":{"id":"a"},"ifRevision":false}`} {
			if conforms(key, unpack([]byte(input))) {
				t.Fatal(name, input)
			}
		}
		if name != "list" && conforms(key, map[string]any{}) {
			t.Fatal(name, "accepted missing required field")
		}
	}
}

func TestListCompareKinds(t *testing.T) {
	row := unpack([]byte(`{"body":{"n":9007199254740993,"arr":[{"k":1.0}]}}`))
	for _, tc := range []struct {
		field, op, want string
		pass            bool
	}{
		{"n", "gt", "9007199254740992", true}, {"n", "le", "9007199254740992", false},
		{"n", "ge", "9007199254740993", true}, {"n", "lt", "9007199254740994", true},
		{"n", "ne", "9007199254740992", true}, {"n", "in", "[0,9007199254740993]", true},
		{"n", "eq", "9007199254740992", false}, {"n", "gt", `"0"`, false},
		{"missing", "ne", "null", false}, {"arr", "eq", `[{"k":1}]`, true},
	} {
		a := unpack([]byte(fmt.Sprintf(`{"where":[{"kind":"compare","field":["body",%q],"op":%q,"value":%s}]}`, tc.field, tc.op, tc.want)))
		pass, err := matches(row, a["where"])
		if err != nil || pass != tc.pass {
			t.Fatal(tc, pass, err)
		}
	}
}

func TestOrderBeforeProjection(t *testing.T) {
	rows := []object{unpack([]byte(`{"id":{"id":"a"},"type":"Note","body":{"n":9007199254740992}}`)), unpack([]byte(`{"id":{"id":"b","rev":"2"},"type":"Note","body":{"n":9007199254740993,"arr":[0,1,2,3]}}`))}
	sort := unpack([]byte(`{"sort":[{"field":["body","n"],"direction":"desc"}]}`))
	if err := orderRows(rows, sort["sort"]); err != nil {
		t.Fatal(err)
	}
	if rowID(rows[0]) != "b" {
		t.Fatal(rows)
	}
	original := string(encode(rows[0]))
	for _, tc := range []struct{ spec, want string }{
		{`{"include":["/body/arr/1","/body/arr/3"],"omit":["/body/arr/1"]}`, `{"body":{"arr":[3]},"id":{"id":"b","rev":"2"},"type":"Note"}`},
		{`{"include":["/body/arr/1"],"omit":["/body/arr/1"]}`, `{"id":{"id":"b","rev":"2"},"type":"Note"}`},
		{`{"include":["/body/arr"],"omit":["/body/arr/0","/body/arr/1","/body/arr/2","/body/arr/3"]}`, `{"body":{"arr":[]},"id":{"id":"b","rev":"2"},"type":"Note"}`},
		{`{"include":[]}`, `{"id":{"id":"b","rev":"2"},"type":"Note"}`},
	} {
		s, e := selector(unpack([]byte(tc.spec)))
		if e != nil {
			t.Fatal(e)
		}
		if got := string(encode(s.project(rows[0]))); got != tc.want || string(encode(rows[0])) != original {
			t.Fatal(tc, got)
		}
	}
	for _, bad := range []string{`{"include":null}`, `{"omit":["/a~2"]}`, `{"expand":["a/b"]}`} {
		if _, e := selector(unpack([]byte(bad))); e != badInput {
			t.Fatal(bad, e)
		}
	}
	if e := orderRows(nil, []any{object{"field": []any{"type"}}, object{"field": []any{"unknown"}}}); e != badInput {
		t.Fatal(e)
	}
}

func TestPrevalidateList(t *testing.T) {
	a := unpack([]byte(`{"id":{"id":"a"},"body":{"n":2}}`))
	b := unpack([]byte(`{"id":{"id":"b"},"body":{"n":1}}`))
	secondary := object{"field": []any{"body", "n"}}
	for _, first := range []object{{"field": []any{"unknown"}}, {"field": []any{"type"}, "direction": "sideways"}} {
		rows := []object{a, b}
		if e := orderRows(rows, []any{first, secondary}); e != badInput || rowID(rows[0]) != "a" {
			t.Error(e, rows)
		}
	}
	// A number outside the comparison implementation's range detects premature evaluation.
	obj(a["body"])["outside"] = json.Number("1e9999999999")
	outside := object{"field": []any{"body", "outside"}}
	rows := []object{a, b}
	if e := orderRows(rows, []any{outside, secondary}); e != unsupported || rowID(rows[0]) != "a" {
		t.Error(e, rows)
	}
	if e := orderRows(rows, []any{object{"field": []any{"unknown"}}, outside}); e != badInput {
		t.Error(e)
	}
	terms := []any{object{"field": outside["field"], "kind": "compare", "op": "eq", "value": json.Number("1")}, object{"field": []any{"unknown"}, "kind": "compare", "op": "eq", "value": true}}
	for _, row := range []object{nil, a} {
		if _, e := matches(row, terms); e != badInput {
			t.Error(e)
		}
	}
}

func TestInstalledClosure(t *testing.T) {
	const base = "http://127.0.0.1:8123/v-bdp/"
	fresh := func() object {
		rows := []any{}
		for _, r := range descriptors() {
			rows = append(rows, r)
		}
		return object{"installation": rows}
	}
	doc := fresh()
	binding, e := installation(base, doc)
	if e != nil || len(binding.points) != 26 || len(binding.operations) != 12 {
		t.Fatalf("closure: %v", e)
	}
	for _, id := range []string{"sys/packages/model", "sys/packages/core"} {
		p := obj(binding.points[id]["body"])
		if len(obj(p["members"])) != map[string]int{"model": 9, "core": 13}[str(p["name"])] {
			t.Fatal(id)
		}
	}
	for _, change := range []string{"duplicate", "missing", "member", "authority", "definition", "import", "argument", "document"} {
		t.Run(change, func(t *testing.T) {
			x := fresh()
			rows := x["installation"].([]any)
			index := map[string]object{}
			for _, r := range rows {
				index[rowID(obj(r))] = obj(obj(r)["body"])
			}
			p := index["sys/packages/core"]
			switch change {
			case "duplicate":
				x["installation"] = append(rows, rows[0])
			case "missing":
				x["installation"] = rows[1:]
			case "member":
				delete(obj(p["members"]), "Alias")
			case "authority":
				p["packageAuthority"] = "urn:test:other"
			case "definition":
				obj(index["sys/packages/core/list"]["definition"])["rev"] = "wrong"
			case "import":
				obj(obj(p["imports"])["model"])["rev"] = "wrong"
			case "argument":
				obj(index["sys/packages/core/import"]["signature"])["parameters"] = []any{}
			case "document":
				index[rowIDRef(p["definition"])]["document"] = "---\npackage: other\n---\n"
			}
			if _, err := installation(base, x); err == nil {
				t.Fatal("accepted inconsistent installation")
			}
		})
	}
}

func TestComputedInstallationPins(t *testing.T) {
	const base = "http://127.0.0.1:8123/v-bdp/"
	for _, change := range []string{"computed", "null", "empty", "durable", "implicit-durable", "package", "definition", "retained", "import", "swapped"} {
		t.Run(change, func(t *testing.T) {
			rows := []any{}
			byID := map[string]object{}
			for _, r := range descriptors() {
				if r["type"] == "Operation" || r["type"] == "BeadType" {
					delete(obj(r["id"]), "rev")
				} else {
					r["storageClass"] = "durable"
				}
				byID[rowID(r)] = r
				rows = append(rows, r)
			}
			m := byID["sys/packages/core/list"]
			p := byID["sys/packages/core"]
			b := obj(p["body"])
			switch change {
			case "null":
				obj(m["id"])["rev"] = nil
			case "empty":
				obj(m["id"])["rev"] = ""
			case "durable":
				m["storageClass"] = "durable"
			case "implicit-durable":
				delete(m, "storageClass")
			case "package":
				delete(obj(p["id"]), "rev")
			case "definition":
				delete(obj(byID[rowIDRef(b["definition"])]["id"]), "rev")
			case "retained":
				m["createdAt"] = "2026-12-25T00:00:00Z"
			case "import":
				obj(obj(b["imports"])["model"])["rev"] = "stale"
			case "swapped":
				members := obj(b["members"])
				members["list"], members["show"] = members["show"], members["list"]
			}
			_, e := installation(base, object{"installation": rows})
			if (e == nil) != (change == "computed") {
				t.Fatal(change, e)
			}
		})
	}
}

func TestInstalledLimitsAndPlacement(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range descriptors() {
		if r["type"] != "Operation" {
			continue
		}
		b := obj(r["body"])
		n := str(b["memberName"])
		if seen[n] || string(encode(obj(r["metadata"])["bdp.cli.paths"])) != fmt.Sprintf(`[{"outside":false,"words":["core",%q]}]`, n) {
			t.Fatal(n, r["metadata"])
		}
		seen[n] = true
		if n == "show" || n == "export" || n == "list" {
			if b["safe"] != true || b["idempotent"] != true {
				t.Fatal(n)
			}
		}
		limits := map[string]string{
			"list":   `{"conditions":["compare"],"maxLimit":1000,"selector":true,"sort":true}`,
			"update": `{"ifAbsent":false,"ifRevision":true,"precondition":false}`,
			"delete": `{"ifAffected":false,"ifRevision":true,"precondition":false}`,
		}
		if want, ok := limits[n]; ok {
			if b["limitsFor"] != "0.2.3" || string(encode(b["limits"])) != want {
				t.Fatal(n, b["limits"])
			}
		} else if b["limitsFor"] != nil || b["limits"] != nil {
			t.Fatal(n)
		}
		params := obj(b["signature"])["parameters"].([]any)
		if n == "list" && len(params) != 5 {
			t.Fatal(n)
		}
		for _, raw := range params {
			p := obj(raw)
			if _, ok := p["required"].(bool); !ok || n == "list" && p["required"] != false {
				t.Fatal(n, p["name"])
			}
			v, has := p["default"]
			if has != (p["name"] == "includeSystem") || has && v != false {
				t.Fatal(n, p["name"])
			}
			if n == "delete" && p["name"] == "dryRun" && obj(obj(p["metadata"])["extern.cli"])["default"] != true {
				t.Fatal("delete CLI default")
			}
		}
	}
	if len(seen) != 12 {
		t.Fatal(seen)
	}
}

func testLeaf() leafType {
	return leafType{installed: append(descriptors(),
		object{"type": "Package", "body": object{"name": "example", "packageAuthority": "urn:example:document"}},
		object{"type": "BeadType", "id": object{"id": "opaque/leaf"}, "body": object{"memberName": "Document", "packageAuthority": "urn:example:document"}}), name: "Document", authority: "urn:example:document", accepts: func(m object) bool {
		_, ok := m["name"].(string)
		return ok && hasOnly(m, "name")
	}}
}

func TestWorkspaceContext(t *testing.T) {
	b := batch{binding: testLeaf(), call: "call", cause: "cause", cut: bdpbead.Cut{Epoch: "e"}, provenance: object{"message": "first"}}
	_, err := b.mutate("create", object{"type": "Document", "authority": testLeaf().authority, "requestedId": object{"kind": "exact", "value": "a"}, "body": object{"name": "first"}})
	if err != nil {
		t.Fatal(err)
	}
	changes := b.finish()
	e := changes[0]
	row := unpack(e.State)
	for _, field := range []string{"transaction", "current"} {
		if _, ok := row[field]; ok {
			t.Fatal(field)
		}
	}
	if obj(obj(row["provenance"])["creation"])["message"] != "first" || unpack(e.Event)["transaction"] != b.transaction || unpack(e.Event)["lastInTransaction"] != true {
		t.Fatal(string(e.Event))
	}
	row["body"] = object{"x": nil}
	for _, k := range []string{"x", "missing"} {
		ok, err := matches(row, []any{object{"kind": "compare", "op": "eq", "field": []any{"body", k}, "value": nil}})
		if err != nil || ok != (k == "x") {
			t.Fatal(k, ok, err)
		}
	}
}

func TestJournalPlan(t *testing.T) {
	testutil.RequireDoltBinary(t)
	j, err := bdpbead.OpenJournal(t.Context(), t.TempDir(), testutil.StartDoltSQLServer(t, t.TempDir()), true)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	apply := func(op string, a object, expect error, n int) object {
		t.Helper()
		var result object
		err := j.Apply(t.Context(), true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
			if !conforms(op+".arguments", a) {
				return nil, badInput
			}
			if e := admitCore(op, a); e != nil {
				return nil, e
			}
			b := batch{binding: testLeaf(), cut: c}
			v, e := b.mutate(op, a)
			result = obj(v)
			return b.finish(), e
		})
		if err != expect {
			t.Fatalf("%s %v want %v", op, err, expect)
		}
		if err = j.Apply(t.Context(), true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
			if len(c.History) != n || c.Ordinal != int64(n) {
				t.Errorf("unexpected history %d ordinal %d", len(c.History), c.Ordinal)
			}
			return nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	input := object{"authority": testLeaf().authority, "requestedId": object{"kind": "exact", "value": "entry"}, "body": object{"name": "x"}}
	apply("create", input, badInput, 0)
	input["type"] = "example/Document"
	input["authority"] = "urn:example:other"
	apply("create", input, unsupported, 0)
	input["type"] = "Document"
	input["authority"] = testLeaf().authority
	for _, invalid := range []object{{}, {"name": nil}, {"name": true}, {"name": "x", "extra": 1}} {
		input["body"] = invalid
		apply("create", input, invalidState, 0)
	}
	input["body"] = object{"name": "first"}
	first := apply("create", input, nil, 1)
	rev := str(obj(first["id"])["rev"])
	if rev == "" {
		t.Fatal(first)
	}
	target := object{"id": "entry"}
	edit := object{"target": target, "body": object{"kind": "merge", "value": object{"name": "second"}}, "ifRevision": "wrong"}
	apply("update", edit, refusal{412, "revision-mismatch", ""}, 1)
	edit["ifRevision"] = rev
	second := apply("update", edit, nil, 2)
	if obj(second["provenance"])["previousRevision"] != rev || second["createdAt"] != first["createdAt"] {
		t.Fatal(second)
	}
	del := object{"target": target, "dryRun": true, "ifRevision": obj(second["id"])["rev"]}
	preview := apply("delete", del, nil, 2)
	if obj(preview["affected"].([]object)[0])["rev"] != nil {
		t.Fatal(preview)
	}
	del["dryRun"] = false
	commit := apply("delete", del, nil, 3)
	if str(commit["affected"].([]object)[0]["rev"]) == "" {
		t.Fatal(commit)
	}
	apply("create", input, refusal{409, "identity-taken", ""}, 3)
}

func TestCreateResolution(t *testing.T) {
	leaf := testLeaf()
	for _, name := range []string{"Document", "example/Document", "opaque/leaf"} {
		r, err := leaf.resource(object{"type": name, "body": object{"name": "yes"}})
		if err != nil || r["authority"] != leaf.authority || r["type"] != "Document" {
			t.Errorf("%s: %v %v", name, r, err)
		}
	}
	for _, a := range []object{{"type": "Document", "authority": nil}, {"type": "Document", "authority": "other"}, {"type": "example/Document", "authority": leaf.authority}, {"type": "document"}, {"type": "core/Document"}} {
		a["body"] = object{"name": "yes"}
		if _, err := leaf.resource(a); err == nil {
			t.Errorf("accepted %v", a)
		}
	}
	if _, err := leaf.resource(object{"type": "Document"}); err != invalidState {
		t.Errorf("required name: %v", err)
	}
	leaf.accepts = func(m object) bool { return len(m) == 0 }
	r, err := leaf.resource(object{"type": "Document", "authority": leaf.authority})
	if err != nil || obj(r["body"]) == nil {
		t.Errorf("empty: %v %v", r, err)
	}
	for _, bad := range []any{nil, false, 0, []any{}} {
		if _, err := leaf.resource(object{"type": "Document", "authority": leaf.authority, "body": bad}); err != invalidState {
			t.Errorf("bad %v: %v", bad, err)
		}
	}
}

func TestCreateAmbiguous(t *testing.T) {
	leaf := testLeaf()
	leaf.installed = append(leaf.installed, object{"type": "BeadType", "id": object{"id": "hidden"}, "body": object{"memberName": "nested/Document", "packageAuthority": "urn:example:other"}})
	b := batch{binding: leaf}
	a := object{"type": "Document", "body": object{"name": "x"}}
	if _, err := b.mutate("create", a); err == nil || len(b.changes) != 0 {
		t.Fatal("ambiguous shorthand staged")
	}
	if !leaf.resolves(object{"type": "example/Document"}) || !leaf.resolves(object{"type": "Document", "authority": leaf.authority}) || leaf.resolves(object{"type": "hidden"}) {
		t.Fatal("exact lookup failed")
	}
}
func TestImportPlan(t *testing.T) {
	testutil.RequireDoltBinary(t)
	j, e := bdpbead.OpenJournal(t.Context(), t.TempDir(), testutil.StartDoltSQLServer(t, t.TempDir()), true)
	if e != nil {
		t.Fatal(e)
	}
	defer j.Close()
	row := func(id, name string) object {
		return object{"id": object{"id": id, "rev": "prior"}, "type": "Document", "authority": testLeaf().authority, "body": object{"name": name}}
	}
	a, b := row("a", "a"), row("b", "b")
	begin := object{"kind": "export-begin", "scope": "https://example.org/", "cursor": "c"}
	end := object{"kind": "export-end", "count": 2}
	file := func(lines ...object) []byte {
		var s strings.Builder
		for _, line := range lines {
			s.Write(encode(line))
			s.WriteByte('\n')
		}
		return []byte(s.String())
	}
	change := func(frame object, key string, x any) object { r := unpack(encode(frame)); r[key] = x; return r }
	checkQuery := func(data []byte, q url.Values, want error, ordinal int64) object {
		t.Helper()
		var report object
		err := j.Apply(t.Context(), true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
			plan := batch{binding: testLeaf(), cut: c}
			v, err := plan.restore(q, data)
			report = obj(v)
			return plan.finish(), err
		})
		if err != want {
			t.Fatalf("got %v want %v, %s", err, want, data)
		}
		if e := j.Apply(t.Context(), true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
			if c.Ordinal != ordinal || int64(len(c.History)) != ordinal {
				t.Errorf("ordinal %d history %d", c.Ordinal, len(c.History))
			}
			return nil, nil
		}); e != nil {
			t.Fatal(e)
		}
		return report
	}
	check := func(data []byte, policy string, preview bool, want error, ordinal int64) object {
		t.Helper()
		return checkQuery(data, url.Values{"dryRun": {strconv.FormatBool(preview)}, "conflict": {policy}}, want, ordinal)
	}
	for _, key := range []string{"dryRun", "segmented", "conflict"} {
		for _, v := range [][]string{{""}, {"false", "false"}} {
			q := url.Values{"dryRun": {"false"}}
			q[key] = v
			checkQuery(file(begin, a, b, end), q, badInput, 0)
		}
	}
	checkQuery(file(begin, a, b, end), url.Values{"segmented": {"true"}}, unsupported, 0)
	malformed := refusal{400, "malformed-request", ""}
	for _, data := range [][]byte{file(begin, a, b), file(begin, a, b, change(end, "count", 5)), file(begin, a, begin, end), file(begin, a, end, end), file(change(begin, "changeEpoch", "e"), a, b, end), file(change(begin, "changeOrdinal", 0), a, b, end), file(begin, a, b, end, a)} {
		check(data, "fail", false, malformed, 0)
	}
	for _, v := range []any{nil, 1, true, "bad", []any{}} {
		check(file(change(begin, "metadata", v), a, b, end), "skip", false, malformed, 0)
		check(file(begin, a, b, change(end, "metadata", v)), "replace", false, malformed, 0)
	}
	check(file(change(begin, "history", true), a, b, end), "fail", false, unsupported, 0)
	dup := file(begin, a, b, change(a, "id", object{"id": "a", "rev": "different"}), change(end, "count", 3))
	for _, policy := range []string{"fail", "skip", "replace"} {
		for _, dry := range []bool{true, false} {
			check(dup, policy, dry, duplicate(1, 3), 0)
		}
	}
	paired := change(change(change(begin, "history", false), "changeEpoch", "e"), "changeOrdinal", 0)
	if r := check(file(paired, a, b, end), "fail", true, nil, 0); r["created"] != 2 {
		t.Fatal(r)
	}
	intact := file(change(begin, "metadata", object{"x": nil}), a, b, change(end, "metadata", object{"x": []any{nil, object{}}}))
	if r := checkQuery(intact, nil, nil, 2); r["imported"] != 2 || r["created"] != 2 {
		t.Fatal(r)
	}
	if r := checkQuery(intact, url.Values{"segmented": {"false"}, "dryRun": {"false"}}, nil, 2); r["unchanged"] != 2 || r["imported"] != 2 {
		t.Fatal(r)
	}
	conflict := file(begin, row("a", "x"), row("b", "y"), end)
	if r := checkQuery(conflict, nil, nil, 2); r["imported"] != 0 || len(r["conflicts"].([]object)) != 1 {
		t.Fatal(r)
	}
	if r := check(conflict, "skip", false, nil, 2); r["skipped"] != 2 || r["imported"] != 0 {
		t.Fatal(r)
	}
	if r := check(conflict, "replace", true, nil, 2); r["updated"] != 2 {
		t.Fatal(r)
	}
	if r := check(conflict, "replace", false, nil, 4); r["updated"] != 2 || len(r["conflicts"].([]object)) != 2 {
		t.Fatal(r)
	}
}

func TestWorkspaceMedia(t *testing.T) {
	for _, base := range []string{"http://localhost/", "http://localhost/v-bdp/"} {
		h := presentation{base: base, next: map[string]window{}}
		for _, tc := range []struct {
			path, op, accept, query, media string
			status                         int
		}{
			{"", "", "*/*", "", mdMedia, 200},
			{"-/list", "", "*/*", "", mdMedia, 200},
			{"a", "", "*/*", "", jsonMedia, 200},
			{"a", "", "application/json;q=0, */*;q=1", "", mdMedia, 200},
			{"a", "", "application/json;q=0, application/json;q=1", "", jsonMedia, 200},
			{"-/list", "", pageMedia + ", application/json", "", pageMedia, 200},
			{"-/operations", "", mdMedia, "bdp-format=jsonl", linesMedia, 200},
			{"-/types", "", "", "bdp-format=json&bdp-format=json", "", 400},
			{"-/types", "", "", "bdp-format=SSE", "", 406},
			{"-/capabilities", "", eventMedia, "", "", 406},
			{"op", "list", eventMedia, "", eventMedia, 200},
			{"op", "show", linesMedia, "", "", 406},
			{"op", "list", "*/*", "bdp-page-size=2", "", 400},
		} {
			r := httptest.NewRequest("GET", base+tc.path+"?"+tc.query, nil)
			if tc.accept != "" {
				r.Header.Set("Accept", tc.accept)
			}
			got, status := h.negotiate(r, tc.path, tc.op, r.URL.Query(), nil)
			if status != tc.status || got != tc.media {
				t.Errorf("%v got %d %q", tc, status, got)
			}
		}
		render := func(path, op, media string, value any) string {
			w := httptest.NewRecorder()
			h.present(w, path, op, media, value)
			if w.Header().Get("Content-Type") != media || w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
				t.Fatal(w.Header())
			}
			return w.Body.String()
		}
		for _, about := range []string{"", " Ω\r\n---\n [Types](" + base + "-/types) "} {
			root := object{"version": "test", "about": about}
			parts := strings.SplitN(render("", "", mdMedia, root), "\n---\n", 2)
			front := unpack([]byte(strings.TrimPrefix(parts[0], "---\n")))
			if len(parts) != 2 || parts[1] != about || obj(front["$bdp"])["bodyProperty"] != "about" || front["about"] != nil || root["about"] != about {
				t.Fatal(parts)
			}
		}
		if !strings.HasSuffix(render("", "", mdMedia, object{"version": "test"}), "\n---\n") {
			t.Fatal("unexpected root navigation")
		}
		ref := object{"id": "dir/-/x", "rev": "r"}
		row := object{"id": ref, "type": "Example", "body": object{"type": "literal", "$bdp": false, "n": json.Number("9007199254740993")}}
		if !strings.Contains(render("a", "", mdMedia, row), "9007199254740993") || obj(obj(frontResource(row)["$bdp"])["fields"])["$bdp"] != false {
			t.Fatal(row)
		}
		for _, media := range []string{linesMedia, eventMedia} {
			if render("op", "list", media, []object{}) != "" {
				t.Fatal("nonempty completion")
			}
			want := string(encode(row)) + "\n"
			if media == eventMedia {
				want = "data: " + want + "\n"
			}
			if render("op", "list", media, []object{row}) != want {
				t.Fatal(media)
			}
		}
		p := h.page("-/list", []object{row, row}, 1, "")
		h.linkPage(p, mdMedia, "markdown")
		got := render("-/list", "", mdMedia, p)
		if !strings.Contains(got, base+"dir/%2D/x?revision=r") || !strings.Contains(got, "[Next page]("+str(p["next"])+")") {
			t.Fatal(got)
		}
	}
}

func TestPageBounds(t *testing.T) {
	h := presentation{}
	if got := string(encode(h.page("-/list", nil, 1, ""))); got != `{"items":[]}` {
		t.Error(got)
	}
	huge := strings.Repeat("9", 400)
	for raw, want := range map[string]int{huge: 100, huge + "z": -1, "0002": 2, "0": 0, "+2": -1, "": -1, "101": 100} {
		q := url.Values{"bdp-page-size": {raw}}
		if n := number(q, "bdp-page-size", 0); n != want {
			t.Errorf("len %d got %d want %d", len(raw), n, want)
		}
	}
}

func TestCutList(t *testing.T) {
	leaf := testLeaf()
	h := view{installed: leaf.installed}
	cut := bdpbead.Cut{Heads: map[string]bdpbead.Entry{}}
	for id, value := range map[string]any{"a": true, "b": json.Number("9007199254740992"), "c": json.Number("9007199254740993"), "d": "1", "e": nil, "f": 1, "g": false} {
		fields := object{"v": value}
		if id == "g" {
			delete(fields, "v")
		}
		cut.Heads[id] = bdpbead.Entry{ID: id, State: encode(object{"id": object{"id": id}, "type": "Document", "authority": leaf.authority, "body": fields})}
	}
	for raw, want := range map[string]string{"true": "a", "9007199254740993": "c", "9007199254740992.00": "b", `"1"`: "d", "null": "e", "1.0": "f"} {
		q := url.Values{"type": {"example/Document"}, "body.v": {raw}, "limit": {"1"}, "bdp-page-size": {"1"}}
		page, err := h.list("-/list", q, nil, cut)
		if err != nil {
			t.Fatal(raw, err)
		}
		rows := obj(page)["items"].([]object)
		if len(rows) != 1 || rowID(rows[0]) != want {
			t.Fatal(raw, rows)
		}
	}
	for _, q := range []url.Values{{"body.v": {"01"}}, {"body.v": {"{}"}}, {"body.v": {"[]"}}, {"body.v": {"1", "1"}}, {"body.v.x": {"1"}}, {"type": {"example/Missing"}}, {"after": {"x"}}} {
		if _, e := h.list("-/list", q, nil, bdpbead.Cut{}); e != badInput {
			t.Fatal(q, e)
		}
	}
	if _, err := h.list("op", nil, object{"where": []any{object{"kind": "unknown"}}}, bdpbead.Cut{}); err != badInput {
		t.Fatal(err)
	}
	got, err := h.list("-/list", url.Values{"type": {"Operation"}, "includeSystem": {"true"}}, nil, cut)
	if err != nil || len(got.([]object)) != 12 {
		t.Fatal(err)
	}
}

func TestCutHistory(t *testing.T) {
	for _, base := range []string{"http://localhost/", "http://localhost/v-bdp/"} {
		h := view{presentation: presentation{base: base, next: map[string]window{}}, installed: descriptors()}
		id := "a/-/x"
		cut := bdpbead.Cut{Epoch: "epoch", Heads: map[string]bdpbead.Entry{}}
		appendEntry := func(rev string, dead bool) {
			r := object{"type": "Document", "id": object{"id": id, "rev": rev}, "body": object{"name": rev}}
			if dead {
				r["retired"] = true
				r["body"] = nil
			}
			entry := bdpbead.Entry{ID: id, Rev: rev, State: encode(r), Event: encode(object{"transaction": rev})}
			cut.Heads[id] = entry
			if dead {
				delete(cut.Heads, id)
			}
			cut.History = append(cut.History, entry)
			cut.Ordinal++
		}
		appendEntry("one", false)
		appendEntry("two", false)
		get := func(path string, q url.Values) (any, string) {
			t.Helper()
			w := httptest.NewRecorder()
			v, err := h.get(w, path, q, cut)
			if err != nil {
				t.Fatal(err)
			}
			return v, w.Header().Get("Link")
		}
		raw, _ := get("-/export", nil)
		records := strings.Split(string(raw.([]byte)), "\n")
		if len(records) != 4 || unpack([]byte(records[0]))["changeOrdinal"] != json.Number("2") || records[1] != string(cut.Heads[id].State) || unpack([]byte(records[2]))["count"] != json.Number("1") {
			t.Fatal(records)
		}
		first, link := get(id+"/-/revisions", url.Values{"limit": {"1"}})
		if !strings.HasPrefix(link, "<"+base+"a/%2D/x/-/revisions?") || len(first.([]object)) != 1 {
			t.Fatal(link)
		}
		u, err := url.Parse(strings.TrimPrefix(strings.Split(link, ">")[0], "<"))
		if err != nil || u.Query().Get("limit") != "1" {
			t.Fatal(u, err)
		}
		appendEntry("three", true)
		second, final := get(id+"/-/revisions", u.Query())
		if final != "" || len(second.([]object)) != 1 || obj(second.([]object)[0]["id"])["rev"] != "two" {
			t.Fatal(second, final)
		}
		for _, e := range cut.History {
			got, service := get(id, url.Values{"revision": {e.Rev}})
			if string(encode(got)) != string(e.State) || service != "<"+base+">; rel=\"service\"" {
				t.Fatal(got, service)
			}
		}
		if _, err := h.get(httptest.NewRecorder(), id, nil, cut); err != (refusal{410, "resource-erased", ""}) {
			t.Fatal(err)
		}
		raw, _ = get("-/export", nil)
		if strings.Count(string(raw.([]byte)), "\n") != 2 {
			t.Fatal("export included retired resource")
		}
	}
}

func TestViewControls(t *testing.T) {
	for _, base := range []string{"http://localhost/", "http://localhost/v-bdp/"} {
		h := view{presentation: presentation{base: base}, installed: descriptors()}
		c := bdpbead.Cut{Epoch: "e"}
		w := httptest.NewRecorder()
		if _, err := h.get(w, "-/capabilities", nil, c); err != nil || w.Header().Get("Link") != "<"+base+">; rel=\"service\"" || len(w.Header().Values("Link")) != 1 {
			t.Error(w.Header(), err)
		}
		for _, epoch := range []string{"", "bad!", "é", strings.Repeat("a", 129)} {
			if _, err := h.get(w, "-/changes", url.Values{"epoch": {epoch}}, c); err != badInput {
				t.Errorf("epoch %q: %v", epoch, err)
			}
		}
		if _, err := h.get(w, "-/changes", url.Values{"epoch": {strings.Repeat("a_-1", 32)}, "after": {"10"}}, c); err != (refusal{410, "cursor-expired", ""}) {
			t.Error(err)
		}
		if _, err := h.get(w, "-/changes", url.Values{"epoch": {"e"}}, c); err != nil || w.Header().Get("BDP-Change-Epoch") != "e" {
			t.Error(w.Header(), err)
		}
		sel := url.Values{"select": {`{"expand":["definition"]}`}}
		if _, err := h.get(w, "sys/packages/core", sel, c); err != unsupported {
			t.Error("unadvertised expand", err)
		}
	}
}
func exerciseHandler(j *bdpbead.Journal, mount string) *live {
	leaf := testLeaf()
	return &live{view: view{presentation: presentation{base: "http://127.0.0.1:8080" + mount, next: map[string]window{}}, installed: leaf.installed}, journal: j, mount: mount, binding: leaf}
}
func TestCurrentRawTargets(t *testing.T) {
	for _, raw := range []string{"a/%2D", "a/%2d/-/call", "a/%2F", "a/%40", "a/%ff", "a//b", "a/%2E%2E", "%2D/list"} {
		if _, ok := resolvePath(raw); ok {
			t.Fatal(raw)
		}
	}
	for raw, want := range map[string]string{"a/%252D/-/call": "a/%2D/-/call", "a/b+z": "a/b+z", "bdp/notes": "bdp/notes", "-/list": "-/list"} {
		if got, ok := resolvePath(raw); !ok || got != want {
			t.Fatal(raw, got)
		}
	}
	for form, want := range map[bool]string{false: "r+1+&x=y%20", true: "r 1+&x=y%20"} {
		q, err := scalarQuery("revision=r+1%2B%26x=y%2520", form)
		if err != nil || q.Get("revision") != want {
			t.Fatal(form, q, err)
		}
		for _, bad := range []string{"x=a&%78=a", "%ff=1", "x=%", "x=%ff", "x=1&"} {
			if _, err = scalarQuery(bad, form); err == nil {
				t.Fatal(bad)
			}
		}
	}
}

func TestChangesFollow(t *testing.T) {
	testutil.RequireDoltBinary(t)
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run("mounted"+mount, func(t *testing.T) {
			j, err := bdpbead.OpenJournal(t.Context(), t.TempDir(), port, true)
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			h := exerciseHandler(j, mount)
			srv := httptest.NewUnstartedServer(h)
			h.base = "http://" + srv.Listener.Addr().String() + mount
			srv.Start()
			defer srv.Close()
			c := srv.Client()
			c.Timeout = 10 * time.Second
			open := func(query, resume string, status int) *http.Response {
				t.Helper()
				req, e := http.NewRequestWithContext(t.Context(), "GET", h.base+"-/changes?"+query, nil)
				if e != nil {
					t.Fatal(e)
				}
				req.Header.Set("Accept", eventMedia)
				if resume != "" {
					req.Header.Set("Last-Event-ID", resume)
				}
				res, e := c.Do(req)
				if e != nil {
					t.Fatal(e)
				}
				if res.StatusCode != status {
					res.Body.Close()
					t.Fatal(res.StatusCode, query, resume)
				}
				return res
			}
			for _, s := range []string{"a", ":2", "a:", "a:0:1", "a:-1"} {
				open("", s, 400).Body.Close()
			}
			open("epoch=bad!", "", 400).Body.Close()
			open("epoch=", "", 400).Body.Close()
			open("", "bad!:1", 400).Body.Close()
			open("after=1", "", 400).Body.Close()
			open("limit=0", "", 400).Body.Close()
			open("", "bad:1", 410).Body.Close()
			stream := open("limit=2", "", 200)
			defer stream.Body.Close()
			epoch := stream.Header.Get("BDP-Change-Epoch")
			if epoch == "" || stream.Header.Get("Content-Type") != eventMedia {
				t.Fatal(stream.Header)
			}
			for _, key := range []string{"a", "b"} {
				request := fmt.Sprintf(`{"arguments":{"authority":"urn:example:document","body":{"name":"Beta"},"requestedId":{"kind":"exact","value":"%s"},"type":"Document"}}`, key)
				res, e := c.Post(h.base+"sys/packages/core/create/-/call", "application/json", strings.NewReader(request))
				if e != nil {
					t.Fatal(e)
				}
				res.Body.Close()
				if res.StatusCode != 200 {
					t.Fatal(res.Status)
				}
			}
			check := func(res *http.Response, n int) string {
				data, e := io.ReadAll(res.Body)
				if e != nil || strings.Count(string(data), "\n\n") != n {
					t.Fatal(e, string(data))
				}
				return string(data)
			}
			both := check(stream, 2)
			resumed := open("limit=1&after=8&epoch=old", epoch+":1", 200)
			defer resumed.Body.Close()
			last := check(resumed, 1)
			if !strings.HasPrefix(both, "id: "+epoch+":1\ndata: {") || !strings.HasPrefix(last, "id: "+epoch+":2\ndata: {") || !strings.HasSuffix(both, last) {
				t.Fatal(both, last)
			}
			for _, tc := range []struct{ args, want string }{
				{"changes --follow --limit 2", both},
				{"core changes --follow --resume " + epoch + ":1 --limit 1", last},
				{"changes --epoch " + epoch + " --after 1 --limit 1 --output-format=sse", last},
			} {
				var out strings.Builder
				argv := append([]string{"--scope", h.base}, strings.Fields(tc.args)...)
				t.Log(argv)
				code, err := RunWorkspace(t.Context(), argv, strings.NewReader(""), &out)
				if code != 0 || err != nil || out.String() != tc.want {
					t.Fatal(code, err, out.String())
				}
			}
			// The reader must publish a complete event while the server is still waiting.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			reader, writer := io.Pipe()
			defer reader.Close()
			done := make(chan int, 1)
			go func() {
				code, _ := RunWorkspace(ctx, []string{"--scope", h.base, "changes", "--follow", "--resume", epoch + ":1"}, strings.NewReader(""), writer)
				_ = writer.Close()
				done <- code
			}()
			got := make([]byte, len(last))
			if _, err := io.ReadFull(reader, got); err != nil || string(got) != last || ctx.Err() != nil {
				t.Fatal(err, string(got))
			}
			cancel()
			if code := <-done; code != 5 {
				t.Fatal("interrupted follow", code)
			}

		})
	}
}

func TestProposedValueFault(t *testing.T) {
	testutil.RequireDoltBinary(t)
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run("mount"+mount, func(t *testing.T) {
			dir := t.TempDir()
			open := func(create bool) *bdpbead.Journal {
				j, e := bdpbead.OpenJournal(t.Context(), dir, port, create)
				if e != nil {
					t.Fatal(e)
				}
				return j
			}
			j := open(true)
			defer func() { j.Close() }()
			h := exerciseHandler(j, mount)
			check := func(n int) {
				t.Helper()
				err := j.Apply(t.Context(), true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
					if c.Ordinal != int64(n) || len(c.Heads) != n || len(c.History) != n {
						t.Errorf("ordinal %d heads %d history %d", c.Ordinal, len(c.Heads), len(c.History))
					}
					return nil, nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			serve := func(method, path string, body object, status int) (object, string) {
				t.Helper()
				r := httptest.NewRequest(method, h.base+path, strings.NewReader(string(encode(body))))
				r.URL.Scheme = ""
				r.URL.Host = ""
				r.Header.Set("Accept", jsonMedia)
				r.Header.Set("BDP-Version", wire811)
				r.Header.Set("Content-Type", jsonMedia)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("%s %d %s", path, w.Code, w.Body.String())
				}
				return unpack(w.Body.Bytes()), w.Header().Get("Content-Type")
			}
			const create = "sys/packages/core/create/-/call"
			a := object{"requestedId": object{"kind": "exact", "value": "item"}, "authority": testLeaf().authority, "body": object{"name": "x"}}
			request := object{"arguments": a}
			p, mt := serve("POST", create, request, 400)
			if p["code"] != "invalid-parameter" || mt != "application/problem+json" || p["outcome"] != nil {
				t.Fatal(p, mt)
			}
			check(0)
			a["type"] = "Document"
			for _, raw := range []string{`{}`, `{"name":null}`, `{"name":"x","count":null}`, `{"name":"x","count":false}`, `{"name":"x","count":1.5}`, `{"name":"x","extra":1}`} {
				a["body"] = unpack([]byte(raw))
				reply, media := serve("POST", create, request, 400)
				o := obj(reply["outcome"])
				problem := obj(o["problem"])
				if media != jsonMedia || !conforms("Reply", reply) || str(reply["callId"]) == "" || str(reply["cause"]) == "" || o["kind"] != "fault" || problem["code"] != "validation-failed" || problem["retry"] != "never" || problem["status"] != json.Number("400") {
					t.Error(raw, reply, media)
				}
				serve("GET", "item", nil, 404)
				check(0)
			}
			a["body"] = object{"name": "x"}
			reply, _ := serve("POST", create, request, 200)
			want := obj(obj(reply["outcome"])["value"])
			if string(encode(want["body"])) != `{"name":"x"}` {
				t.Fatal(want)
			}
			check(1)
			edit := object{"arguments": object{"target": object{"id": "item"}, "body": object{"kind": "merge", "value": object{"count": false}}}}
			fault, media := serve("POST", "sys/packages/core/update/-/call", edit, 400)
			if media != jsonMedia || !conforms("Reply", fault) || obj(obj(fault["outcome"])["problem"])["code"] != "validation-failed" {
				t.Fatal(fault, media)
			}
			check(1)
			j.Close()
			j = open(false)
			h.journal = j
			row, _ := serve("GET", "item", nil, 200)
			if string(encode(row)) != string(encode(want)) {
				t.Fatal(row, want)
			}
			check(1)
		})
	}
}

func TestCallPrecedence(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		h := exerciseHandler(nil, mount)
		for _, tc := range []struct {
			op, query, media, accept, data, meta, code string
			status                                     int
		}{
			{"invoke", "", "text/plain", "x", "", "", "method-not-allowed", 405},
			{"export", "", "text/plain", "x", "", "", "method-not-allowed", 405},
			{"create", "", "text/plain", "x", "{", "bad", "unsupported-media-type", 415},
			{"create", "", "application/json", "x", `{"arguments":{"x":1,"x":2}}`, "bad", "malformed-request", 400},
			{"create", "", "application/json", "application/json", `{"arguments":{"type":"Document"},"idempotencyKey":"a.b"}`, "", "malformed-request", 400},
			{"create", "", "application/json", "application/json", `{"arguments":{"type":"Document"},"idempotencyKey":"ab"}`, "", "capability-not-supported", 501},
			{"create", "", "application/json", "application/json", `{"arguments":{"type":"Document"},"outputFormat":"page"}`, "", "invalid-parameter", 400},
			{"create", "?bdp-page-size=0", "application/json", pageMedia, `{"arguments":{"type":"Document"},"outputFormat":"page"}`, "", "not-acceptable", 406},
		} {
			r := httptest.NewRequest("POST", mount+"sys/packages/core/"+tc.op+"/-/call"+tc.query, strings.NewReader(tc.data))
			r.Host = "127.0.0.1:8080"
			r.Header.Set("Content-Type", tc.media)
			r.Header.Set("Accept", tc.accept)
			if tc.meta != "" {
				r.Header.Set("BDP-Request-Metadata", tc.meta)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || unpack(w.Body.Bytes())["code"] != tc.code || w.Header().Get("Content-Type") != "application/problem+json" {
				t.Errorf("%s got %d %s", tc.code, w.Code, w.Body.String())
			}
		}
	}
}

func TestInstalledReadBindings(t *testing.T) {
	testutil.RequireDoltBinary(t)
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	for _, mount := range []string{"/", "/v-bdp/"} {
		j, err := bdpbead.OpenJournal(t.Context(), t.TempDir(), port, true)
		if err != nil {
			t.Fatal(err)
		}
		h := exerciseHandler(j, mount)
		call := func(op, query string, args object, status int) object {
			t.Helper()
			method, data := "GET", ""
			if args != nil {
				method = "POST"
				data = string(encode(object{"arguments": args}))
			}
			r := httptest.NewRequest(method, mount+"sys/packages/core/"+op+"/-/call"+query, strings.NewReader(data))
			r.Host = "127.0.0.1:8080"
			r.Header.Set("Accept", jsonMedia)
			if args != nil {
				r.Header.Set("Content-Type", jsonMedia)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			reply := unpack(w.Body.Bytes())
			if w.Code != status {
				t.Fatalf("%s %s got %d %s", method, op, w.Code, w.Body.String())
			}
			if status != 200 {
				if w.Header().Get("Content-Type") != "application/problem+json" || reply["outcome"] != nil {
					t.Fatal(reply)
				}
				return reply
			}
			if args != nil {
				if !conforms("Reply", reply) {
					t.Fatal(reply)
				}
				reply = obj(reply["outcome"])
			} else {
				for _, key := range []string{"BDP-Call-Id", "BDP-Cause"} {
					var v string
					if len(w.Header().Values(key)) != 1 || json.Unmarshal([]byte(w.Header().Get(key)), &v) != nil || v == "" {
						t.Fatal(key)
					}
				}
			}
			if reply["kind"] != "success" || !conforms(op+".success", reply["value"]) {
				t.Fatal(reply)
			}
			return reply
		}
		first := obj(call("create", "", object{"requestedId": object{"kind": "exact", "value": "a"}, "type": "Document", "body": object{"name": "test"}}, 200)["value"])
		for _, list := range []object{call("list", "?limit=1", nil, 200), call("list", "", object{"limit": 1}, 200)} {
			if string(encode(list["value"])) != string(encode([]object{first})) {
				t.Fatal(list)
			}
		}
		rid := object{"id": "a"}
		call("show", "?target=a", nil, 200)
		call("show", "", object{"target": rid}, 200)
		call("invoke", "", object{}, 405)
		del := obj(call("delete", "", object{"target": rid, "dryRun": false, "cascade": false}, 200)["value"])
		dead := obj(del["affected"].([]any)[0])
		for _, pin := range []object{obj(first["id"]), dead} {
			get := call("show", "?target=a%40"+str(pin["rev"]), nil, 200)
			post := call("show", "", object{"target": pin}, 200)
			if string(encode(get)) != string(encode(post)) || string(encode(obj(get["value"])["id"])) != string(encode(pin)) {
				t.Fatal(get, post)
			}
		}
		call("show", "?target=a", nil, 410)
		call("show", "", object{"target": rid}, 410)
		call("show", "?target=a%40unavailable", nil, 404)
		// This synthetic leaf supplies a name-only Package and an unpinned type for
		// the resolver. Give both a local identity before exposing system rows.
		for _, row := range h.installed {
			if obj(row["body"])["packageAuthority"] != "urn:example:document" {
				continue
			}
			if row["type"] == "Package" {
				row["id"] = object{"id": "sys/packages/example", "rev": "p1"}
			} else {
				row["id"] = object{"id": "sys/packages/example/Document", "rev": "t1"}
			}
		}
		srv := httptest.NewUnstartedServer(h)
		h.base = "http://" + srv.Listener.Addr().String() + mount
		srv.Start()
		t.Cleanup(srv.Close)
		for _, pin := range []object{obj(first["id"]), dead} {
			for _, command := range []string{"show", "core show"} {
				argv := append([]string{"--scope", h.base}, strings.Fields(command)...)
				argv = append(argv, "a@"+str(pin["rev"]), "--select", `{"include":[]}`)
				var out strings.Builder
				code, e := RunWorkspace(t.Context(), argv, strings.NewReader(""), &out)
				t.Log(argv, code)
				selected := unpack([]byte(out.String()))
				if command == "core show" {
					selected = obj(obj(selected["outcome"])["value"])
				}
				if code != 0 || e != nil || !hasOnly(selected, "id type") || selected["type"] != "Document" || obj(selected["id"])["rev"] != pin["rev"] {
					t.Fatal(e, out.String())
				}
			}
		}
		for _, command := range []string{"show a@" + str(dead["rev"]), "core show --get a@" + str(obj(first["id"])["rev"]), "core list", "list", "types", "operations", "list --include-system --page-size 1", "core list --include-system --page-size 1"} {
			argv := append([]string{"--output-format", "markdown", "--scope", h.base}, strings.Fields(command)...)
			var out strings.Builder
			code, e := RunWorkspace(t.Context(), argv, strings.NewReader(""), &out)
			t.Log(argv, code)
			if code != 0 || e != nil || !strings.HasPrefix(out.String(), "---\n") {
				t.Fatal(e, out.String())
			}
		}
		srv.Close()
		j.Close()
	}
}

func TestRefuseBeforeDispatch(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		h := exerciseHandler(nil, mount)
		for _, tc := range []struct {
			method, path, code string
			body               io.Reader
			status             int
		}{
			{"GET", "sys/packages/core/show/-/call?target=a", "invalid-parameter", strings.NewReader("x"), 400},
			{"POST", "a/-/unknown", "resource-not-found", nil, 404},
			{"POST", "-/unknown", "resource-not-found", nil, 404},
			{"POST", "sys/packages/core/create/-/call", "malformed-request", io.MultiReader(strings.NewReader("{"), iotest.ErrReader(io.ErrUnexpectedEOF)), 400},
			{"POST", "sys/packages/core/create/-/call", "request-too-large", strings.NewReader(strings.Repeat("x", (8<<20)+1)), 413},
		} {
			r := httptest.NewRequest(tc.method, mount+tc.path, tc.body)
			r.Host = "127.0.0.1:8080"
			r.Header.Set("Content-Type", jsonMedia)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || unpack(w.Body.Bytes())["code"] != tc.code {
				t.Errorf("%s %s got %d %s", tc.method, tc.path, w.Code, w.Body.String())
			}
		}
	}
}

func TestFollowEpochBoundary(t *testing.T) {
	testutil.RequireDoltBinary(t)
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	open := func() *bdpbead.Journal {
		j, err := bdpbead.OpenJournal(t.Context(), t.TempDir(), port, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(j.Close)
		return j
	}
	empty, replacement := open(), open()
	if err := replacement.Apply(t.Context(), true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
		b := batch{cut: c, binding: testLeaf()}
		_, e := b.mutate("create", object{"type": "Document", "body": object{"name": "replacement"}})
		return b.finish(), e
	}); err != nil {
		t.Fatal(err)
	}
	h := exerciseHandler(empty, "/")
	srv := httptest.NewUnstartedServer(h)
	h.base = "http://" + srv.Listener.Addr().String() + "/"
	srv.Start()
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 5 * time.Second
	r, _ := http.NewRequestWithContext(t.Context(), "GET", h.base+"-/changes?limit=1", nil)
	r.Header.Set("Accept", eventMedia)
	res, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("BDP-Change-Epoch") == "" {
		t.Fatal(res.Status)
	}
	h.mu.Lock()
	h.journal = replacement
	close(h.committed)
	h.committed = nil
	h.mu.Unlock()
	data, e := io.ReadAll(res.Body)
	if e != io.ErrUnexpectedEOF || len(data) != 0 {
		t.Fatalf("log replacement leaked %q, err %v", data, e)
	}
}

func sampleCatalog() []object {
	rows := descriptors()
	model := member("sys/packages/model")
	auth := str(obj(model["body"])["packageAuthority"])
	const a = "urn:example:sample"
	doc := fmt.Sprintf("---\npackage: sample\nversion: 1.0.0\nauthority: %s\nimports:\n  model:\n    authority: %s\n    version: %s\nbeadTypes:\n  Card:\n    refines: model.Bead\n    properties:\n      name: {type: string}\n      size: {type: model.integer, optional: true}\n---\n", a, auth, obj(model["body"])["version"])
	add := func(id, kind string, body object) object {
		body["packageAuthority"] = a
		r := object{"id": object{"id": id}, "type": kind, "authority": auth, "storageClass": "intrinsic", "body": body}
		if kind != "BeadType" {
			delete(r, "storageClass")
		}
		obj(r["id"])["rev"] = extensionRevision(r)
		rows = append(rows, r)
		return r
	}
	def := add("sys/definitions/"+shaHex([]byte(doc)), "PackageDefinition", object{"document": doc})
	parent := object{"authority": auth, "memberName": "Bead"}
	const text = `{"type":"object","properties":{"name":{"type":"string"},"size":{"type":"integer"}},"required":["name"],"additionalProperties":false,"$defs":{}}`
	leaf := add("sys/packages/sample/Card", "BeadType", object{"memberName": "Card", "definition": def["id"], "supertypes": []any{parent}, "refines": object{"kind": "type-ref", "id": parent}, "bodySchema": object{"kind": "json-type", "jsonSchema": object{"kind": "inline", "text": text}}})
	add("sys/packages/sample", "Package", object{"name": "sample", "version": "1.0.0", "definition": def["id"], "imports": object{"model": model["id"]}, "members": object{"Card": object{"id": rowID(leaf)}}})
	return rows
}

func TestCatalogActivation(t *testing.T) {
	raw, _ := json.Marshal(sampleCatalog())
	leaf, err := activate(raw, shaHex(raw))
	if err != nil || !leaf.bound() || leaf.name != "Card" {
		t.Fatal("approved catalog", err)
	}
	for _, body := range []string{`{"name":"x"}`, `{"name":"x","size":0}`, `{"name":"","size":9007199254740993}`, `{"name":"x","size":1.0}`} {
		if !leaf.accepts(unpack([]byte(body))) {
			t.Fatal(body)
		}
	}
	for _, body := range []string{`{}`, `{"name":null}`, `{"name":"x","size":0.2}`, `{"name":"x","extra":false}`} {
		if leaf.accepts(unpack([]byte(body))) {
			t.Fatal(body)
		}
	}
	for _, digest := range []string{"", shaHex(catalog)} {
		if _, err := activate(raw, digest); err == nil {
			t.Fatal("unexpected digest")
		}
	}
	for _, change := range []string{"pin", "validator", "import", "binding", "document", "embedded", "duplicate", "missing", "authority"} {
		rows := sampleCatalog()
		n := len(rows)
		pkg, typ, def := rows[n-1], rows[n-2], rows[n-3]
		pb := obj(pkg["body"])
		switch change {
		case "pin":
			obj(typ["id"])["rev"] = "wrong"
		case "validator":
			inline := obj(obj(obj(typ["body"])["bodySchema"])["jsonSchema"])
			inline["text"] = strings.Replace(str(inline["text"]), "integer", "string", 1)
		case "import":
			obj(obj(pb["imports"])["model"])["rev"] = "old"
		case "binding":
			obj(obj(pb["members"])["Card"])["id"] = "other"
		case "document":
			obj(def["body"])["document"] = "changed"
		case "embedded":
			rows[0]["authority"] = "urn:other"
		case "duplicate":
			rows[0] = typ
		case "missing":
			rows = rows[1:]
		case "authority":
			pb["packageAuthority"] = "urn:other"
		}
		if change != "pin" {
			for _, r := range []object{def, typ, pkg} {
				obj(r["id"])["rev"] = extensionRevision(r)
			}
		}
		data, _ := json.Marshal(rows)
		for _, digest := range []string{shaHex(raw), shaHex(data)} {
			if _, err := activate(data, digest); err == nil {
				t.Fatal(change)
			}
		}
	}
}

func TestExplicitWorkspaceStart(t *testing.T) {
	testutil.RequireDoltBinary(t)
	port := strconv.Itoa(testutil.StartDoltSQLServer(t, t.TempDir()))
	path := filepath.Join(t.TempDir(), "catalog.json")
	t.Chdir(t.TempDir())
	t.Setenv("BEADS_DOLT_PASSWORD", "")
	t.Setenv("BEADS_DOLT_SERVER_SOCKET", "")
	t.Setenv("BD_RC811_CATALOG", path)
	raw := encode(sampleCatalog())
	set := func(data []byte, digest string) {
		t.Helper()
		if e := os.WriteFile(path, data, 0600); e != nil {
			t.Fatal(e)
		}
		t.Setenv("BD_RC811_CATALOG_SHA256", digest)
	}
	check := func(want int, args ...string) {
		t.Helper()
		var out strings.Builder
		code, e := startWorkspace(t.Context(), args, &out)
		if code != want || (code == 0) != (e == nil) || out.Len() != 0 {
			t.Fatal(args, code, e, out.String())
		}
	}
	initArgs := []string{"init", port, "--confirm"}
	serveArgs := []string{"serve", port, "/", "--confirm"}
	set(raw, "")
	check(1, initArgs...)
	set(raw, shaHex(raw))
	check(1, "init", port)
	check(1, "serve", port, "/other/", "--confirm")
	check(5, serveArgs...)
	check(0, initArgs...)
	check(5, initArgs...)
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run("restart"+mount, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			r, w := io.Pipe()
			done := make(chan error, 1)
			go func() {
				_, e := startWorkspace(ctx, []string{"serve", port, mount, "--confirm"}, w)
				_ = w.CloseWithError(e)
				done <- e
			}()
			defer func() {
				cancel()
				if e := <-done; e != nil {
					t.Error(e)
				}
			}()
			line, e := bufio.NewReader(r).ReadString('\n')
			if e != nil {
				t.Fatal(e)
			}
			base := strings.TrimSpace(line)
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
			if mount == "/" {
				const req = `{"arguments":{"requestedId":{"kind":"exact","value":"a"},"type":"Card","body":{"name":"Alpha","size":0}}}`
				res, e := client.Post(base+"sys/packages/core/create/-/call", "application/json", strings.NewReader(req))
				if e != nil {
					t.Fatal(e)
				}
				data, e := io.ReadAll(res.Body)
				res.Body.Close()
				if e != nil || res.StatusCode != 200 {
					t.Fatal(e, res.StatusCode, string(data))
				}
			}
			read := func(path, accept string) string {
				t.Helper()
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Accept", accept)
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				data, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != 200 {
					t.Fatalf("%s: %d %v", path, response.StatusCode, err)
				}
				return strings.TrimSpace(string(data))
			}
			lines := strings.Split(read("-/export", linesMedia), "\n")
			if len(lines) != 9 {
				t.Fatalf("export contains %d rows, want six protected and a", len(lines)-2)
			}
			events := strings.Split(read("-/changes", linesMedia), "\n")
			if len(events) != 7 {
				t.Fatal("installation events", len(events))
			}
			saved := map[string]object{}
			for _, line := range lines[1:8] {
				r := unpack([]byte(line))
				saved[rowID(r)] = r
			}
			txn := str(unpack([]byte(events[0]))["transaction"])
			for i, line := range events[:6] {
				ev := unpack([]byte(line))
				r := obj(ev["representation"])
				id := rowID(r)
				if txn == "" || ev["transaction"] != txn || ev["lastInTransaction"] != (i == 5) || ev["ordinal"] != json.Number(strconv.Itoa(i+1)) || !strings.HasPrefix(id, "sys/") || string(encode(saved[id])) != string(encode(r)) || r["createdAt"] == nil || r["storageClass"] != nil {
					t.Fatal("incorrect installation event", i, id)
				}
				delete(saved, id)
				pin := str(obj(r["id"])["rev"])
				for _, path := range []string{id, id + "?revision=" + pin} {
					if string(encode(unpack([]byte(read(path, jsonMedia))))) != string(encode(r)) {
						t.Fatal("point mismatch", path)
					}
				}
				var versions []object
				if json.Unmarshal([]byte(read(id+"/-/revisions", jsonMedia)), &versions) != nil || len(versions) != 1 || string(encode(versions[0])) != string(encode(r)) {
					t.Fatal("history mismatch", id)
				}
			}
			if len(saved) != 1 || saved["a"] == nil {
				t.Fatal("unexpected backup")
			}
			for _, id := range []string{"sys/packages/sample/Card", "a"} {
				request, e := http.NewRequestWithContext(ctx, http.MethodGet, base+id, nil)
				if e != nil {
					t.Fatal(e)
				}
				request.Header.Set("Accept", "application/json")
				res, e := client.Do(request)
				if e != nil {
					t.Fatal(e)
				}
				data, e := io.ReadAll(res.Body)
				res.Body.Close()
				row := unpack(data)
				if e != nil || res.StatusCode != 200 || rowID(row) != id || id == "a" && obj(row["body"])["size"] != json.Number("0") {
					t.Fatal(e, res.StatusCode, string(data))
				}
			}
		})
		if mount == "/" {
			set(raw, "")
			check(1, serveArgs...)
			set(raw, shaHex(catalog))
			check(5, serveArgs...)
			changed := append(raw, '\n')
			set(changed, shaHex(changed))
			check(5, serveArgs...)
			set(raw, shaHex(raw))
		}
	}
}

func TestWorkspaceReads(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"missing-types", "missing-operations", "missing-storage", "over", "size", "ceiling", "exhausted", "zero", "resume", "scope", "valid", "foreign", "duplicate", "late", "empty", "empty-next", "501", "502", "legacy"} {
			t.Run(mount+mode, func(t *testing.T) {
				var seen atomic.Int32
				wire := wire811
				if mode == "legacy" {
					wire = Version
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					seen.Add(1)
					if r.Method != "GET" || r.Header.Get("BDP-Version") != wire {
						t.Error(r.Method, r.Header)
					}
					w.Header().Set("BDP-Version", wire)
					switch r.URL.Path {
					case mount:
						send(w, 200, jsonMedia, object{"version": wire, "about": "é"})
					case mount + "-/capabilities":
						caps := caps81()
						switch mode {
						case "missing-storage":
							delete(obj(caps["scope"]), "storageClasses")
						case "missing-types", "missing-operations":
							delete(obj(caps["intrinsics"]), strings.TrimPrefix(mode, "missing-"))
						case "ceiling":
							obj(caps["pages"])["maxPageSize"] = 1
						}
						send(w, 200, jsonMedia, caps)
					case mount + "-/list", mount + "-/pages/key":
						if mode == "501" || mode == "502" || mode == "legacy" {
							status := 502
							if mode == "501" {
								status = 501
							}
							problem(w, status, "capability-not-supported")
							return
						}
						base := "http://" + r.Host + mount
						row := object{"id": object{"scope": base, "id": "a", "rev": "v1"}, "type": "Card", "body": json.Number("9007199254740993")}
						switch mode {
						case "over", "zero", "exhausted", "size", "ceiling", "resume":
							rows := []object{row, {"id": object{"id": "b", "rev": "v2"}, "type": "Card", "body": false}}
							if mode == "over" || mode == "zero" {
								send(w, 200, jsonMedia, rows)
								return
							}
							if mode == "exhausted" || mode == "resume" {
								rows = rows[:1]
							}
							send(w, 200, pageMedia, object{"items": rows, "next": base + "-/pages/key2"})
							return
						case "duplicate":
							w.Header().Set("Content-Type", jsonMedia)
							_, _ = io.WriteString(w, `[{"id":{"id":"a","id":"b"},"type":"Card","body":false}]`)
							return
						case "foreign":
							obj(row["id"])["scope"] = "https://example.invalid/"
						case "late":
							send(w, 200, jsonMedia, []object{row, {"id": object{"id": "b"}, "type": "Card", "body": nil}})
							return
						case "empty", "empty-next":
							page := object{"items": []any{}}
							if mode == "empty-next" {
								page["next"] = base + "-/pages/key"
							}
							send(w, 200, pageMedia, page)
							return
						}
						send(w, 200, jsonMedia, []object{row})
					default:
						t.Error(r.URL)
					}
				}))
				defer srv.Close()
				args := []string{"--scope", srv.URL + mount, "list"}
				count := int32(3)
				want := 0
				switch mode {
				case "missing-storage", "missing-types", "missing-operations":
					args[2] = "scope"
					count = 2
					want = 5
				case "over":
					args = append(args, "--limit", "1")
					want = 5
				case "zero":
					args = append(args, "--limit", "0")
				case "size":
					args = append(args, "--page-size", "1")
					want = 5
				case "ceiling":
					args = append(args, "--page-size", "3")
					want = 5
				case "exhausted":
					args = append(args, "--limit", "1", "--page-size", "1")
					want = 5
				case "resume":
					args[2] = "page"
					args = append(args, srv.URL+mount+"-/pages/key")
				case "scope":
					args[2] = "scope"
					count = 2
				case "foreign", "duplicate", "late", "502":
					want = 5
				case "501":
					want = 3
				case "legacy":
					want = 4
				case "empty", "empty-next":
					args = append(args, "--page-size", "1")
					if mode == "empty-next" {
						want = 5
					}
				}
				var out strings.Builder
				code, e := runWire(t.Context(), wire, args, &out)
				if code != want || seen.Load() != count {
					t.Fatal(code, e, seen.Load(), out.String())
				}
				if mode == "scope" {
					v := unpack([]byte(out.String()))
					if obj(v["service"])["about"] != "é" || obj(v["capabilities"])["scope"] == nil {
						t.Fatal(out.String())
					}
				}
				if mode == "valid" && !strings.Contains(out.String(), "9007199254740993") {
					t.Fatal(out.String())
				}
				if want == 5 && mode != "502" && (out.Len() != 0 || e == nil) {
					t.Fatal(out.String(), e)
				}
			})
		}
	}
}

func TestScopeBindings(t *testing.T) {
	r := member("sys/packages/core/create")
	r["id"] = object{"id": "custom/create", "rev": "r1"}
	base := "http://127.0.0.1:1234/"
	f := filepath.Join(t.TempDir(), "bindings.json")
	write := func() {
		t.Helper()
		if e := os.WriteFile(f, encode(object{"scope": base, "manifest": manifest81, "operations": []object{r}}), 0600); e != nil {
			t.Fatal(e)
		}
	}
	write()
	bindings, e := loadBindings(f, base, "")
	if e != nil || rowID(bindings.operations["create"]) != "custom/create" {
		t.Fatal(e)
	}
	if _, e = loadBindings(f, base+"v-bdp/", ""); e == nil {
		t.Fatal("wrong scope")
	}
	obj(r["body"])["signature"] = object{}
	write()
	if _, e = loadBindings(f, base, ""); e == nil {
		t.Fatal("unverified signature")
	}
}

func TestVerifiedCoreAddress(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"match", "source", "source-bad-point", "source-wrong-import", "source-bad-index", "template-only", "inconsistent-time", "other-time", "bad-creation", "wrong-import", "tokens", "alias", "wrong-kind", "unrelated", "computed", "duplicate", "changed-point", "changed-pin", "changed-type", "changed-operation", "stale-digest"} {
			t.Run(mount+mode, func(t *testing.T) {
				rows := descriptors()
				source := strings.HasPrefix(mode, "source")
				if source {
					sourceDocuments(t, rows)
				}
				var ops, types []object
				points := map[string]object{}
				for _, r := range rows {
					points[rowID(r)] = r
					switch r["type"] {
					case "Operation":
						ops = append(ops, r)
					case "BeadType":
						types = append(types, r)
					default:
						continue
					}
					if mode == "computed" || source {
						delete(obj(r["id"]), "rev")
					}
				}
				if mode == "tokens" {
					for i, v := range []string{"r 1", "r+1", "r%201"} {
						obj(types[i]["id"])["rev"] = v
					}
				}
				var count atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					count.Add(1)
					if r.Method != "GET" || r.Header.Get("BDP-Version") != wire811 || !strings.HasPrefix(r.URL.Path, mount) {
						t.Error(r.Method, r.URL)
					}
					w.Header().Set("BDP-Version", wire811)
					id := strings.TrimPrefix(r.URL.Path, mount)
					switch id {
					case "-/operations":
						if mode == "duplicate" {
							ops = append(ops, ops[0])
						}
						if mode == "changed-operation" {
							obj(ops[0]["body"])["safe"] = "wrong"
						}
						send(w, 200, jsonMedia, ops)
					case "-/types":
						if mode == "alias" || mode == "wrong-kind" || mode == "unrelated" {
							extra := unpack(encode(types[0]))
							obj(extra["id"])["id"] = "other"
							if mode != "alias" {
								obj(extra["body"])["packageAuthority"] = "urn:example:other"
							}
							if mode == "wrong-kind" {
								obj(extra["id"])["id"] = rowID(ops[0])
							}
							types = append(types, extra)
						}
						if mode == "changed-type" || mode == "source-bad-index" {
							types = types[1:]
						}
						send(w, 200, jsonMedia, types)
					default:
						row := points[id]
						if row == nil {
							t.Error(id)
						}
						q, err := scalarQuery(r.URL.RawQuery, false)
						if err != nil {
							t.Error(err)
						}
						pin := q.Has("revision")
						if pin && (q.Get("revision") == "" || q.Get("revision") != obj(row["id"])["rev"]) {
							t.Error(r.URL)
						}
						if protected(row) && mode != "template-only" {
							at := "2026-01-01T00:00:00Z"
							if mode == "inconsistent-time" && pin || mode == "other-time" && id == "sys/packages/core" {
								at = "2026-01-02T00:00:00Z"
							}
							row = unpack(encode(row))
							row["createdAt"] = at
							row["provenance"] = object{"inception": "create", "committedAt": at, "principals": []any{}, "creation": object{"principals": []any{}, "committedAt": at}}
							if mode == "bad-creation" {
								delete(obj(row["provenance"]), "creation")
							}
							if (mode == "wrong-import" || mode == "source-wrong-import") && id == "sys/packages/core" {
								obj(obj(obj(row["body"])["imports"])["model"])["rev"] = "substitute"
							}
						}
						if mode == "changed-pin" && pin || mode == "changed-point" && !pin || mode == "source-bad-point" && id == "sys/packages/core/list" {
							row = object{}
						}
						send(w, 200, jsonMedia, row)
					}
				}))
				defer srv.Close()
				base := srv.URL + mount
				p := filepath.Join(t.TempDir(), "map.json")
				data := encode(object{"scope": base, "manifest": manifest81, "installation": rows})
				if err := os.WriteFile(p, data, 0600); err != nil {
					t.Fatal(err)
				}
				digest := shaHex(data)
				if mode == "stale-digest" {
					digest = shaHex(catalog)
				}
				b, err := loadBindings(p, base, digest)
				if mode == "stale-digest" {
					if err == nil || count.Load() != 0 {
						t.Fatal(err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				path, code, e := resolveCore(t.Context(), srv.Client(), base, "list", b)
				if mode == "tokens" || mode == "unrelated" || mode == "match" || mode == "computed" || mode == "source" {
					expected := int32(54)
					if mode == "computed" || source {
						expected = 32
					}
					if path != "sys/packages/core/list/-/call" || code != 0 || e != nil || count.Load() != expected {
						t.Fatal(path, code, e, count.Load())
					}
				} else if code != 5 || e == nil || path != "" {
					t.Fatal(path, code, e)
				}
			})
		}
	}
}

func TestIntrinsicRevisionTokens(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		h := presentation{base: "http://127.0.0.1:9000" + mount}
		for raw, want := range map[string]string{"r 1": "r%201", "r+1": "r%2B1", "r%201": "r%25201"} {
			if got := h.markdownRef(object{"id": "a", "rev": raw}); got != "[a]("+h.base+"a?revision="+want+")" {
				t.Fatal(got)
			}
		}
	}
}

func TestReadWindows(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"valid", "duplicate", "foreign", "live-null", "empty", "repeat", "wrong-path", "version", "no-pin", "no-body", "retired-live"} {
			t.Run(mount+mode, func(t *testing.T) {
				calls := atomic.Int32{}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) > 1 || r.Method != "GET" || r.RequestURI != mount+"a/-/revisions?after=k%2B1" || r.Header.Get("BDP-Version") != wire811 {
						t.Error(r.RequestURI)
					}
					w.Header().Set("BDP-Version", wire811)
					row := object{"id": object{"id": "a", "rev": "r2"}, "type": "Note", "body": nil, "retired": true}
					switch mode {
					case "duplicate":
						obj(row["id"])["rev"] = "r1"
					case "foreign":
						obj(row["id"])["scope"] = "http://elsewhere/"
					case "live-null":
						delete(row, "retired")
					case "empty":
						send(w, 200, jsonMedia, []object{})
						return
					case "repeat":
						w.Header().Set("Link", `<?after=k%2B1>; rel="next"`)
					case "version":
						w.Header().Add("BDP-Version", wire811)
					case "no-pin":
						delete(obj(row["id"]), "rev")
					case "no-body":
						delete(row, "body")
					case "retired-live":
						row["body"] = false
					}
					send(w, 200, jsonMedia, []object{row})
				}))
				defer srv.Close()
				base := srv.URL + mount
				first, err := url.Parse(base + "a/-/revisions")
				if err != nil {
					t.Fatal(err)
				}
				h := http.Header{}
				h.Set("Link", `<?after=k%2B1>; rel="next"`)
				if mode == "wrong-path" {
					h.Set("Link", `</other?after=k%2B1>; rel="next"`)
				}
				data, err := revisionWalk(t.Context(), srv.Client(), base, first, "a", h, []byte(`[{"id":{"id":"a","rev":"r1"},"type":"Note","body":9007199254740993}]`))
				if (mode == "valid") != (err == nil) || err != nil && len(data) != 0 || err == nil && (!strings.Contains(string(data), "9007199254740993") || !strings.Contains(string(data), "r2")) {
					t.Fatal(string(data), err)
				}
				if (mode == "wrong-path") != (calls.Load() == 0) {
					t.Fatal(calls.Load())
				}
			})
		}
	}
}

func TestReadShowPins(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"valid", "stale", "foreign", "null", "reusable", "reusable-pin", "missing", "computed", "durable"} {
			t.Run(mount+mode, func(t *testing.T) {
				var n atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("BDP-Version", wire811)
					n.Add(1)
					switch r.URL.Path {
					case mount:
						send(w, 200, jsonMedia, object{"version": wire811})
					case mount + "-/capabilities":
						caps := caps81()
						if strings.HasPrefix(mode, "reusable") {
							caps["scope"] = object{"storageClasses": []string{"durable"}, "revisionModel": "unversioned", "idModel": "reusable", "provenance": false}
							delete(obj(caps["intrinsics"]), "revisions")
						}
						send(w, 200, jsonMedia, caps)
					case mount + "a":
						send(w, 200, jsonMedia, object{"id": object{"id": "a", "rev": "a1"}, "type": "Note", "body": false})
					case mount + "b":
						row := object{"id": object{"id": "b", "rev": "r 1"}, "type": "Note", "body": 0}
						if mode == "computed" || mode == "durable" {
							delete(obj(row["id"]), "rev")
							row["type"] = "Operation"
							row["storageClass"] = "intrinsic"
							if mode == "durable" {
								row["storageClass"] = "durable"
							}
						} else if !strings.HasPrefix(mode, "reusable") && r.URL.RawQuery != "revision=r%201" {
							t.Error(r.RequestURI)
						}
						switch mode {
						case "reusable":
							delete(obj(row["id"]), "rev")
						case "stale":
							obj(row["id"])["rev"] = "r+1"
						case "foreign":
							obj(row["id"])["scope"] = "http://elsewhere/"
						case "null":
							row["body"] = nil
						case "missing":
							delete(row, "body")
						}
						send(w, 200, jsonMedia, row)
					default:
						t.Error(r.RequestURI)
					}
				}))
				defer srv.Close()
				args := []string{"a", "b@r 1"}
				if strings.HasPrefix(mode, "reusable") || mode == "computed" || mode == "durable" {
					args = []string{"b"}
				}
				var out strings.Builder
				code, e := showMany(t.Context(), srv.URL+mount, args, &out, "", "")
				valid := mode == "valid" || mode == "reusable" || mode == "computed"
				if valid != (code == 0 && e == nil) || !valid && (code != 5 || out.Len() != 0) || valid && !strings.Contains(out.String(), `"body":0`) || int(n.Load()) != 2+len(args) {
					t.Fatal(code, e, out.String(), n.Load())
				}
			})
		}
	}
}

func TestFiniteWorkspaceFiles(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run(mount, func(t *testing.T) {
			base := "http://127.0.0.1:9000" + mount
			res := &http.Response{ProtoMajor: 1, ContentLength: -1, TransferEncoding: []string{"chunked"}, Header: http.Header{}}
			row := `{"id":{"id":"a","rev":"r"},"type":"Note","body":9007199254740993}`
			open := `{"kind":"export-begin","cursor":"c","scope":"` + base + `","changeEpoch":"e","changeOrdinal":8}` + "\n"
			end := `{"kind":"export-end","count":1}` + "\n"
			file := open + row + "\n" + end
			res.Header.Set("Link", `<a,b>; title="a; b, rel=next"; rel=alternate`)
			valid := func(s string) bool { return checkBackup(base, res, []byte(s), true, true) }
			if !valid(file) || !valid(open+strings.Replace(end, "1", "0", 1)) {
				t.Fatal("intact")
			}
			for _, bad := range []string{file[:len(file)-1], open + row + "\n", strings.Replace(file, "count\":1", "count\":2", 1), strings.Replace(file, `,"changeOrdinal":8`, "", 1), strings.Replace(file, base, "http://other/", 1), strings.Replace(file, "9007199254740993", "null", 1), open + row + "\n" + row + "\n" + strings.Replace(end, "1", "2", 1)} {
				if valid(bad) {
					t.Fatal(bad)
				}
			}
			res.Header.Add("Link", `<a>; rel="alternate", <b>; rel="prev NEXT"`)
			if valid(file) {
				t.Fatal("contradictory link")
			}
			res.Header.Del("Link")
			res.Header.Set("BDP-Change-Epoch", "e")
			event := `{"epoch":"e","ordinal":8,"transaction":"tx","lastInTransaction":true,"at":"2026-01-02T03:04:05Z","kind":"created","subject":{"id":"a","rev":"r"},"representation":` + row + "}\n"
			good := func(s string) bool { return checkChanges(base, res, []byte(s), "e", 4, true) }
			if !good("") || !good(event) || !good(event+strings.Replace(event, "ordinal\":8", "ordinal\":10", 1)) {
				t.Fatal("valid events")
			}
			for _, bad := range []string{event + event, event[:len(event)-1], event + "{}\n", strings.Replace(event, `"rev":"r"`, `"rev":"wrong"`, 1), strings.Replace(event, `"epoch":"e"`, `"epoch":"x"`, 1), strings.Replace(event, `"id":"a"`, `"scope":"http://other/","id":"a"`, 1), strings.Replace(event, "ordinal\":8", "ordinal\":4", 1)} {
				if good(bad) {
					t.Fatal(bad)
				}
			}
			res.Header.Add("BDP-Change-Epoch", "e")
			if good("") {
				t.Fatal("repeated epoch")
			}
			res.Header.Set("BDP-Change-Epoch", "e")
			res.TransferEncoding = nil
			if valid(file) || good("") {
				t.Fatal("close delimited")
			}
			res.ContentLength = int64(len(file))
			if !valid(file) || good(event) {
				t.Fatal("wrong length handling")
			}
		})
	}
}

func TestWorkspacePlan(t *testing.T) {
	for _, test := range []struct{ op, args, method, path string }{
		{"create", "--type Note --id demo --body 9007199254740993 --confirm", "POST", ""},
		{"create", "--type Note --confirm", "POST", ""},
		{"create", "--type Note --body 0", "", ""},
		{"create", "--type Note --body 0 --body 1 --confirm", "", ""},
		{"update", "demo --body {\"kind\":\"replace\",\"value\":false} --confirm", "POST", ""},
		{"update", "demo@r --confirm", "", ""},
		{"update", "demo --if-revision a --if-revision b --confirm", "", ""},
		{"delete", "demo", "POST", ""},
		{"delete", "demo --dry-run=false", "", ""},
		{"delete", "demo --dry-run=false --confirm", "POST", ""},
		{"delete", "demo@r --dry-run=false --confirm", "", ""},
		{"list", "--get --limit 1", "GET", "?limit=1"},
		{"list", "--get --select {}", "", ""},
		{"list", "--confirm", "", ""},
		{"show", "--get demo@r+1", "GET", "?target=demo%40r%2B1"},
		{"changes", "--epoch a --after -1", "", ""},
		{"changes", "--epoch a --after 2", "GET", "-/changes?epoch=a&after=2"},
		{"revisions", "demo", "GET", "demo/-/revisions"},
		{"import", "--commit --conflict skip", "POST", "-/import?dryRun=false&conflict=skip"},
		{"import", "", "", ""},
		{"export", "", "GET", "-/export"},
	} {
		t.Run(test.op+" "+test.args, func(t *testing.T) {
			args := strings.Fields(test.args)
			safe := len(args) > 0 && args[0] == "--get"
			if safe {
				args = args[1:]
			}
			c, e := planWorkspace("http://127.0.0.1:8080/", "core-"+test.op, "", args, safe, strings.NewReader("data"))
			if (e == nil) != (test.method != "") || c.method != test.method || c.path != test.path {
				t.Fatal(c, e)
			}
			if test.op == "delete" && test.args == "demo" && obj(unpack(c.payload)["arguments"])["dryRun"] != true {
				t.Fatal("implicit commit")
			}
			if strings.Contains(test.args, "9007199254740993") && obj(unpack(c.payload)["arguments"])["body"] != json.Number("9007199254740993") {
				t.Fatal(string(c.payload))
			}
		})
	}
}

func TestPlanMissingOperand(t *testing.T) {
	for _, tc := range []struct {
		op, args string
		ok       bool
	}{
		{"core-show", "--target", false}, {"core-show", "--target --target", false}, {"core-show", "--target --get", false}, {"core-show", "--target -a", true},
		{"core-invoke", "--confirm --confirm", false}, {"core-invoke", "--target --confirm", false}, {"core-invoke", "-a --confirm", true},
		{"core-revisions", "--get", false}, {"revisions", "--target", false}, {"revisions", "-a", true},
	} {
		t.Run(tc.op+" "+tc.args, func(t *testing.T) {
			_, e := planWorkspace("http://127.0.0.1:9000/", tc.op, "", strings.Fields(tc.args), tc.op == "core-show", strings.NewReader(`{"arguments":{}}`))
			if tc.ok != (e == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, e)
			}
		})
	}
}
func TestWorkspaceRefusal(t *testing.T) {
	for _, status := range []int{401, 403, 404, 501, 502} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var count atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				w.Header().Set("BDP-Version", wire811)
				problem(w, status, "test")
			}))
			defer s.Close()
			var out strings.Builder
			code, err := RunWorkspace(t.Context(), []string{"--scope", s.URL + "/", "list"}, strings.NewReader(""), &out)
			want := 4
			if status == 501 {
				want = 3
			}
			if status == 502 {
				want = 5
			}
			if err != nil || code != want || count.Load() != 1 || !strings.Contains(out.String(), strconv.Itoa(status)) {
				t.Fatal(code, err, out.String(), count.Load())
			}
		})
	}
	for _, args := range [][]string{{"init", "3306", "/"}, {"serve", "3306", "/", "--other"}, {"--scope", "http://127.0.0.1:1/", "core", "create", "--type", "Note", "--body", "{}"}, {"--scope", "http://127.0.0.1:1/", "core", "delete", "a", "--dry-run=false"}, {"--scope", "http://127.0.0.1:1/", "core", "update", "a", "--if-revision", "1", "--if-revision", "1", "--confirm"}} {
		if code, _ := RunWorkspace(t.Context(), args, strings.NewReader(""), io.Discard); code != 1 {
			t.Fatal(args, code)
		}
	}
}

func TestWorkspaceSettlement(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			result       string
			cut, unknown bool
			code         int
		}{
			{`{"kind":"success","value":false}`, false, true, 5},
			{`{"kind":"success","value":[{"id":{"id":"x","rev":"r"},"type":"Note","body":null}]}`, false, true, 5},
			{`{"kind":"success","value":[{"id":{"id":"x","rev":"r"},"type":"Note"}]}`, false, true, 5},
			{`{"kind":"success","value":[{"id":{"id":"x","rev":"r"},"type":"Note","body":0}]}`, false, false, 0},
			{`{"kind":"success","value":[]}`, true, true, 5},
			{`{"kind":"canceled"}`, false, false, 0},
			{`{"kind":"fault","problem":{"code":"revision-mismatch","status":412,"title":"conflict","type":"urn:test:problem","retry":"after-state-change"}}`, false, false, 4},
		} {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("BDP-Version", wire811)
				switch r.URL.Path {
				case mount:
					send(w, 200, "application/json", object{"version": wire811})
				case mount + "-/capabilities":
					send(w, 200, "application/json", caps81())
				case mount + "-/operations":
					send(w, 200, "application/json", []object{member("sys/packages/core/list")})
				case mount + "sys/packages/core/list/-/call":
					calls.Add(1)
					if tc.cut {
						w.Header().Set("Content-Length", "4096")
					}
					status := http.StatusOK
					if tc.code == 4 {
						status = http.StatusPreconditionFailed
					}
					send(w, status, "application/json", object{"cause": "c", "callId": "i", "outcome": unpack([]byte(tc.result))})
				default:
					http.NotFound(w, r)
				}
			}))
			var out strings.Builder
			code, e := RunWorkspace(t.Context(), []string{"--scope", srv.URL + mount, "core", "list"}, strings.NewReader(""), &out)
			srv.Close()
			if code != tc.code || calls.Load() != 1 || tc.unknown != (out.Len() == 0) || tc.unknown != strings.Contains(fmt.Sprint(e), "unknown outcome") {
				t.Fatal(mount, tc, code, e, out.String(), calls.Load())
			}
		}
	}
}

func TestDirectDispatch(t *testing.T) {
	const targetID = "sys/packages/core/list"
	const request = `{"arguments":{"limit":1}}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			command, method, correlation string
			exit                         int
		}{
			{"list --get --limit 1", "GET", "ok", 0},
			{"list --get --limit 1", "GET", "missing", 5},
			{"list --get --limit 1", "GET", "multiple", 5},
			{"invoke " + targetID + " --confirm", "POST", "ok", 0},
			{"invoke " + targetID + "@r --confirm", "", "", 1},
			{"invoke sys/packages/core/invoke --confirm", "", "", 3},
			{"invoke sys/packages/core/changes --confirm", "", "", 3},
			{"list --get --select {}", "", "", 1},
		} {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("BDP-Version") != wire811 {
					t.Error("version")
				}
				w.Header().Set("BDP-Version", wire811)
				switch r.URL.Path {
				case mount:
					send(w, 200, jsonMedia, object{"version": wire811})
				case mount + "-/capabilities":
					send(w, 200, jsonMedia, caps81())
				case mount + "-/operations":
					send(w, 200, jsonMedia, []object{member(targetID)})
				case mount + targetID + "/-/call":
					calls.Add(1)
					raw, err := io.ReadAll(r.Body)
					if err != nil || r.Method != tc.method {
						t.Error("unexpected dispatch", r.Method, err)
					}
					outcome := object{"kind": "success", "value": []object{}}
					if r.Method == "GET" {
						if len(raw) > 0 || r.URL.RawQuery != "limit=1" {
							t.Error("GET encoding", r.URL, string(raw))
						}
						w.Header().Set("BDP-Cause", `"c"`)
						if tc.correlation != "missing" {
							w.Header().Set("BDP-Call-Id", `"i"`)
						}
						if tc.correlation == "multiple" {
							w.Header().Add("BDP-Call-Id", `"j"`)
						}
						send(w, 200, jsonMedia, outcome)
					} else {
						if string(raw) != request || r.URL.RawQuery != "" {
							t.Error("wrapped request", r.URL, string(raw))
						}
						send(w, 200, jsonMedia, object{"cause": "c", "callId": "i", "outcome": outcome})
					}
				default:
					t.Error("unexpected route", r.URL)
					http.NotFound(w, r)
				}
			}))
			var output strings.Builder
			args := append([]string{"--scope", srv.URL + mount, "core"}, strings.Fields(tc.command)...)
			code, e := RunWorkspace(t.Context(), args, strings.NewReader(request), &output)
			srv.Close()
			var want int32
			if tc.method != "" {
				want = 1
			}
			if code != tc.exit || calls.Load() != want || (code == 0) != (output.Len() > 0) {
				t.Fatal(mount, tc, code, e, calls.Load(), output.String())
			}
		}
	}
}

func TestGetSettlementAndScope(t *testing.T) {
	const fault = `{"kind":"fault","problem":{"type":"tag:bdp.dev,2026:problem/precondition-failed","code":"precondition-failed","title":"Stale","retry":"after-state-change","status":412}}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"scope", "fault", "missing", "duplicate", "invalid", "nonascii", "cut", "status", "wrapped", "bare"} {
			t.Run(mount+mode, func(t *testing.T) {
				var requests, calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if r.Method != "GET" {
						t.Error(r.Method)
					}
					w.Header().Set("BDP-Version", wire811)
					switch r.URL.Path {
					case mount:
						send(w, 200, jsonMedia, object{"version": wire811, "about": "é"})
					case mount + "-/capabilities":
						send(w, 200, jsonMedia, caps81())
					case mount + "-/operations":
						send(w, 200, jsonMedia, []object{member("sys/packages/core/list")})
					case mount + "sys/packages/core/list/-/call":
						calls.Add(1)
						if mode == "bare" {
							send(w, 412, "application/problem+json", unpack([]byte(fault))["problem"])
							return
						}
						w.Header().Set("BDP-Call-Id", `"call1"`)
						w.Header().Set("BDP-Cause", `"cause1"`)
						body := fault
						switch mode {
						case "missing":
							w.Header().Del("BDP-Cause")
						case "duplicate":
							w.Header().Add("BDP-Call-Id", `"call1"`)
						case "invalid":
							w.Header().Set("BDP-Cause", "42")
						case "nonascii":
							w.Header().Set("BDP-Cause", `"é"`)
						case "cut":
							w.Header().Set("Content-Length", "4096")
						case "status":
							body = strings.Replace(body, "412", "409", 1)
						case "wrapped":
							body = `{"callId":"i","cause":"c","outcome":` + body + `}`
						}
						w.Header().Set("Content-Type", jsonMedia)
						w.WriteHeader(412)
						_, _ = io.WriteString(w, body)
					default:
						t.Error(r.URL)
					}
				}))
				defer srv.Close()
				args := []string{"--scope", srv.URL + mount}
				if mode == "scope" {
					args = append(args, "scope")
				} else {
					args = append(args, "core", "list", "--get")
				}
				var out strings.Builder
				code, err := RunWorkspace(t.Context(), args, strings.NewReader(""), &out)
				if mode == "scope" {
					v := unpack([]byte(out.String()))
					if code != 0 || err != nil || requests.Load() != 2 || obj(v["service"])["about"] != "é" || obj(v["capabilities"])["scope"] == nil {
						t.Fatal(code, err, out.String())
					}
					return
				}
				if calls.Load() != 1 || requests.Load() != 4 {
					t.Fatal(calls.Load(), requests.Load())
				}
				if mode == "fault" || mode == "bare" {
					if code != 4 || err != nil || out.Len() == 0 || mode == "fault" && out.String() != fault {
						t.Fatal(code, err, out.String())
					}
				} else if code != 5 || out.Len() != 0 || !strings.Contains(fmt.Sprint(err), "unknown outcome") {
					t.Fatal(code, err, out.String())
				}
			})
		}
	}
}

func TestWorkspaceExchange(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"page", "late", "empty", "limit", "canceled", "cut-import", "bad-format", "bad-target", "redirect", "wrong-id", "committed"} {
			t.Run(mount+mode, func(t *testing.T) {
				var calls, all atomic.Int32
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					all.Add(1)
					w.Header().Set("BDP-Version", wire811)
					switch r.URL.Path {
					case mount:
						send(w, 200, jsonMedia, object{"version": wire811})
					case mount + "-/capabilities":
						send(w, 200, jsonMedia, caps81())
					case mount + "-/operations":
						send(w, 200, jsonMedia, []object{member("sys/packages/core/list"), member("sys/packages/core/update")})
					case mount + "-/import":
						calls.Add(1)
						w.Header().Set("Content-Length", "999")
						send(w, 200, jsonMedia, object{})
					case mount + "sys/packages/core/update/-/call":
						calls.Add(1)
						id := "a"
						if mode == "wrong-id" {
							id = "b"
						}
						send(w, 200, jsonMedia, object{"callId": "i", "cause": "c", "outcome": object{"kind": "success", "value": object{"id": object{"id": id, "rev": "r"}, "type": "Note", "body": false}}})
					case mount + "sys/packages/core/list/-/call":
						calls.Add(1)
						if mode == "redirect" {
							http.Redirect(w, r, "/wrong", 307)
							return
						}
						if mode == "canceled" {
							send(w, 200, jsonMedia, object{"callId": "i", "cause": "c", "outcome": object{"kind": "canceled"}})
							return
						}
						row := object{"id": object{"id": "a", "rev": "r"}, "type": "Note", "body": 0}
						page := object{"items": []object{row}}
						switch mode {
						case "empty":
							page["items"] = []object{}
							page["next"] = "http://" + r.Host + mount + "-/pages/next"
						case "limit":
							page["next"] = "http://" + r.Host + mount + "-/pages/next"
						case "late":
							page["items"] = []object{row, {"id": object{"id": "b"}, "type": "Note", "body": nil}}
						}
						send(w, 200, pageMedia, page)
					default:
						t.Error(r.URL)
					}
				}))
				defer s.Close()
				op := "core list --page-size 2 --limit 1"
				want := 5
				switch mode {
				case "page", "canceled":
					want = 0
				case "late":
					op = "core list --page-size 2"
				case "bad-format":
					op = "core delete a --dry-run=false --confirm --output-format markdown"
					want = 1
				case "bad-target":
					op = "core show --get --target"
					want = 1
				case "cut-import":
					op = "import --commit"
				case "committed", "wrong-id":
					op = "core update a --confirm"
					if mode == "committed" {
						want = 0
					}
				}
				var out strings.Builder
				code, e := RunWorkspace(t.Context(), append([]string{"--scope", s.URL + mount}, strings.Fields(op)...), strings.NewReader("x"), &out)
				if code != want || want == 1 && all.Load() != 0 || want != 1 && calls.Load() != 1 || (want == 0) != (out.Len() > 0) || want == 5 && !strings.Contains(fmt.Sprint(e), "unknown outcome") {
					t.Fatal(code, e, out.String(), calls.Load(), all.Load())
				}
			})
		}
	}
}

func TestWorkspaceReceipt(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			mode string
			ok   bool
		}{
			{"order", false}, {"duplicate", false}, {"single-true", false}, {"double-false", false}, {"double", true}, {"single", true}, {"commit", true}, {"preview-pin", false}, {"commit-missing", false},
			{"list-missing", false}, {"list-page-missing", false}, {"list-reusable", false}, {"list-page-reusable", false}, {"list-computed", true}, {"list-project", true},
		} {
			t.Run(mount+tc.mode, func(t *testing.T) {
				mode := tc.mode
				op := "delete"
				if strings.HasPrefix(mode, "list-") {
					op = "list"
				}
				calls := atomic.Int32{}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("BDP-Version", wire811)
					path := "sys/packages/core/" + op
					switch r.URL.Path {
					case mount:
						send(w, 200, jsonMedia, object{"version": wire811})
					case mount + "-/capabilities":
						caps := caps81()
						if strings.HasSuffix(mode, "reusable") {
							caps["scope"] = object{"storageClasses": []string{"durable"}, "revisionModel": "unversioned", "idModel": "reusable", "provenance": false}
							delete(obj(caps["intrinsics"]), "revisions")
						}
						send(w, 200, jsonMedia, caps)
					case mount + "-/operations":
						send(w, 200, jsonMedia, []object{member(path)})
					case mount + path + "/-/call":
						calls.Add(1)
						a, b := object{"id": "a"}, object{"id": "b"}
						var value any
						if op == "list" {
							row := object{"id": a, "type": "Note", "body": 0}
							if strings.HasSuffix(mode, "reusable") {
								a["rev"] = "r"
							}
							if mode == "list-computed" {
								row["type"] = "BeadType"
								row["storageClass"] = "intrinsic"
							}
							if mode == "list-project" {
								delete(row, "body")
							}
							value = []object{row}
							if strings.Contains(mode, "page") {
								send(w, 200, pageMedia, object{"items": value})
								return
							}
						} else {
							rows := []object{a}
							switch mode {
							case "order":
								rows = []object{b, a}
							case "duplicate":
								rows = []object{a, a}
							case "double", "double-false":
								rows = []object{a, b}
							case "commit", "preview-pin":
								a["rev"] = "r"
							}
							value = object{"affected": rows, "dryRun": !strings.HasPrefix(mode, "commit"), "cascadeRequired": mode == "single-true" || len(rows) > 1 && mode != "double-false"}
						}
						send(w, 200, jsonMedia, object{"callId": "i", "cause": "c", "outcome": object{"kind": "success", "value": value}})
					default:
						t.Error(r.URL)
					}
				}))
				defer srv.Close()
				args := []string{"--scope", srv.URL + mount, "core", op}
				if op == "delete" {
					args = append(args, "a")
				}
				if strings.HasPrefix(mode, "commit") {
					args = append(args, "--dry-run=false", "--confirm")
				}
				if strings.Contains(mode, "page") {
					args = append(args, "--page-size", "1")
				}
				if mode == "list-project" {
					args = append(args, "--select", `{"include":[]}`)
				}
				var out strings.Builder
				code, e := RunWorkspace(t.Context(), args, strings.NewReader(""), &out)
				if calls.Load() != 1 || tc.ok != (code == 0 && out.Len() > 0) || !tc.ok && (code != 5 || out.Len() != 0 || !strings.Contains(fmt.Sprint(e), "unknown outcome")) {
					t.Fatal(code, e, calls.Load(), out.String())
				}
			})
		}
	}
}

func TestIntrinsicListRevisions(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, profile := range []string{"versioned", "unversioned"} {
			for _, form := range []string{"list", "page", "resume"} {
				t.Run(mount+profile+"/"+form, func(t *testing.T) {
					versioned := profile == "versioned"
					caps := caps81()
					if !versioned {
						caps["scope"] = object{"storageClasses": []string{"durable"}, "revisionModel": profile, "idModel": "reusable", "provenance": false}
					}
					for _, mode := range []string{"valid", "wrong", "empty", "null", "computed", "durable", "duplicate", "system"} {
						first := object{"id": object{"id": "a"}, "type": "Note", "body": false}
						ref := object{"id": "b"}
						last := object{"id": ref, "type": "Note", "body": json.Number("9007199254740993")}
						if versioned {
							obj(first["id"])["rev"] = "r1"
							ref["rev"] = "r2"
						}
						want := 5
						switch mode {
						case "valid":
							want = 0
						case "wrong":
							if versioned {
								delete(ref, "rev")
							} else {
								ref["rev"] = "r2"
							}
						case "empty":
							ref["rev"] = ""
						case "null":
							ref["rev"] = nil
						case "computed", "durable":
							delete(ref, "rev")
							last["type"] = "Operation"
							if mode == "computed" {
								last["storageClass"] = "intrinsic"
								want = 0
							} else if !versioned {
								want = 0
							}
						case "duplicate":
							ref["id"] = "a"
						case "system":
							ref["id"] = "sys/a"
							if form == "resume" {
								want = 0
							}
						}
						rows := []object{first, last}
						var calls atomic.Int32
						srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							calls.Add(1)
							w.Header().Set("BDP-Version", wire811)
							switch r.URL.Path {
							case mount:
								send(w, 200, jsonMedia, object{"version": wire811})
							case mount + "-/capabilities":
								send(w, 200, jsonMedia, caps)
							case mount + "-/list", mount + "-/pages/x":
								if form == "list" {
									send(w, 200, jsonMedia, rows)
								} else {
									send(w, 200, pageMedia, object{"items": rows})
								}
							default:
								t.Error(r.URL)
							}
						}))
						args := []string{"--scope", srv.URL + mount, "list"}
						if form == "page" {
							args = append(args, "--page-size", "2")
						}
						if form == "resume" {
							args[2] = "page"
							args = append(args, srv.URL+mount+"-/pages/x")
						}
						var out strings.Builder
						code, err := runWire(t.Context(), wire811, args, &out)
						srv.Close()
						if calls.Load() != 3 || code != want || want == 5 && (err == nil || out.Len() != 0) || want == 0 && (err != nil || !strings.Contains(out.String(), "9007199254740993")) {
							t.Errorf("%s: code=%d want=%d calls=%d err=%v stdout=%q", mode, code, want, calls.Load(), err, out.String())
						}
					}
				})
			}
		}
	}
}

func TestStoredInstallationPrefix(t *testing.T) {
	for _, mode := range []string{"match", "empty", "missing", "body", "event", "head", "extra", "reordered"} {
		t.Run(mode, func(t *testing.T) {
			binding := leafType{installed: sampleCatalog()}
			c := bdpbead.Cut{Epoch: "example", Heads: map[string]bdpbead.Entry{}}
			c.History = binding.initialRows(c.Epoch, "tx", "2026-01-01T01:02:03Z")
			for _, e := range c.History {
				c.Heads[e.ID] = e
			}
			first := &c.History[0]
			switch mode {
			case "empty":
				c.History = nil
			case "missing":
				c.History = c.History[:5]
			case "body":
				r := unpack(first.State)
				obj(r["body"])["document"] = "different"
				first.State = encode(r)
				c.Heads[first.ID] = *first
			case "event":
				first.Event = encode(object{})
			case "head":
				delete(c.Heads, first.ID)
			case "extra":
				c.History = append(c.History, *first)
			case "reordered":
				c.History[0], c.History[1] = c.History[1], c.History[0]
			}
			if (binding.bindStored(c) == nil) != (mode == "match") {
				t.Fatal("prefix disposition", mode)
			}
		})
	}
}

func TestProtectedTransfer(t *testing.T) {
	const source = "https://example.org/"
	raw := encode(sampleCatalog())
	tpe, err := activate(raw, shaHex(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := bdpbead.Cut{Epoch: "target", Heads: map[string]bdpbead.Entry{}}
	c.History = tpe.initialRows(c.Epoch, "tx", "2026-01-01T00:00:00Z")
	for _, entry := range c.History {
		c.Heads[entry.ID] = entry
	}
	if err := tpe.bindStored(c); err != nil {
		t.Fatal(err)
	}
	incoming := tpe.initialRows("source", "other", "2026-01-02T00:00:00Z")
	for _, policy := range []string{"fail", "skip", "replace"} {
		for _, dry := range []string{"true", "false"} {
			for _, mode := range []string{"match", "changed", "alias", "metadata", "principal", "foreign", "pin", "date", "unknown", "uninstalled", "partial"} {
				b := batch{binding: tpe, cut: c}
				row := unpack(incoming[1].State)
				ref := obj(row["id"])
				ref["rev"] = "source-revision"
				ref["scope"] = source
				switch mode {
				case "changed":
					obj(row["body"])["name"] = "changed"
				case "alias":
					row["authority"] = "urn:foreign"
				case "metadata":
					row["metadata"] = object{"unexpected": true}
				case "principal":
					obj(row["provenance"])["principals"] = []any{object{}}
				case "foreign":
					ref["scope"] = "https://other.example/"
				case "pin":
					obj(obj(row["body"])["definition"])["rev"] = "substituted"
				case "date":
					row["createdAt"] = "2026-01-01T00:00:00Z"
				case "unknown":
					ref["id"] = "sys/packages/extra"
				case "uninstalled":
					b.cut.Heads = nil
				}
				user := object{"id": object{"id": "doc"}, "type": tpe.name, "authority": tpe.authority, "body": object{"name": "data"}}
				var data strings.Builder
				items := []object{{"kind": "export-begin", "scope": source, "cursor": "a"}, unpack(incoming[0].State), user, row}
				if mode != "partial" {
					for _, e := range incoming[2:] {
						items = append(items, unpack(e.State))
					}
				}
				items = append(items, object{"kind": "export-end", "count": len(items) - 1})
				for _, r := range items {
					data.Write(encode(r))
					data.WriteByte('\n')
				}
				res, err := b.restore(url.Values{"conflict": {policy}, "dryRun": {dry}}, []byte(data.String()))
				if mode == "match" {
					if err != nil || obj(res)["unchanged"] != 6 || obj(res)["created"] != 1 || obj(res)["imported"] != 7 || len(b.changes) != map[string]int{"true": 0, "false": 1}[dry] {
						t.Fatal(policy, dry, res, err)
					}
				} else if status, problem := failure(err); len(b.changes) != 0 || mode == "partial" && status != 400 || mode != "partial" && (status != 403 || problem["retry"] != "after-state-change") {
					t.Fatal(policy, dry, mode, err)
				}
			}
		}
	}
}

// Restore the public f9dc15d2 file headers stripped by render_catalog.py.
// The authority allocation and the member index stay in the scope map.
func sourceDocuments(t *testing.T, rows []object) {
	t.Helper()
	for _, r := range rows {
		if r["type"] != "PackageDefinition" {
			continue
		}
		b := obj(r["body"])
		_, body, ok := strings.Cut(str(b["document"]), "\n---\n")
		if !ok {
			t.Fatal("bound header")
		}
		status, decl := "draft", "package: model\nversion: 0.2.3\nfiles:\n  - values.lumen.md\n  - expressions.lumen.md\n  - distribution.lumen.md\n"
		sections := []string{"Shared values", "Expressions over beads and graphs", "Publishing a package"}
		if strings.Contains(body, "# Core wire formats\n") {
			status, decl = "candidate", "package: core\nversion: 0.2.3\nimports:\n  model: \"^0.2\"\nfiles:\n  - wire.lumen.md\n"
			sections = []string{"Core wire formats"}
		}
		header := "---\ndistribution: BDP\nstatus: " + status + "\nimplementation: partial\n"
		for _, title := range sections {
			needle := "\n# " + title + "\n"
			body = strings.Replace(body, needle, header+"---\n"+needle, 1)
		}
		b["document"] = header + decl + "---\n" + body
	}
}

func TestSourcePair(t *testing.T) {
	const base = "http://127.0.0.1:12345/"
	rows := descriptors()
	sourceDocuments(t, rows)
	data := encode(object{"scope": base, "manifest": manifest81, "installation": rows})
	for _, change := range []string{"exact", "wrong-scope", "digest", "missing-digest", "mixed", "document", "authority", "import", "swapped", "intrinsic"} {
		t.Run(change, func(t *testing.T) {
			doc := unpack(data)
			byID := map[string]object{}
			for _, v := range doc["installation"].([]any) {
				byID[rowID(obj(v))] = obj(v)
			}
			p := byID["sys/packages/core"]
			b := obj(p["body"])
			def := byID[rowIDRef(b["definition"])]
			db := obj(def["body"])
			members := obj(b["members"])
			switch change {
			case "wrong-scope":
				doc["scope"] = base + "v-bdp/"
			case "mixed":
				db["document"] = obj(member(rowID(def))["body"])["document"]
			case "document":
				db["document"] = str(db["document"]) + " "
			case "authority":
				db["packageAuthority"] = "urn:example:wrong"
			case "import":
				obj(obj(b["imports"])["model"])["rev"] = "other"
			case "swapped":
				members["show"], members["list"] = members["list"], members["show"]
			case "intrinsic":
				def["storageClass"] = "intrinsic"
			}
			raw := encode(doc)
			hash := shaHex(raw)
			if change == "digest" {
				hash = shaHex(catalog)
			}
			if change == "missing-digest" {
				hash = ""
			}
			file := filepath.Join(t.TempDir(), "map.json")
			if err := os.WriteFile(file, raw, 0600); err != nil {
				t.Fatal(err)
			}
			_, err := loadBindings(file, base, hash)
			if (err == nil) != (change == "exact") {
				t.Fatal(change, err)
			}
		})
	}
}

func TestExternalInstallationEvidence(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"absent", "null", "injected", "creation", "commit", "missing-pin", "wrong-scope", "unattested", "bad-commit", "missing-creation"} {
			t.Run(mount+mode, func(t *testing.T) {
				rows := descriptors()
				const at = "2026-01-01T00:00:00Z"
				const other = "2026-01-02T00:00:00Z"
				var ops, types []object
				points := map[string]object{}
				for _, r := range rows {
					switch r["type"] {
					case "Operation":
						ops = append(ops, r)
					case "BeadType":
						types = append(types, r)
					default:
						if mode != "unattested" {
							r["provenance"] = object{"inception": "create", "committedAt": at, "principals": []any{}, "creation": object{"committedAt": at, "principals": []any{}}}
							if mode == "bad-commit" {
								obj(r["provenance"])["committedAt"] = other
							}
							if mode == "missing-creation" {
								delete(obj(r["provenance"]), "creation")
							}
						}
					}
					points[rowID(r)] = r
				}
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					calls.Add(1)
					w.Header().Set("BDP-Version", wire811)
					id := strings.TrimPrefix(req.URL.Path, mount)
					if req.Method != "GET" || strings.HasSuffix(id, "/-/call") {
						t.Error("unexpected dispatch", req.URL)
						w.WriteHeader(500)
						return
					}
					switch id {
					case "-/operations":
						send(w, 200, jsonMedia, ops)
					case "-/types":
						send(w, 200, jsonMedia, types)
					default:
						row := unpack(encode(points[id]))
						if id == "sys/packages/core" {
							switch mode {
							case "null":
								row["createdAt"] = nil
							case "injected":
								row["createdAt"] = at
							case "creation":
								obj(obj(row["provenance"])["creation"])["committedAt"] = other
							case "commit":
								obj(row["provenance"])["committedAt"] = other
							case "missing-pin":
								delete(obj(row["id"]), "rev")
							case "unattested":
								row["provenance"] = object{"inception": "create", "committedAt": at, "principals": []any{}, "creation": object{"committedAt": at, "principals": []any{}}}
							}
						}
						send(w, 200, jsonMedia, row)
					}
				}))
				defer srv.Close()
				base := srv.URL + mount
				scope := base
				if mode == "wrong-scope" {
					scope += "other/"
				}
				file := filepath.Join(t.TempDir(), "map")
				raw := encode(object{"scope": scope, "manifest": manifest81, "installation": rows})
				if err := os.WriteFile(file, raw, 0600); err != nil {
					t.Fatal(err)
				}
				b, err := loadBindings(file, base, shaHex(raw))
				if err != nil {
					if (mode != "wrong-scope" && mode != "missing-creation") || calls.Load() != 0 {
						t.Fatal(err)
					}
					return
				}
				if mode == "wrong-scope" {
					t.Fatal("wrong scope accepted")
				}
				path, code, err := resolveCore(t.Context(), srv.Client(), base, "list", b)
				if mode == "absent" {
					if code != 0 || err != nil || path != "sys/packages/core/list/-/call" || calls.Load() != 54 {
						t.Fatal(path, code, err, calls.Load())
					}
				} else if code != 5 || err == nil || path != "" {
					t.Fatal(path, code, err)
				}
			})
		}
	}
}

func TestAttestedWriteEffects(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, op := range []struct{ verb, flags, args string }{
			{"create", "--type Bin --confirm", `{"type":"Bin"}`},
			{"update", "x --body {\"kind\":\"replace\",\"value\":{}} --confirm", `{"target":{"id":"x"},"body":{"kind":"replace","value":{}}}`},
			{"delete", "x --dry-run=false --confirm", `{"target":{"id":"x"},"dryRun":false}`},
		} {
			for _, mode := range []string{"good", "unknown", "missing", "false", "string", "safe", "null", "unsafe-string", "removed-false", "other-write"} {
				if (mode == "removed-false" || mode == "other-write") && op.verb != "create" {
					continue
				}
				for _, invoke := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s%s/%s/invoke-%t", mount, op.verb, mode, invoke), func(t *testing.T) {
						rows := descriptors()
						id := "sys/packages/core/" + op.verb
						var ops, types []object
						points := map[string]object{}
						for _, r := range rows {
							if rowID(r) == id {
								b := obj(r["body"])
								switch mode {
								case "missing":
									delete(b, "atomic")
								case "false":
									b["atomic"] = false
								case "string":
									b["atomic"] = "true"
								case "safe":
									b["safe"] = true
								case "null":
									b["safe"] = nil
								case "unknown":
									delete(b, "safe")
								case "unsafe-string":
									b["safe"] = "false"
								}
							}
							if mode == "other-write" && rowID(r) == "sys/packages/core/update" {
								delete(obj(r["body"]), "atomic")
							}
							switch r["type"] {
							case "Operation":
								ops = append(ops, r)
							case "BeadType":
								types = append(types, r)
							default:
								const at = "2026-01-01T00:00:00Z"
								r["createdAt"] = at
								r["provenance"] = object{"inception": "create", "committedAt": at, "principals": []any{}, "creation": object{"principals": []any{}, "committedAt": at}}
							}
							points[rowID(r)] = r
						}
						var calls atomic.Int32
						srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							w.Header().Set("BDP-Version", wire811)
							path := strings.TrimPrefix(r.URL.Path, mount)
							if strings.HasSuffix(path, "/-/call") {
								calls.Add(1)
								if r.Method != "POST" || path != id+"/-/call" {
									t.Error(r.Method, path)
								}
								send(w, 412, jsonMedia, object{"cause": "c", "callId": "i", "outcome": unpack([]byte(`{"kind":"fault","problem":{"code":"revision-mismatch","status":412,"title":"conflict","type":"urn:test:problem","retry":"after-state-change"}}`))})
								return
							}
							if r.Method != "GET" {
								t.Error("unexpected method", r.Method)
							}
							switch path {
							case "":
								send(w, 200, jsonMedia, object{"version": wire811})
							case "-/capabilities":
								send(w, 200, jsonMedia, caps81())
							case "-/types":
								send(w, 200, jsonMedia, types)
							case "-/operations":
								send(w, 200, jsonMedia, ops)
							default:
								send(w, 200, jsonMedia, points[path])
							}
						}))
						defer srv.Close()
						base := srv.URL + mount
						data := encode(object{"scope": base, "manifest": manifest81, "installation": rows})
						if mode == "removed-false" {
							delete(obj(points[id]["body"]), "safe")
						}
						file := filepath.Join(t.TempDir(), "map")
						if e := os.WriteFile(file, data, 0600); e != nil {
							t.Fatal(e)
						}
						args := []string{"--scope", base, "--core-map", file, "--core-map-sha256", shaHex(data), "core"}
						if invoke {
							args = append(args, "invoke", id, "--confirm")
						} else {
							args = append(args, op.verb)
							args = append(args, strings.Fields(op.flags)...)
						}
						var out strings.Builder
						code, e := RunWorkspace(t.Context(), args, strings.NewReader(`{"arguments":`+op.args+`}`), &out)
						if mode == "good" || mode == "unknown" || mode == "other-write" {
							if code != 4 || calls.Load() != 1 || !strings.Contains(out.String(), "revision-mismatch") {
								t.Fatal(code, e, calls.Load(), out.String())
							}
						} else if code != 5 || calls.Load() != 0 || out.Len() != 0 {
							t.Fatal(code, e, calls.Load(), out.String())
						}
					})
				}
			}
		}
	}
}

func TestClientFollow(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run(mount, func(t *testing.T) {
			frame := func(n string) string {
				return "id: e:" + n + "\ndata: " + `{"epoch":"e","ordinal":` + n + `,"transaction":"tx","lastInTransaction":true,"at":"2026-01-02T03:04:05Z","kind":"created","subject":{"id":"a","rev":"r"},"representation":{"id":{"id":"a","rev":"r"},"type":"Note","body":9007199254740993}}` + "\n\n"
			}
			first, last := frame("8"), frame("11")
			for _, tc := range []struct {
				name, body string
				code       int
				want       string
			}{
				{"gap", first + last, 0, first + last}, {"duplicate", first + first, 5, first}, {"cut", first + strings.TrimSuffix(last, "\n"), 5, first}, {"early", first, 5, first}, {"wrongEpoch", first + strings.Replace(last, `"epoch":"e"`, `"epoch":"x"`, 1), 5, first}, {"wrongID", strings.Replace(first, "e:8", "e:9", 1), 5, ""}, {"old", frame("4"), 5, ""}, {"scope", strings.Replace(first, `"id":"a"`, `"scope":"http://other/","id":"a"`, 1), 5, ""}, {"denied", "", 3, ""}, {"expired", "", 4, ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var calls atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("BDP-Version", wire811)
						if r.Method != "GET" {
							t.Error(r.Method)
						}
						if r.URL.Path != mount+"-/changes" && r.Header.Get("Last-Event-ID") != "" {
							t.Error("resume leaked")
						}
						switch r.URL.Path {
						case mount:
							send(w, 200, jsonMedia, object{"version": wire811})
						case mount + "-/capabilities":
							caps := caps81()
							if tc.name == "denied" {
								obj(obj(caps["intrinsics"])["changes"])["sse"] = false
							}
							send(w, 200, jsonMedia, caps)
						case mount + "-/changes":
							calls.Add(1)
							if r.Header.Get("Accept") != eventMedia || r.Header.Get("Last-Event-ID") != "e:4" || r.URL.RawQuery != "limit=2" {
								t.Error(r.Header, r.URL)
							}
							if tc.name == "expired" {
								send(w, 410, "application/problem+json", object{"code": "cursor-expired", "status": 410, "title": "expired", "type": "urn:test:problem", "retry": "never"})
								return
							}
							w.Header().Set("Content-Type", eventMedia)
							w.Header().Set("BDP-Change-Epoch", "e")
							_, _ = io.WriteString(w, tc.body)
						default:
							t.Error(r.URL)
						}
					}))
					defer srv.Close()
					var out strings.Builder
					argv := []string{"--output-format", "sse", "--scope", srv.URL + mount, "changes", "--follow", "--resume", "e:4", "--limit", "2"}
					code, err := RunWorkspace(t.Context(), argv, strings.NewReader(""), &out)
					wantCalls := int32(1)
					if tc.name == "denied" {
						wantCalls = 0
					}
					if code != tc.code || calls.Load() != wantCalls || tc.name != "expired" && out.String() != tc.want {
						t.Fatal(argv, code, err, calls.Load(), out.String())
					}
				})
			}
		})
	}
}

func TestFollowUsage(t *testing.T) {
	for _, args := range []string{"changes --follow --resume bad", "changes --follow --resume x:-1", "changes --follow --resume e:2 --epoch e", "changes --follow --limit 0", "changes --follow --limit 2 --limit 3", "changes --follow --after 1", "changes --follow --output-format jsonl", "list --output-format sse", "core export --output-format sse"} {
		argv := append([]string{"--scope", "http://127.0.0.1:1/"}, strings.Fields(args)...)
		if code, _ := RunWorkspace(t.Context(), argv, strings.NewReader(""), io.Discard); code != 1 {
			t.Fatal(argv, code)
		}
	}
}

func TestShowSelectionCLI(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run(mount, func(t *testing.T) {
			for _, tc := range []struct {
				argv, selection string
				code, count     int
			}{
				{`show a@r+1 b --select {"include":[]}`, `{"include":[]}`, 0, 2},
				{`show --include /body/n --omit /body/title a@r+1 --include /body/ß --omit /metadata`, `{"include":["/body/n","/body/ß"],"omit":["/body/title","/metadata"]}`, 0, 1},
				{`show a@r+1 --select {"expand":[],"include":[]}`, `{"expand":[],"include":[]}`, 0, 1},
				{`core show a@r+1 b --expand parent --expand links --include /id`, `{"expand":["parent","links"],"include":["/id"]}`, 0, 2},
				{`core show --target a@r+1 --select {"include":[]}`, `{"include":[]}`, 0, 1},
				{`show a@r+1 --expand parent`, "", 3, 0},
				{`core show --get a --include /body`, "", 1, 0},
				{`list --include /body`, "", 1, 0},
				{`list --select {}`, "", 1, 0},
				{`show a --select {"include":[],"include":[]}`, "", 1, 0},
				{`show a --select {} --omit /body`, "", 1, 0},
				{`show a --include bad`, "", 1, 0},
				{`show a --expand a/b`, "", 1, 0},
				{`show a@r+1 --select {}`, "{}", 5, 1},
			} {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("BDP-Version", wire811)
					switch r.URL.Path {
					case mount:
						send(w, 200, jsonMedia, object{"version": wire811})
						return
					case mount + "-/capabilities":
						send(w, 200, jsonMedia, caps81())
						return
					case mount + "-/operations":
						send(w, 200, jsonMedia, []object{member("sys/packages/core/show")})
						return
					}
					ref := object{"id": "a", "rev": "r+1"}
					if calls.Add(1) == 2 {
						ref = object{"id": "b", "rev": "b2"}
					}
					row := object{"id": ref, "type": "Note"}
					if strings.HasPrefix(tc.argv, "core ") {
						raw, _ := io.ReadAll(r.Body)
						a := obj(unpack(raw)["arguments"])
						if r.URL.Path != mount+"sys/packages/core/show/-/call" || r.Method != "POST" || string(encode(a["select"])) != tc.selection || rowID(object{"id": a["target"]}) != ref["id"] || ref["id"] == "a" && obj(a["target"])["rev"] != "r+1" {
							t.Error(tc.argv, r.URL, string(raw))
						}
						send(w, 200, jsonMedia, object{"callId": "test", "cause": "test", "outcome": object{"kind": "success", "value": row}})
					} else {
						q := r.URL.Query()
						if r.Method != "GET" || r.URL.Path != mount+str(ref["id"]) || len(q["select"]) != 1 || q.Get("select") != tc.selection || ref["id"] == "a" && q.Get("revision") != "r+1" {
							t.Error(tc.argv, r.URL)
						}
						send(w, 200, jsonMedia, row)
					}
				}))
				var out strings.Builder
				argv := append([]string{"--scope", srv.URL + mount}, strings.Fields(tc.argv)...)
				code, err := RunWorkspace(t.Context(), argv, strings.NewReader(""), &out)
				srv.Close()
				t.Log(argv, code, calls.Load())
				if code != tc.code || int(calls.Load()) != tc.count || code == 0 && strings.Count(out.String(), `"type":"Note"`) != tc.count || code != 0 && out.Len() != 0 {
					t.Error(tc.argv, code, err, calls.Load(), out.String())
				}
			}
		})
	}
}

func TestShowSelectedIdentity(t *testing.T) {
	base := "http://127.0.0.1:9123/"
	empty := object{"include": []any{}}
	for _, raw := range []string{
		`{"id":{"id":"a","rev":"wrong"},"type":"Note"}`,
		`{"id":{"id":"a","rev":"r","scope":"http://other/"},"type":"Note"}`,
		`{"id":{"id":"a","rev":"r"},"type":"Note","body":false}`,
		`{"id":{"id":"a","rev":"r"}}`,
		`{"id":{"id":"a","rev":null},"type":"Note"}`,
	} {
		if selectedAt(base, "a", "r", unpack([]byte(raw)), empty, true) {
			t.Fatal(raw)
		}
	}
}

func TestShowSelectedStorage(t *testing.T) {
	for _, kind := range []string{"Operation", "BeadType", "RelationshipType"} {
		if !selectedAt("http://127.0.0.1:1234/", "a", "", object{"type": kind, "id": object{"id": "a"}}, object{"include": []any{}}, true) {
			t.Fatal(kind)
		}
		for _, sel := range []object{{"include": []any{"/storageClass"}}, {"omit": []any{"/body"}}} {
			for _, class := range []string{"durable", "intrinsic", "hidden"} {
				r := object{"id": object{"id": "a"}, "type": kind}
				if class != "hidden" {
					r["storageClass"] = class
				}
				if got := selectedAt("http://127.0.0.1:1234/", "a", "", r, sel, true); got != (class == "intrinsic") {
					t.Errorf("%s %s %v = %v", kind, class, sel, got)
				}
				obj(r["id"])["rev"] = "r"
				if !selectedAt("http://127.0.0.1:1234/", "a", "r", r, sel, true) {
					t.Fatal(r)
				}
			}
		}
	}
}

func TestClientMarkdown(t *testing.T) {
	const row = `{"id":{"id":"a","rev":"r"},"type":"Note","body":9007199254740993}`
	const front = `{"$bdp":{"id":{"id":"a","rev":"r"},"body":9007199254740993},"type":"Note"}`
	const projection = `{"$bdp":{"id":{"id":"a","rev":"r"},"bodyOmitted":true},"type":"Note"}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run(mount, func(t *testing.T) {
			for _, tc := range []struct {
				args, front string
				code        int
			}{
				{"show a@r", front, 0},
				{`show a@r --select {"include":[]}`, projection, 0},
				{`core show a@r --select {"include":[]}`, projection, 0},
				{"core show --get a@r", front, 0},
				{"list --limit 1", `{"items":[` + row + `]}`, 0},
				{"list", `{"items":[]}`, 0},
				{"core list", "[" + row + "]", 0},
				{"show a@r", projection, 5},
				{"show a@r", strings.Replace(front, `"body":9007199254740993`, `"body":null`, 1), 5},
				{"show a@r", strings.Replace(front, `"rev":"r"`, `"rev":"wrong"`, 1), 5},
				{"list", "[" + row + "," + row + "]", 5},
				{"list", `{"items":[],"next":"http://other/-/pages/a"}`, 5},
				{"list", "[]", 5},
				{"core list", `{"items":[]}`, 5},
				{"core list", "canceled", 0},
				{"show a@r", "refuse", 4},
			} {
				var calls atomic.Int32
				md := "---\n" + tc.front + "\n---\n[naïve Δ](./a)\n"
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("BDP-Version", wire811)
					if r.URL.Path == mount || r.URL.Path == mount+"-/capabilities" || r.URL.Path == mount+"-/operations" {
						if r.Header.Get("Accept") != jsonMedia {
							t.Error("discovery leakage")
						}
						switch r.URL.Path {
						case mount:
							send(w, 200, jsonMedia, object{"version": wire811})
						case mount + "-/capabilities":
							send(w, 200, jsonMedia, caps81())
						default:
							send(w, 200, jsonMedia, []object{member("sys/packages/core/show"), member("sys/packages/core/list")})
						}
						return
					}
					calls.Add(1)
					if r.Header.Get("Accept") != mdMedia {
						t.Error(r.Header)
					}
					if tc.front == "canceled" {
						send(w, 200, jsonMedia, object{"callId": "id", "cause": "cause", "outcome": object{"kind": "canceled"}})
						return
					}
					if tc.front == "refuse" {
						send(w, 406, "application/problem+json", object{"type": "urn:test:problem", "status": 406, "code": "not-acceptable", "title": "refused", "retry": "never"})
						return
					}
					w.Header().Set("Content-Type", mdMedia+"; charset=utf-8")
					_, _ = io.WriteString(w, md)
				}))
				var out strings.Builder
				argv := append([]string{"--scope", srv.URL + mount}, strings.Fields(tc.args)...)
				if strings.Contains(tc.args, "show") {
					argv = append(argv, "--output-format", "markdown")
				} else {
					argv = append([]string{"--output-format=markdown"}, argv...)
				}
				code, err := RunWorkspace(t.Context(), argv, strings.NewReader(""), &out)
				srv.Close()
				t.Log(argv, code, calls.Load())
				if calls.Load() != 1 || code != tc.code || code == 0 && tc.front != "canceled" && out.String() != md || tc.front == "canceled" && !strings.Contains(out.String(), "canceled") || code == 5 && out.Len() != 0 {
					t.Error(tc.args, err, code, calls.Load(), out.String())
				}
			}
		})
	}
}

func TestMarkdownBodyProperty(t *testing.T) {
	for _, key := range []string{"", "-", ".", "..", "x@y", "a/b", "--", "~", "a.b", "%40", "0", ".x"} {
		t.Run(key, func(t *testing.T) {
			row := markdownResource(object{"type": "Note", "$bdp": object{"id": object{"id": "a"}, "bodyProperty": key}}, []byte("text"))
			switch key {
			case "", "-", ".", "..", "x@y", "a/b":
				if row != nil {
					t.Fatalf("accepted %q", key)
				}
			default:
				if obj(row["body"])[key] != "text" {
					t.Fatalf("lost literal property %q", key)
				}
			}
		})
	}
}

func TestMarkdownEnvelope(t *testing.T) {
	for _, bad := range []string{
		`{"body":null,"bodyOmitted":true}`, `{"body":{}}`, `{"fields":{"other":1}}`, `{"bodyProperty":"a/b"}`, `{"bodyProperty":"a","body":0}`, `{"bodyOmitted":false}`, `{"body":null,"retired":true}`,
	} {
		if markdownResource(object{"type": "Note", "$bdp": unpack([]byte(bad))}, []byte("text")) != nil {
			t.Fatal(bad)
		}
	}
	row := markdownResource(object{"type": "Note", "$bdp": object{"id": object{"id": "a"}, "fields": object{"type": false, "$bdp": "x"}, "bodyProperty": "text"}, "metadata": true}, []byte(" Δ\n---\n"))
	if rowID(row) != "a" || string(encode(row["body"])) != `{"$bdp":"x","metadata":true,"text":" Δ\n---\n","type":false}` {
		t.Fatal(row)
	}
	if terminalMarkdown([]byte("Δ\x1b[2J\r\u202e\n")) != "Δ�[2J��\n" {
		t.Fatal("unsafe terminal")
	}
}

func sampleGraph() []object {
	rows := sampleCatalog()
	n := len(rows)
	def, leaf, pkg := rows[n-3], rows[n-2], rows[n-1]
	core, model := member("sys/packages/core"), member("sys/packages/model")
	authority := str(obj(pkg["body"])["packageAuthority"])
	doc := fmt.Sprintf(`---
package: sample
version: 1.0.0
authority: %s
imports:
  model: {authority: %s, version: 0.2.3}
  core: {authority: %s, version: 0.2.3}
beadSchemas:
  Route:
    refines: model.Relationship
    $metadata: {extern.bdp.reflexive: false, extern.bdp.onDelete: restrict}
    properties:
      source: {type: core.ref, arguments: [{type: Card}], access: computed}
      target: {type: core.ref, arguments: [{type: Card}]}
beadTypes:
  Card:
    refines: model.Bead
    properties:
      label: {type: string}
      example: {type: core.ref, arguments: [{type: Card}], optional: true, enforce: true}
      origin: {type: core.ref, arguments: [{type: Card}], optional: true, $metadata: {extern.bdp.relationship: Route}}
      routes: {type: array, items: {type: Route}, optional: true}
      serial: {type: string, access: readonly}
      arrivals: {type: array, items: {type: core.ref, arguments: [{type: Card}]}, access: computed}
---
`, authority, obj(model["body"])["packageAuthority"], obj(core["body"])["packageAuthority"])
	obj(def["body"])["document"] = doc
	obj(def["id"])["id"] = "sys/definitions/" + shaHex([]byte(doc))
	roles := graphRoles{"Route", "label", "example", "origin", "routes", "serial", "arrivals"}
	ns, es := roles.schemas("Card", authority)
	obj(leaf["body"])["bodySchema"] = ns
	parent := object{"authority": model["authority"], "memberName": "Relationship"}
	rel := object{"id": object{"id": rowID(pkg) + "/Route"}, "type": "RelationshipType", "authority": model["authority"], "storageClass": "intrinsic", "metadata": object{"extern.bdp.reflexive": false, "extern.bdp.onDelete": "restrict"}, "body": object{"memberName": "Route", "definition": def["id"], "packageAuthority": authority, "bodySchema": es, "supertypes": []any{parent}, "refines": object{"kind": "type-ref", "id": parent}}}
	obj(obj(pkg["body"])["imports"])["core"] = core["id"]
	obj(obj(pkg["body"])["members"])["Route"] = object{"id": rowID(rel)}
	return append(rows, rel)
}

func TestGraphCatalog(t *testing.T) {
	seal := func(rows []object) []byte {
		for _, r := range rows[len(descriptors()):] {
			obj(r["id"])["rev"] = extensionRevision(r)
		}
		b, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	raw := seal(sampleGraph())
	a, e := activateProfile(raw, shaHex(raw), true)
	if e != nil || a.graph == nil || a.graph.arc != "Route" || a.graph.inverse != "arrivals" {
		t.Fatal(e)
	}
	if _, e = activate(raw, shaHex(raw)); e == nil {
		t.Fatal("graph in ordinary mode")
	}
	plain, _ := json.Marshal(sampleCatalog())
	if _, e = activateProfile(plain, shaHex(plain), true); e == nil {
		t.Fatal("ordinary in graph mode")
	}
	for _, key := range []string{"reflexive", "refines", "supertypes", "open", "target", "computed", "import", "enforce", "missing"} {
		t.Run(key, func(t *testing.T) {
			rows := sampleGraph()
			n := len(rows)
			def, pkg, rel := rows[n-4], rows[n-2], rows[n-1]
			rb := obj(rel["body"])
			schema := obj(rb["bodySchema"])
			props := schema["properties"].([]any)
			switch key {
			case "reflexive":
				obj(rel["metadata"])["extern.bdp.reflexive"] = true
			case "refines":
				delete(rb, key)
			case "supertypes":
				rb[key] = []any{}
			case "open":
				schema[key] = true
			case "target":
				delete(obj(obj(props[1])["type"]), "to")
			case "computed":
				delete(obj(props[0]), "access")
			case "import":
				delete(obj(obj(pkg["body"])["imports"]), "core")
			case "enforce":
				doc := strings.Replace(str(obj(def["body"])["document"]), "enforce: true", "enforce: false", 1)
				obj(def["body"])["document"] = doc
				obj(def["id"])["id"] = "sys/definitions/" + shaHex([]byte(doc))
			case "missing":
				rows = rows[:n-1]
			}
			b := seal(rows)
			if _, err := activateProfile(b, shaHex(b), true); err == nil {
				t.Fatal("accepted mutation")
			}
		})
	}
}

func TestGraphTypeIndex(t *testing.T) {
	rows := sampleGraph()
	h := view{installed: rows}
	got, err := h.list("-/types", nil, nil, bdpbead.Cut{})
	if err != nil {
		t.Fatal(err)
	}
	members := map[string]string{}
	for _, r := range got.([]object) {
		if members[rowID(r)] != "" {
			t.Fatal("duplicate descriptor", rowID(r))
		}
		members[rowID(r)] = str(r["type"])
	}
	if members["sys/packages/sample/Card"] != "BeadType" || members["sys/packages/sample/Route"] != "RelationshipType" {
		t.Fatal(members)
	}
}

func TestGraphState(t *testing.T) {
	rows := sampleGraph()
	for _, r := range rows[len(rows)-4:] {
		obj(r["id"])["rev"] = extensionRevision(r)
	}
	raw := encode(rows)
	leaf, err := activateProfile(raw, shaHex(raw), true)
	if err != nil {
		t.Fatal(err)
	}
	heads := map[string]bdpbead.Entry{}
	cut := bdpbead.Cut{Epoch: "epoch", Heads: heads}
	run := func(op string, a object, ok bool) object {
		t.Helper()
		b := batch{binding: leaf, cut: cut}
		result, e := b.mutate(op, a)
		if (e == nil) != ok {
			t.Fatalf("%s %v: %v", op, a, e)
		}
		if e != nil {
			if len(b.changes) > 0 {
				t.Fatal("failed mutation staged")
			}
			return nil
		}
		for _, r := range b.finish() {
			if obj(unpack(r.State)["body"])["arrivals"] != nil {
				t.Fatal("stored inverse")
			}
			cut.History = append(cut.History, r)
			cut.Ordinal++
			if unpack(r.State)["retired"] == true {
				delete(heads, r.ID)
			} else {
				heads[r.ID] = r
			}
		}
		return obj(result)
	}
	ref := func(id string) object { return object{"id": id} }
	create := func(id string, body object, ok bool) object {
		return run("create", object{"requestedId": object{"kind": "exact", "value": id}, "type": "Card", "body": body}, ok)
	}
	edit := func(id, kind string, body object, ok bool) object {
		return run("update", object{"target": ref(id), "body": object{"kind": kind, "value": body}}, ok)
	}
	create("a", object{"label": "A", "serial": "seed-a"}, false)
	a := create("a", object{"label": "A"}, true)
	if string(encode(a["body"])) != `{"arrivals":[],"label":"A","serial":"seed-a"}` {
		t.Fatal(a)
	}
	create("b", object{"label": "B"}, true)
	for _, bad := range []object{{"serial": "seed-b"}, {"arrivals": []any{}}, {"origin": a["id"]}, {"origin": ref("b")}, {"origin": object{"id": "a", "scope": "elsewhere"}}, {"origin": ref("missing")}, {"routes": []any{object{"source": ref("b"), "target": ref("a")}}}, {"example": ref("sys/packages/sample")}, {"example": object{"id": "a", "rev": "missing"}}} {
		edit("b", "merge", bad, false)
	}
	edit("b", "merge", object{"origin": ref("a"), "example": a["id"], "routes": []any{object{"target": ref("a")}}}, true)
	for _, dry := range []bool{true, false} {
		for _, cascade := range []bool{true, false} {
			run("delete", object{"target": ref("a"), "dryRun": dry, "cascade": cascade}, false)
		}
	}
	editLabel := object{"op": "replace", "path": "/label", "value": "renamed"}
	for _, p := range []string{"/serial", "/arrivals", "/routes/0/source", "/routes"} {
		ops := []any{editLabel, object{"op": "add", "path": p, "value": []any{object{"source": ref("b"), "target": ref("a")}}}, object{"op": "remove", "path": p}}
		run("update", object{"target": ref("b"), "body": object{"kind": "jsonpatch", "operations": ops}, "metadata": object{"kind": "merge", "value": object{"leak": true}}}, false)
	}
	patched := run("update", object{"target": ref("b"), "body": object{"kind": "jsonpatch", "operations": []any{editLabel}}}, true)
	if obj(patched["body"])["label"] != "renamed" || patched["metadata"] != nil {
		t.Fatal(patched)
	}
	checkPin := func(want string) {
		t.Helper()
		s, e := leaf.snapshot(cut, nil)
		if e != nil {
			t.Fatal(e)
		}
		h := view{graph: s, installed: leaf.installed}
		pin, e := h.show(httptest.NewRecorder(), "a", url.Values{"revision": {str(obj(a["id"])["rev"])}}, cut, false)
		if e != nil || obj(obj(pin)["body"])["label"] != "A" || string(encode(obj(obj(pin)["body"])["arrivals"])) != want {
			t.Fatalf("pin %v %v", pin, e)
		}
	}
	checkPin(`[{"id":"b"}]`)
	changed := edit("a", "merge", object{"label": "next"}, true)
	if string(encode(obj(changed["body"])["arrivals"])) != `[{"id":"b"}]` {
		t.Fatal(changed)
	}
	image := unpack(heads["a"].Event)
	if string(encode(obj(obj(image["content"])["representation"])["body"])) != string(encode(changed["body"])) {
		t.Fatal(image)
	}
	next := edit("b", "replace", object{"label": "new", "example": ref("a")}, true)
	checkPin("[]")
	if string(encode(obj(obj(obj(unpack(heads["a"].Event)["content"])["representation"])["body"])["arrivals"])) != `[{"id":"b"}]` {
		t.Fatal("commit image changed")
	}
	if obj(next["body"])["serial"] != "seed-b" {
		t.Fatal(next)
	}
	run("delete", object{"target": ref("a")}, true)
	edit("b", "merge", object{"label": "preserved"}, true)
	edit("b", "merge", object{"example": ref("a")}, true)
	edit("b", "merge", object{"example": a["id"]}, true)
	tomb := cut.History[len(cut.History)-3]
	args := object{"target": ref("a"), "upsert": true, "type": "Card", "ifRevision": "wrong", "body": object{"kind": "replace", "value": object{"label": "A3"}}}
	run("update", args, false)
	args["ifRevision"] = tomb.Rev
	revived := run("update", args, true)
	if obj(revived["body"])["serial"] != "seed-a" || revived["createdAt"] != a["createdAt"] || obj(revived["provenance"])["inception"] != "revive" {
		t.Fatal(revived)
	}
}

func TestGraphRestore(t *testing.T) {
	rows := sampleGraph()
	for _, r := range rows[len(rows)-4:] {
		obj(r["id"])["rev"] = extensionRevision(r)
	}
	raw := encode(rows)
	leaf, e := activateProfile(raw, shaHex(raw), true)
	if e != nil {
		t.Fatal(e)
	}
	card := func(id string) object {
		return object{"id": object{"id": id, "rev": "foreign-" + id}, "authority": leaf.authority, "type": leaf.name, "body": object{"label": id, "serial": "seed-" + id, "arrivals": []any{object{"id": "forged"}}}}
	}
	file := func(a, b object) []byte {
		return []byte(fmt.Sprintf("{\"kind\":\"export-begin\",\"cursor\":\"c\",\"scope\":\"https://example.org/\"}\n%s\n%s\n{\"kind\":\"export-end\",\"count\":2}\n", encode(a), encode(b)))
	}
	a, b := card("a"), card("b")
	obj(b["body"])["origin"] = object{"id": "a"}
	obj(b["body"])["example"] = object{"id": "a"}
	for _, data := range [][]byte{file(a, b), file(b, a)} {
		cut := bdpbead.Cut{Epoch: "e", Heads: map[string]bdpbead.Entry{}}
		preview := batch{binding: leaf, cut: cut}
		report, e := preview.restore(url.Values{"dryRun": {"true"}}, data)
		if e != nil || obj(report)["created"] != 2 || len(preview.finish()) != 0 {
			t.Fatal(report, e)
		}
		commit := batch{binding: leaf, cut: cut}
		result, e := commit.restore(nil, data)
		if e != nil || obj(result)["created"] != 2 || len(commit.finish()) != 2 {
			t.Fatal(result, e)
		}
		for i, entry := range commit.changes {
			state := unpack(entry.State)
			ev := unpack(entry.Event)
			image := obj(obj(ev["representation"])["body"])
			want := "[]"
			if entry.ID == "a" {
				want = `[{"id":"b"}]`
			}
			if entry.Rev == "foreign-"+entry.ID || obj(state["body"])["arrivals"] != nil || obj(unpack(entry.Source)["body"])["arrivals"] != nil || string(encode(image["arrivals"])) != want || ev["lastInTransaction"] != (i == 1) {
				t.Fatal(ev)
			}
			cut.Heads[entry.ID] = entry
			cut.History = append(cut.History, entry)
		}
		for _, ref := range []any{nil, object{"id": "a", "rev": ""}, object{"id": "a", "rev": false}, object{"id": "a", "extra": 0}} {
			bad := card("b")
			obj(bad["body"])["example"] = ref
			skip := batch{binding: leaf, cut: cut}
			if _, e := skip.restore(url.Values{"conflict": {"skip"}}, file(a, bad)); e == nil {
				t.Errorf("skipped malformed reference %v", ref)
			}
		}
		replay := batch{binding: leaf, cut: cut}
		result, e = replay.restore(nil, data)
		if e != nil || obj(result)["unchanged"] != 2 || len(replay.finish()) != 0 {
			t.Fatal(result, e)
		}
	}
	for _, key := range []string{"serial", "routes", "origin", "example", "extra"} {
		bad := card("c")
		obj(bad["body"])[key] = map[string]any{"serial": "other", "routes": []any{object{"source": object{"id": "c"}, "target": object{"id": "a"}}}, "origin": object{"id": "missing"}, "example": object{"id": "a", "rev": "foreign-a"}, "extra": "x"}[key]
		for _, dry := range []string{"false", "true"} {
			op := batch{binding: leaf}
			if _, e = op.restore(url.Values{"dryRun": {dry}}, file(a, bad)); e == nil {
				t.Fatal(key)
			}
		}
	}
}

func TestChangesMixedWindows(t *testing.T) {
	row := func(n int, kind string) json.RawMessage {
		return encode(object{"ordinal": n, "kind": kind, "epoch": "e"})
	}
	c := bdpbead.Cut{Epoch: "e", Ordinal: 5, Feed: []json.RawMessage{row(1, "created"), row(2, "call-enter"), row(3, "updated"), row(4, "updated"), row(5, "call-leave")}}
	for _, i := range []int{0, 2, 3} {
		c.History = append(c.History, bdpbead.Entry{Event: c.Feed[i]})
	}
	h := view{}
	for _, tt := range []struct {
		after, limit int
		want         []int
	}{{0, 2, []int{1, 3}}, {2, 1, []int{3}}, {3, 1, []int{4}}, {4, 1, nil}, {5, 1, nil}} {
		q := url.Values{"epoch": {"e"}, "after": {strconv.Itoa(tt.after)}, "limit": {strconv.Itoa(tt.limit)}}
		got, err := h.get(httptest.NewRecorder(), "-/changes", q, c)
		var want bytes.Buffer
		for _, n := range tt.want {
			want.Write(c.Feed[n-1])
			want.WriteByte('\n')
		}
		if err != nil || !bytes.Equal(got.([]byte), want.Bytes()) {
			t.Errorf("after %d limit %d got %v err %v", tt.after, tt.limit, got, err)
		}
	}

	h.frames = true
	q := url.Values{"epoch": {"e"}, "after": {"1"}, "limit": {"1"}}
	got, err := h.get(httptest.NewRecorder(), "-/changes", q, c)
	if err != nil || string(got.([]byte)) != string(c.Feed[1])+"\n" {
		t.Fatal("visible frame", err)
	}
}

func TestMixedDelivery(t *testing.T) {
	testutil.RequireDoltBinary(t)
	ctx := t.Context()
	port := testutil.StartDoltSQLServer(t, t.TempDir())
	var epoch string
	resource := func(n int, id string) bdpbead.Entry {
		ref := object{"id": id, "rev": "r" + id}
		state := object{"id": ref, "type": "Note", "body": object{}}
		event := object{"kind": "created", "epoch": epoch, "ordinal": n, "at": "2026-12-26T00:00:00Z", "subject": ref, "transaction": "seed", "lastInTransaction": n != 3, "representation": state}
		if n != 1 {
			event["callId"] = "c"
			event["cause"] = "work"
			event["transaction"] = "pair"
		}
		return bdpbead.Entry{ID: id, Rev: "r" + id, State: encode(state), Event: encode(event)}
	}
	j, err := bdpbead.OpenTracedJournal(ctx, t.TempDir(), port, strings.Repeat("a", 64), func(token string) []bdpbead.Entry { epoch = token; return []bdpbead.Entry{resource(1, "x")} })
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	frame := func(open bool) {
		if err := j.AppendFrame(ctx, func(e string, n int64) json.RawMessage {
			f := object{"epoch": e, "ordinal": n, "callId": "c", "cause": "work", "at": "2026-12-26T00:00:01Z", "outputFormat": "json"}
			if open {
				f["operation"] = object{"id": "op"}
				f["kind"] = "call-enter"
			} else {
				f["kind"] = "call-leave"
				f["outcome"] = object{"kind": "success", "value": true}
			}
			return encode(f)
		}); err != nil {
			t.Fatal(err)
		}
	}
	frame(true)
	if err := j.Apply(ctx, true, func(bdpbead.Cut) ([]bdpbead.Entry, error) {
		return []bdpbead.Entry{resource(3, "a"), resource(4, "b")}, nil
	}); err != nil {
		t.Fatal(err)
	}
	frame(false)
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, frames := range []bool{false, true} {
			h := exerciseHandler(j, mount)
			h.frames = frames
			srv := httptest.NewUnstartedServer(h)
			h.base = "http://" + srv.Listener.Addr().String() + mount
			srv.Start()
			defer srv.Close()
			client := srv.Client()
			client.Timeout = 5 * time.Second
			for _, media := range []string{eventMedia, linesMedia} {
				for _, n := range []int{1, 3} {
					want := n + 1
					if !frames && n == 1 {
						want = 3
					}
					req, e := http.NewRequestWithContext(ctx, "GET", h.base+"-/changes?limit=1&epoch="+epoch+"&after="+strconv.Itoa(n), nil)
					if e != nil {
						t.Fatal(e)
					}
					req.Header.Set("Accept", media)
					if media == eventMedia {
						req.Header.Set("Last-Event-ID", epoch+":"+strconv.Itoa(n))
					}
					res, e := client.Do(req)
					if e != nil {
						t.Fatal(e)
					}
					raw, e := io.ReadAll(res.Body)
					res.Body.Close()
					if e != nil || res.StatusCode != 200 || res.Header.Get("BDP-Change-Epoch") != epoch || res.Header.Get("Content-Type") != media {
						t.Fatal(e, res.Status, res.Header)
					}
					if media == eventMedia {
						prefix := fmt.Sprintf("id: %s:%d\ndata: ", epoch, want)
						if !bytes.HasPrefix(raw, []byte(prefix)) || !bytes.HasSuffix(raw, []byte("\n\n")) {
							t.Fatalf("%q", raw)
						}
						raw = raw[len(prefix):]
					}
					if unpack(raw)["ordinal"] != json.Number(strconv.Itoa(want)) {
						t.Fatalf("%d %s", want, raw)
					}
				}
			}
		}
	}
}
