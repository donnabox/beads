//go:build cgo && (darwin || linux)

// Adapted from Julian Knutsen’s gastownhall/beads#8862 for named remotes.
package bdhttp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	"strings"

	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// startAuthE2EServer is startE2EServer with bearer auth on: the server
// accepts exactly the tokens in tokens.
func startAuthE2EServer(t *testing.T, tokens ...string) string {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokenFile, []byte(strings.Join(tokens, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := httpapi.NewTokenFileAuth(tokenFile)
	if err != nil {
		t.Fatalf("token file auth: %v", err)
	}
	ctx := context.Background()
	reference, err := embeddeddolt.Open(ctx, t.TempDir(), e2eDatabase, "main")
	if err != nil {
		t.Fatalf("open the reference store: %v", err)
	}
	t.Cleanup(func() { _ = reference.Close() })
	if err := reference.SetConfig(ctx, "issue_prefix", "e2e"); err != nil {
		t.Fatalf("set the issue prefix: %v", err)
	}
	cfg := e2eServeConfig(t, reference, e2eProjectID, e2eDatabase)
	cfg.Auth = auth
	cfg.Protocol = httpapi.ServeProtocolBoth
	srv, err := httpapi.Listen(cfg)
	if err != nil {
		t.Fatalf("bind the in-process server: %v", err)
	}
	serveCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(serveCtx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the in-process server did not shut down")
		}
	})
	return srv.Addr()
}

func helperCalls(t *testing.T, dir string) int {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "call-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return len(m)
}

func noTokenInOutput(t *testing.T, what string, r bdResult) {
	t.Helper()
	if strings.Contains(r.stdout, "canary-") || strings.Contains(r.stderr, "canary-") {
		t.Fatalf("%s printed a helper token: stdout=%s stderr=%s", what, r.stdout, r.stderr)
	}
}

func writeHelperCatalog(t *testing.T, home, endpoint string, configs map[string]map[string]string) {
	t.Helper()
	exe, err := bazeltest.RunfileEnv("CREDHELPER_FAKE_BIN")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	for id, cfg := range configs {
		if cfg["account"] == "" {
			cfg["account"] = id
		}
		entries = append(entries, map[string]any{"id": id, "helper": exe, "config": cfg, "resources": []string{endpoint, endpoint + "/v-bdp"}})
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "authn.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// Keep this exercise in the short lane too. Distinct replies prove which
// account authorized a read even though both names address the same mount.
func helperServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v-bdp/" {
			fmt.Fprint(w, `{"version":"0.2.3","revision":"demo"}`)
			return
		}
		account := map[string]string{"Bearer canary-writer": "writer", "Bearer canary-reader": "reader", "Bearer canary-tok-2": "fresh"}[r.Header.Get("Authorization")]
		if account == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token"`)
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/v-bdp/sys/capabilities":
			fmt.Fprint(w, `{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"show":{}}}}`)
		case r.URL.Path == "/v-bdp/a":
			fmt.Fprintf(w, `{"id":{"id":"a"},"type":"issue","body":{"answer":%q}}`, account)
		case strings.HasPrefix(r.URL.Path, "/v0/beads/issues/"):
			fmt.Fprintf(w, `{"revision":"1","id":"bd-123","title":%q,"status":"open","issue_type":"task"}`, account)
		case strings.HasPrefix(r.URL.Path, "/v0/"):
			fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"classic-project"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestE2E_CredentialHelperNamedAccounts(t *testing.T) {
	bin := buildBD(t)
	srv := helperServer(t)
	ws := t.TempDir()
	writer, reader, bad := t.TempDir(), t.TempDir(), t.TempDir()
	configs := map[string]map[string]string{
		"writer":     {"dir": writer, "mode": "stateful", "token": "canary-writer"},
		"twin":       {"account": "writer", "dir": writer, "mode": "stateful", "token": "canary-writer"},
		"different":  {"account": "writer", "dir": writer, "mode": "stateful", "token": "canary-other"},
		"reader":     {"dir": reader, "mode": "get-only", "token": "canary-reader"},
		"bad":        {"dir": bad, "mode": "session", "token": "canary-denied"},
		"v0refresh":  {"dir": t.TempDir(), "mode": "get-only", "short_refresh": "1"},
		"bdprefresh": {"dir": t.TempDir(), "mode": "get-only", "short_refresh": "1"},
	}
	writeHelperCatalog(t, ws, srv.URL, configs)
	check := func(ok bool, want string, args ...string) {
		t.Helper()
		result := runBD(t, bin, ws, nil, args...)
		noTokenInOutput(t, args[0], result)
		if (result.code == 0) != ok || !strings.Contains(result.stdout+result.stderr, want) {
			t.Fatalf("%v: exit %d, stdout=%s stderr=%s", args, result.code, result.stdout, result.stderr)
		}
	}
	check(true, "writer", "remote", "providers", "--json")
	if helperCalls(t, writer)+helperCalls(t, reader) != 0 {
		t.Fatal("offline listing launched a helper")
	}
	for _, proto := range []string{"v0", "bdp"} {
		endpoint := srv.URL
		if proto == "bdp" {
			endpoint += "/v-bdp"
		}
		read := func(id string, ok bool, want string) {
			t.Helper()
			if proto == "bdp" {
				check(ok, want, "-R", id, "bdp", "get", "a", "--json")
			} else {
				check(ok, want, "-R", id, "show", "bd-123", "--json")
			}
		}
		for _, account := range []string{"writer", "reader"} {
			name := proto + account
			check(true, name, "remote", "add", name, endpoint, "--protocol", proto)
			read(name, false, "")
			check(true, account, "remote", "login", name, "--provider", account, "--json")
			dir := configs[account]["dir"]
			before := helperCalls(t, dir)
			read(name, true, account)
			if helperCalls(t, dir) != before+1 {
				t.Fatal("expected a single get per CLI read")
			}
		}
		alias := proto + "alias"
		check(true, alias, "remote", "add", alias, endpoint, "--protocol", proto)
		start := helperCalls(t, writer)
		check(false, "ambiguous", "remote", "login", alias, "--json")
		check(false, "conflict", "remote", "login", alias, "--provider", "different", "--json")
		if helperCalls(t, writer) != start {
			t.Fatal("preflight activated helper")
		}
		session := filepath.Join(writer, "session")
		if err := os.Rename(session, session+".saved"); err != nil {
			t.Fatal(err)
		}
		check(false, "remote logout "+proto+"writer", "remote", "login", alias, "--provider", "twin", "--json")
		if err := os.Rename(session+".saved", session); err != nil {
			t.Fatal(err)
		}
		start = helperCalls(t, writer)
		check(true, "twin", "remote", "login", alias, "--provider", "twin", "--json")
		check(true, "twin", "remote", "show", alias, "--json")
		check(true, "twin", "remote", "login", alias, "--json")
		if helperCalls(t, writer) != start+2 {
			t.Fatal("reuse must only get")
		}
		read(alias, true, "writer")
		snapshot := func() string {
			t.Helper()
			files := map[string]string{}
			if err := filepath.WalkDir(ws, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.Name() == "auth.json" || d.Name() == "config.yaml" {
					b, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					files[d.Name()] = string(b)
				}
				return nil
			}); err != nil || len(files) != 2 {
				t.Fatalf("snapshot: %d files, %v", len(files), err)
			}
			return files["auth.json"] + "\x00" + files["config.yaml"]
		}
		prior := snapshot()
		before := helperCalls(t, bad)
		check(false, "rejected", "remote", "login", proto+"writer", "--provider", "bad", "--json")
		if prior != snapshot() {
			t.Fatal("rejected login changed saved state")
		}
		if helperCalls(t, bad) != before+3 {
			t.Fatal("expected login, get and one refresh")
		}
		read(proto+"writer", true, "writer")
		read(alias, true, "writer")
		read(proto+"reader", true, "reader")
		fresh := proto + "refresh"
		check(true, fresh, "remote", "add", fresh, endpoint, "--protocol", proto)
		check(true, fresh, "remote", "login", fresh, "--provider", fresh, "--json")
		if helperCalls(t, configs[fresh]["dir"]) != 2 {
			t.Fatalf("%s: expected initial get and one successful refresh, got %d", proto, helperCalls(t, configs[fresh]["dir"]))
		}
		start = helperCalls(t, writer)
		check(true, alias, "remote", "logout", proto+"writer", alias, "--json")
		if helperCalls(t, writer) != start+1 {
			t.Fatal("expected one shared logout")
		}
		check(false, "unavailable", "remote", "logout", alias, "--json")
		read(alias, false, "")
		read(proto+"writer", false, "")
		read(proto+"reader", true, "reader")
		check(true, "local binding only", "remote", "logout", proto+"reader")
		read(proto+"reader", false, "")
	}
}

// Exercise the real served list route in the embedded tier as in #8862.
func TestE2E_CredentialHelperAuthenticatesBDList(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	endpoint := "http://" + startAuthE2EServer(t, "canary-writer")
	ws, dir := t.TempDir(), t.TempDir()
	writeHelperCatalog(t, ws, endpoint, map[string]map[string]string{"work": {"dir": dir, "mode": "session", "token": "canary-writer"}})
	for _, args := range [][]string{{"remote", "add", "work", endpoint, "--protocol", "v0"}, {"remote", "login", "work", "--provider", "work"}, {"-R", "work", "list", "--json"}} {
		before := helperCalls(t, dir)
		result := runBD(t, bin, ws, nil, args...)
		noTokenInOutput(t, args[0], result)
		if result.code != 0 {
			t.Fatalf("%v failed: %s", args, result.stderr)
		}
		if args[0] == "-R" && helperCalls(t, dir) != before+1 {
			t.Fatal("expected one get for list")
		}
	}
}
