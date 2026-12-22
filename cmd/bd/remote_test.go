//go:build cgo

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/zalando/go-keyring"
)

func TestNamedRemoteAccounts(t *testing.T) {
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	dir, home := t.TempDir(), t.TempDir()
	var leaks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasPrefix(r.URL.Path, "/team/") {
			if r.Header.Get("Authorization") != "" {
				leaks.Add(1)
			}
			http.Error(w, "wrong scope", 401)
			return
		}
		name := ""
		switch r.Header.Get("Authorization") {
		case "Bearer test-work-bearer":
			name = "office"
		case "Bearer test-home-bearer":
			name = "home"
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(401)
			fmt.Fprint(w, `{"status":401,"code":"unauthenticated"}`)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/team") {
		case "/":
			fmt.Fprint(w, `{"version":"0.2.3","revision":"demo"}`)
		case "/sys/capabilities":
			fmt.Fprintf(w, `{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"show":{},"call":{}},"scope":{"name":"%s"}}}`, name)
		case "/a", "/b":
			fmt.Fprintf(w, `{"id":{"id":"%s"},"type":"issue","body":{"answer":"%s"}}`, filepath.Base(r.URL.Path), name)
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(404)
			fmt.Fprint(w, `{"status":404,"code":"resource-not-found"}`)
		}
	}))
	defer srv.Close()
	base := srv.URL + "/team"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "BD_NO_UPDATE=1", "BD_REMOTE=", "BEADS_DIR=", "BEADS_DB=", "BD_DB=", "BEADS_HTTP_TOKEN=", "BEADS_HTTP_TOKEN_COMMAND=", "BD_TOKEN_WORK=test-work-bearer", "BD_TOKEN_HOME=test-home-bearer", "BD_TOKEN_BAD=test-bad-bearer"}
	check := func(success bool, want string, args ...string) {
		t.Helper()
		c := exec.CommandContext(t.Context(), bin, args...)
		c.Dir = dir
		c.Env = append(os.Environ(), env...)
		out, err := c.CombinedOutput()
		if strings.Contains(string(out), `"placement":`) || strings.Contains(string(out), "-bearer") || strings.Contains(string(out), `"account":`) || strings.Contains(string(out), `"source":`) {
			t.Fatal("credential appeared in command output")
		}
		if (err == nil) != success || !strings.Contains(string(out), want) {
			t.Fatalf("%q: %v %s", args, err, out)
		}
	}
	for _, n := range []string{"work", "personal"} {
		check(true, n, "remote", "add", n, base, "--protocol", "bdp")
	}
	check(true, "bearer", "remote", "providers", "work", "--json")
	check(false, "unknown provider", "remote", "login", "work", "--provider", "missing")
	check(false, "exactly one", "remote", "login", "work", "personal", "--with-token")
	check(true, "configured", "remote", "login", "work", "--provider", "bearer", "--token-env", "BD_TOKEN_WORK")
	check(true, "configured", "remote", "login", "personal", "--token-env", "BD_TOKEN_HOME")
	check(true, "identity unknown", "remote", "whoami", "--all")
	check(false, "login check failed", "remote", "login", "work", "--token-env", "BD_TOKEN_BAD")
	check(true, "office", "-R", "work", "bdp", "get", "a")
	check(true, "personal", "remote", "default", "personal")
	check(true, "work", "connect", "work")
	if _, err := os.Stat(filepath.Join(dir, ".beads")); !os.IsNotExist(err) {
		t.Fatal("named connect created workspace")
	}
	check(false, "unknown remote", "connect", "missing")
	check(false, "only to a URL", "connect", "personal", "--allow-plaintext")
	check(false, "disconnect", "connect", base, "--force")
	check(true, "directory", "context", "--json")
	check(true, "personal", "-R", "personal", "context")
	check(true, "personal", "remote", "default")
	check(true, "work", "connect")
	check(true, "(directory default)", "remote", "list")
	check(true, "(user default)", "remote", "show", "personal")
	check(false, "unknown flag", "remote", "default", "--for", "directory")
	check(false, "unknown flag", "remote", "add", "obsolete", base, "--default", "user")
	parent := dir
	dir = filepath.Join(parent, "nested")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	check(true, parent, "connect")
	check(true, `"inherited": true`, "connect", "--json")
	check(true, "(directory default)", "remote", "list")
	check(true, "(directory default)", "remote", "show", "work")
	check(false, "inherited", "disconnect")
	check(false, parent, "connect", "--clear")
	check(true, "personal", "connect", "personal")
	check(true, "home", "bdp", "get", "a")
	check(true, "Disconnected personal", "disconnect")
	check(true, "work: configured", "remote", "whoami")
	check(true, "office", "bdp", "get", "a")
	env = append(env, "BD_REMOTE=personal")
	check(true, "home", "bdp", "get", "b")
	check(true, "office", "--remote", "work", "bdp", "get", "a")
	check(false, "choose one", "-C", dir, "-R", "work", "bdp", "get", "a")
	env = env[:len(env)-1]
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	check(true, "home", "bdp", "get", "b")
	check(true, "not connected", "connect")
	dir = filepath.Join(parent, "inner")
	if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0700); err != nil {
		t.Fatal(err)
	}
	check(true, "not connected", "connect")
	check(true, "nothing to clear", "disconnect")
	dir = parent
	check(true, "Disconnected work", "disconnect")
	check(true, "user default", "context")
	check(true, "work", "connect", "work")
	check(true, "Disconnected work", "connect", "--clear")
	check(true, "home", "bdp", "get", "b")
	check(true, "temp", "remote", "add", "temp", base)
	check(true, "temp", "connect", "temp")
	check(false, "is a default", "remote", "remove", "temp")
	check(true, "cleared", "remote", "remove", "temp", "--force")
	check(true, "personal", "remote", "default")
	check(true, "bearer", "remote", "show", "work", "--json")
	check(true, "unknown", "remote", "whoami", "work", "--json")
	check(true, "Work", "remote", "add", "Work", base, "--protocol", "bdp")
	check(false, "unsupported", "remote", "login", "Work", "--browser")
	check(false, "unsupported", "remote", "login", "Work", "--device")
	check(false, "expected a token variable", "remote", "login", "Work", "--token-env=")
	check(true, "configured", "remote", "login", "Work", "Work", "--token-env", "BD_TOKEN_HOME")
	var before []byte
	authPath := ""
	if err := filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Name() == "auth.json" {
			authPath = path
			before, err = os.ReadFile(path)
		}
		return err
	}); err != nil || len(before) == 0 {
		t.Fatalf("reading isolated login records: %v", err)
	}
	check(true, "directories", "remote", "remove", "Work", "--json")
	if after, err := os.ReadFile(authPath); err != nil || string(after) != string(before) {
		t.Fatal("removal changed saved logins")
	}
	check(true, "office", "-R", "work", "bdp", "get", "a")
	check(false, "ambiguous", "remote", "add", "invalid", base+"%2Fother")
	check(true, "personal", "remote", "default", "--json")
	check(true, "signed out", "remote", "logout", "work")
	check(false, "no login for account", "-R", "work", "bdp", "get", "a")
	check(true, "home", "-R", "personal", "bdp", "get", "b")
	classic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer test-home-bearer" {
			w.WriteHeader(401)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v0/beads/issues/") {
			fmt.Fprint(w, `{"revision":"1","id":"bd-123","title":"v0-private-read","status":"open","issue_type":"task"}`)
			return
		}
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"classic-project"}`)
	}))
	defer classic.Close()
	check(true, "classic", "remote", "add", "classic", classic.URL, "--protocol", "v0")
	check(true, "classic", "remote", "default", "classic")
	check(true, "configured", "remote", "login", "--token-env", "BD_TOKEN_HOME")
	check(false, "login check failed", "remote", "login", "classic", "--token-env", "BD_TOKEN_BAD")
	check(true, "v0-private-read", "-R", "classic", "show", "bd-123", "--json")
	check(false, "unsupported", "remote", "logout", "--revoke", "--json")
	check(true, "signedOut", "remote", "whoami", "--json")
	check(false, "no login for account", "-R", "classic", "show", "bd-123", "--json")
	check(true, "classic", "remote", "remove", "classic", "--force")
	check(true, "work", "connect", "work")
	check(false, "no login for account", "bdp", "get", "a")
	check(true, "personal", "connect", "personal")
	check(true, "home", "bdp", "get", "a")
	check(true, "No default remote", "remote", "default", "--clear")
	check(true, "home", "bdp", "get", "a")
	check(true, "Disconnected personal", "disconnect")
	env = append(env, "BEADS_HTTP_TOKEN="+strings.TrimPrefix(classic.URL, "http://")+"=test-home-bearer")
	check(true, "classic-project", "connect", classic.URL, "--protocol", "v0", "--expect-project-id", "classic-project")
	check(false, "disconnect", "connect", "work")
	check(true, "classic-project", "connect")
	check(true, "Removed", "disconnect")
	check(true, "work", "connect", "work")
	check(true, "Disconnected work", "connect", "--clear")
	if leaks.Load() != 0 {
		t.Fatal("unexpected request outside mount")
	}
}

func TestNamedRemoteKeyring(t *testing.T) {
	if os.Getenv("BD_TEST_LOGIN_CHILD") != "1" {
		home := t.TempDir()
		c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNamedRemoteKeyring$")
		c.Dir = home
		c.Env = append(os.Environ(), "BD_TEST_LOGIN_CHILD=1", "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("mock keyring: %v %s", err, out)
		}
		return
	}
	keyring.MockInit()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sample-token" {
			t.Error("missing candidate bearer")
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"project-one"}`)
	}))
	defer srv.Close()
	cmd := &cobra.Command{Use: "login"}

	cmd.Flags().Bool("with-token", true, "")
	cmd.SetIn(strings.NewReader("sample-token\n"))

	target, err := remoteEndpoint(config.NamedRemote{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	report := &bearerReport{Name: "(directory)", target: &target}
	if err := runBearerAction(cmd, report.Name, report); err != nil {
		t.Fatal(err)
	}
	read := personalBearer(target.BaseURL)
	if read == nil {
		t.Fatal("missing URL login")
	}
	if value, err := read(); err != nil || value != "sample-token" {
		t.Fatal("keyring round trip failed")
	}
	if err := runBearerAction(&cobra.Command{Use: "logout"}, report.Name, report); err != nil {
		t.Fatal(err)
	}
	if _, err := read(); err == nil {
		t.Fatal("keyring entry survived logout")
	}
	after := personalBearer(target.BaseURL)
	if after == nil {
		t.Fatal("logout fell back to host credentials")
	}
	if _, err := after(); err == nil {
		t.Fatal("logged out credential available")
	}
}

func TestNamedRemoteScope(t *testing.T) {
	scopes := map[string]bool{}
	for _, path := range []string{"/team", "/Team", "/team/"} {
		target, err := remoteEndpoint(config.NamedRemote{URL: "https://example.org" + path})
		if err != nil {
			t.Fatal(err)
		}
		scope, err := loginScope(target.BaseURL)
		if err != nil || scopes[scope] {
			t.Fatalf("scope %q: %v", scope, err)
		}
		scopes[scope] = true
	}
}
