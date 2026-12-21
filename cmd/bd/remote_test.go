//go:build cgo

package main

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
)

func TestNamedRemoteCLI(t *testing.T) {
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	dir, home := t.TempDir(), t.TempDir()
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "BD_REMOTE=", "BD_DB=", "BEADS_DIR=", "BEADS_DB=", "BD_QUIET=1", "BD_NO_UPDATE=1"}
	run := func(want string, args ...string) {
		t.Helper()
		out := runBDCommand(t, bin, dir, env, args...)
		if !strings.Contains(string(out), want) {
			t.Fatalf("%q: expected %q in %s", args, want, out)
		}
	}
	refuse := func(want string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), want) {
			t.Fatalf("%q: expected refusal %q, got %v: %s", args, want, err, out)
		}
	}
	configPath := filepath.Join(home, ".config", "bd", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("# personal settings\nactor: demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	service := func(name string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/":
				fmt.Fprintf(w, `{"version":"0.2.3","revision":"%s"}`, name)
			case "/sys/capabilities":
				fmt.Fprintf(w, `{"id":{"id":"sys/capabilities"},"type":"core/capabilities","body":{"core":{"show":{},"call":{}},"scope":{"name":"%s"}}}`, name)
			case "/sys/packages/stdlib/list/-/call":
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), "where") || !strings.Contains(string(body), "scope") {
					t.Errorf("unexpected enumeration: %s", body)
				}
				fmt.Fprint(w, `{"outcome":{"kind":"success","value":{"items":[{"id":{"id":"956"},"type":"github/issue","body":{"title":"Tracker issue"}}]}}}`)
			case "/sys/packages/stdlib/reflect/-/call":
				if name == "tracker" {
					fmt.Fprint(w, `{"outcome":{"kind":"success","value":[{"id":{"id":"sys/packages/stdlib/list"},"type":"operation","body":{"safe":true,"packageAuthority":{"id":"https://github.com/gastownhall/bdp/blob/main/specs/src/packs/stdlib/stdlib.lumen"},"memberName":"stdlib/list"}}]}}`)
					return
				}
				fmt.Fprint(w, `{"outcome":{"kind":"success","value":[{"id":{"id":"sys/packages/example/show"},"type":"operation","body":{"safe":true,"about":"Read a demo object","signature":{"parameters":[{"name":"ref","required":true,"type":{"kind":"ref"}},{"name":"actor","type":{"kind":"scalar","of":"string"}}]}}}]}}`)
			case "/sys/packages/example/show/-/call":
				calls.Add(1)
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"name":"actor"`) {
					t.Errorf("client flag forwarded as operation data: %s", body)
				}
				if strings.Contains(string(body), "issues/id1") && !strings.Contains(string(body), `"rev":"r7"`) {
					t.Errorf("lost revision: %s", body)
				}
				if !strings.Contains(string(body), "id1") || strings.Contains(string(body), "scope") {
					t.Errorf("expected relative id: %s", body)
				}
				fmt.Fprintf(w, `{"outcome":{"kind":"success","value":{"answer":"%s"}}}`, name)
			default:
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(404)
				fmt.Fprint(w, `{"code":"resource-not-found","status":404}`)
			}
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	refuse("bd remote show requires a remote name", "remote", "show")
	refuse("Usage: bd remote show NAME", "remote", "show", "--json")
	refuse("bd remote list", "remote", "remove")
	refuse("service URL after", "remote", "add", "east")
	refuse("takes no arguments", "remote", "list", "east")
	refuse("bd remote default --clear", "remote", "default", "east", "west")
	refuse("bd show //NAME/ID", "remote", "show", "east", "id1")
	refuse("requires a remote name", "-R")
	run("tracker", "remote", "add", "tracker", service("tracker"), "--default")
	run("956", "list")
	run("956", "list", "--output-mode", "json")
	refuse("list", "list", "--status", "open")
	run("tracker", "remote", "remove", "tracker", "--force")
	for _, address := range []string{"workspace://host/tmp", "workspace:relative", "dolt://host/db", "dolt://host:0/db", "dolt://host:1234/a/b", "dolt://user:pw@host:42/db", "dolt://host:42/db?secret=x"} {
		refuse("expected", "remote", "add", "bad", address)
	}
	run("sql", "remote", "add", "sql", "dolt://localhost:13307/demo")
	run("dolt://localhost:13307/demo", "remote", "show", "sql")
	run("work", "remote", "add", "work", "workspace://"+filepath.ToSlash(dir))
	refuse("no initialized", "remote", "work", "list")
	refuse("no initialized", "show", "//work/id1")
	run("work", "remote", "remove", "work")
	run("sql", "remote", "remove", "sql")
	east, west := service("east-service"), service("west-service")
	run("(default)", "remote", "add", "east", east, "--default")
	run("east", "remote", "default")
	refuse("service URL", "remote", "add", "broken", "invalid", "--default")
	run("east", "remote", "default")
	run("west", "connect", west, "--name", "west", "--default", "--bdp")
	run("west", "remote", "default")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	v, err := liveValue("ref", "//east/issues/id1@r7")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(v)
	if err != nil || string(encoded) != `{"id":"issues/id1","rev":"r7","scope":"`+east+`"}` {
		t.Fatalf("portable ref = %s, %v", encoded, err)
	}
	if v, err := liveValue("string", "//east/id1"); err != nil || v != "//east/id1" {
		t.Fatal("string argument interpreted as a reference")
	}
	run(east, "remote", "list", "--json")
	run(west, "remote", "show", "west")
	refuse("expected //NAME/ID", "show", "//east/")
	refuse("unknown remote", "show", "//missing/id1")
	refuse("already exists", "remote", "add", "east", west, "--default")
	run("west", "remote", "default")
	refuse("reserved", "remote", "add", "list", west)
	refuse("unknown remote", "-R", "missing", "bdp", "scope")
	run("west-service", "bdp", "scope", "--output-mode", "json")
	run("bd remote east", "-R", "east", "--help")
	run("bd version", "-R", "east", "-V")
	projected := string(runBDCommand(t, bin, dir, env, "-R", "east", "--help"))
	for _, key := range serviceGlobals {
		if !strings.Contains(projected, "--"+key) {
			t.Errorf("missing --%s in %s", key, projected)
		}
	}
	if strings.Contains(projected, "--cpu-profile") || strings.Contains(projected, "--mem-profile") {
		t.Errorf("local profile flags in %s", projected)
	}
	for _, argv := range [][]string{{"-R", "east", "--help"}, {"remote", "east", "show", "--help"}, {"bdp", "scope", "--help"}, {"show", "--help"}, {"--help"}} {
		help := string(runBDCommand(t, bin, dir, env, argv...))
		_, globals, _ := strings.Cut(help, "Global Flags:")
		if !strings.Contains(globals, "--output-mode") || strings.Contains(help, "--dolt-auto-commit") || strings.Contains(help, "--database ") {
			t.Fatalf("inapplicable flags or missing output-mode for %v: %s", argv, help)
		}
	}
	run("--param-actor", "--remote=east", "show", "--help")
	run("west-service", "bdp", "scope", "--output-mode", "json")
	run("bd remote east", "remote", "east", "--help")
	run("Read a demo object", "remote", "east", "show", "--help")
	if calls.Load() != 0 {
		t.Fatal("help invoked show")
	}
	run("east-service", "remote", "east", "show", "id1", "--json")
	if calls.Load() != 1 {
		t.Fatal("show did not run exactly once")
	}
	run("east-service", "--actor", "demo", "-R", "east", "show", "id1", "--no-color", "-q")
	refuse("conflicting remotes", "-R", "east", "show", "id1", "--remote", "west")
	run(`"answer":"east-service"`, "-R", "east", "--output-mode", "raw", "show", "id1")
	run(`"answer":"east-service"`, "show", "//east/id1", "--output-mode=raw")
	run("east-service", "--output-mode", "json", "-R", "east", "show", "id1")
	run("east-service", "--json", "show", "//east/id1")
	run("east-service", "show", "//east/issues/id1@r7")
	run("west-service", "-R", "east", "show", "//west/id1")
	for _, flag := range []string{"--json", "--output-mode=raw"} {
		run(`[{"answer":"east-service"},{"answer":"west-service"},{"answer":"east-service"}]`, "-R", "east", "show", "id1", "//west/id1", "id1", flag)
	}
	refuse("empty revision", "show", "//east/id1@")
	v0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"project-one"}`)
	}))
	defer v0.Close()
	run("project-one", "connect", v0.URL, "--name", "classic", "--v0", "--json")
	run("project-one", "-R", "classic", "context", "--json")
	refuse("pinned BDP revision", "show", "//classic/id1@r7")
	refuse("projection requires", "remote", "classic", "--help")
	refuse("project", "connect", v0.URL, "--name", "wrong", "--expect-project-id", "other", "--default")
	refuse("unknown remote", "remote", "show", "wrong")
	run("west", "remote", "default")
	refuse("bd remote remove west --force", "remote", "remove", "west")
	run("west", "remote", "default")
	run("classic", "remote", "remove", "classic", "--force")
	run("west", "remote", "default")
	run("cleared the user default", "remote", "remove", "west", "--force")
	run("No default", "remote", "default")
	refuse("unknown remote", "remote", "show", "west")
	run("west", "remote", "add", "west", west)
	run("east", "remote", "default", "east")
	run("west", "remote", "remove", "west")
	run("No default", "remote", "default", "--clear")
	refuse("unknown remote", "remote", "show", "west")
	run("east-service", "show", "//east/id1")
	if _, err := os.Stat(filepath.Join(dir, ".beads")); !os.IsNotExist(err) {
		t.Fatalf("workspace was modified: %v", err)
	}

	data, err := os.ReadFile(configPath)
	if err != nil || !strings.Contains(string(data), "# personal settings\nactor: demo") {
		t.Fatalf("lost user config: %s (%v)", data, err)
	}
	run("east", "remote", "default", "east")
	run("west", "remote", "add", "west", west)
	env = append(env, "BD_REMOTE=west")
	run("west-service", "bdp", "scope", "--output-mode", "json")
	env = env[:len(env)-1]
	run("", "connect", west, "--bdp")
	run("west-service", "bdp", "scope", "--output-mode", "json")
	run("east-service", "--remote", "east", "show", "id1")
	run("west-service", "bdp", "scope", "--output-mode", "json")
	// The personal fallback is east and the workspace points to west.
	// An exported name overrides both, without changing either.
	baseEnv := env
	env = append(baseEnv, "BD_REMOTE=east", "BEADS_DIR="+filepath.Join(dir, ".beads"))
	run("east-service", "bdp", "scope", "--output-mode", "json")
	run("west-service", "-C", dir, "bdp", "scope", "--output-mode", "json")
	env = append(baseEnv, "BD_REMOTE=missing")
	refuse("unset BD_REMOTE", "bdp", "scope")
	run("east", "remote", "default")
	run("west-service", "show", "//west/id1")
	run("east-service", "-R", "east", "show", "id1")
	env = baseEnv
	run("west-service", "bdp", "scope", "--output-mode", "json")

}

func TestNamedRemoteDirectSQL(t *testing.T) {
	dir := t.TempDir()
	u, err := directEndpoint(config.NamedRemote{URL: "dolt://db.example.org:3307/demo"})
	if err != nil || u == nil {
		t.Fatalf("direct address: %v, %v", u, err)
	}
	env := map[string]string{}
	if err := prepareDirectSQL(dir, u, env); err != nil {
		t.Fatal(err)
	}
	cfg, err := configfile.Load(dir)
	if err != nil || cfg == nil {
		t.Fatalf("opening attachment: %v", err)
	}
	if cfg.Backend != configfile.BackendDolt || cfg.DoltMode != configfile.DoltModeServer ||
		cfg.DoltDatabase != "demo" || cfg.DoltServerHost != "db.example.org" ||
		env["BEADS_DOLT_SERVER_PORT"] != "3307" || env["BEADS_DOLT_SERVER_DATABASE"] != "demo" ||
		env["BEADS_DOLT_AUTO_START"] != "0" {
		t.Fatal("attachment must select the specified external database without auto-starting a server")
	}
}

// One URL, two independent logins. The mock service reports the caller,
// never the submitted bearer. Use only disposable process credentials.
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
		case "/sys/packages/stdlib/reflect/-/call":
			fmt.Fprint(w, `{"outcome":{"kind":"success","value":[{"id":{"id":"sys/packages/example/show"},"type":"operation","body":{"safe":true,"signature":{"parameters":[{"name":"ref","required":true,"type":{"kind":"ref"}}]}}}]}}`)
		case "/sys/packages/example/show/-/call":
			fmt.Fprintf(w, `{"outcome":{"kind":"success","value":{"answer":"%s"}}}`, name)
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
		if strings.Contains(string(out), "-bearer") {
			t.Fatal("credential appeared in command output")
		}
		if (err == nil) != success || !strings.Contains(string(out), want) {
			t.Fatalf("%q: %v %s", args, err, out)
		}
	}
	for _, n := range []string{"work", "personal"} {
		check(true, n, "remote", "add", n, base, "--protocol", "bdp")
	}
	check(true, "office", "login", "work", "--account", "office", "--token-env", "BD_TOKEN_WORK")
	check(true, "home", "login", "personal", "--account", "home", "--token-env", "BD_TOKEN_HOME")
	check(true, `[{"answer":"office"},{"answer":"home"},{"answer":"office"}]`, "show", "//work/a", "//personal/b", "//work/c", "--json")
	check(false, "login check failed", "login", "work", "--account", "office", "--token-env", "BD_TOKEN_BAD")
	check(true, "office", "-R", "work", "show", "a")
	check(true, "home", "auth", "switch", "work", "--account", "home")
	check(true, "home", "-R", "work", "show", "a")
	check(true, "office", "auth", "switch", "work", "--account", "office")
	check(true, "office", "login", base+"/", "--account", "office", "--token-env", "BD_TOKEN_WORK")
	check(true, "office", "auth", "status", base, "--json")
	check(true, "home", "-R", "personal", "show", "b")
	check(true, "no account selected", "auth", "status", srv.URL+"/other")
	check(true, "home", "logout", "personal")
	check(false, "no login for account", "-R", "personal", "show", "b")
	check(true, "office", "-R", "work", "show", "a")
	check(true, "other", "remote", "add", "other", srv.URL+"/other", "--protocol", "bdp")
	check(false, "", "-R", "other", "show", "d")
	if leaks.Load() != 0 {
		t.Fatal("credential crossed scope")
	}
	env = append(env, "BD_TOKEN_WORK=", "BEADS_HTTP_TOKEN="+strings.TrimPrefix(srv.URL, "http://")+"=test-home-bearer")
	check(false, "BD_TOKEN_WORK", "-R", "work", "show", "a")
	for _, file := range []string{"config.yaml", "auth.json"} {
		b, err := os.ReadFile(filepath.Join(home, ".config", "bd", file))
		if err != nil || strings.Contains(string(b), "-bearer") {
			t.Fatalf("%s must exist without bearer material: %v", file, err)
		}
	}
}

// Isolate the process-wide mock provider from every other test.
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
	httpclient.RegisterPersonalBearer(personalBearer)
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
	cmd.Flags().String("account", "office", "")
	cmd.Flags().Bool("with-token", true, "")
	cmd.SetIn(strings.NewReader("sample-token\n"))
	if err := runRemoteAuth(cmd, srv.URL); err != nil {
		t.Fatal(err)
	}
	target, err := remoteEndpoint(config.NamedRemote{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	read := personalBearer(target.BaseURL)
	if read == nil {
		t.Fatal("missing URL login")
	}
	if value, err := read(); err != nil || value != "sample-token" {
		t.Fatal("keyring round trip failed")
	}
	if err := runRemoteAuth(&cobra.Command{Use: "logout"}, srv.URL); err != nil {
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

func TestRemoteOAuthDiscovery(t *testing.T) {
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	dir, home := t.TempDir(), t.TempDir()
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("expected anonymous metadata GET")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/tasks":
			fmt.Fprintf(w, `{"resource":"https://%s/tasks","authorization_servers":["https://id.example.org"],"dpop_bound_access_tokens_required":true,"unknown":"ignore"}`, r.Host)
		case "/.well-known/oauth-protected-resource/wrong":
			fmt.Fprintf(w, `{"resource":"https://%s/tasks"}`, r.Host)
		case "/.well-known/oauth-protected-resource/move":
			http.Redirect(w, r, "/protected", 302)
		case "/.well-known/oauth-protected-resource/bad":
			fmt.Fprintf(w, `{"resource":"https://%s/bad","authorization_servers":["http://id.example.org"]}`, r.Host)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	ca := filepath.Join(home, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(server.URL, "https://")
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home, "BD_REMOTE=", "BD_NO_UPDATE=1", "BEADS_HTTP_CA_FILE=" + host + "=" + ca, "BEADS_HTTP_TOKEN=" + host + "=fixture"}
	runBDCommand(t, bin, dir, env, "remote", "add", "east", server.URL+"/tasks")
	out := runBDCommand(t, bin, dir, env, "auth", "discover", "east")
	if !strings.Contains(string(out), `"dpop_bound_access_tokens_required":true`) || strings.Contains(string(out), "unknown") {
		t.Fatalf("unexpected discovery %s", out)
	}
	for _, tc := range []struct{ url, want string }{
		{server.URL + "/tasks/", "exactly match"},
		{server.URL + "/wrong", "exactly match"},
		{server.URL + "/move", "HTTP 302"},
		{server.URL + "/bad", "HTTPS issuer"},
		{server.URL + "/../other", "dot segments"},
		{"http://localhost", "HTTPS resource"},
	} {
		c := exec.CommandContext(t.Context(), bin, "auth", "discover", tc.url)
		c.Dir = dir
		c.Env = append(os.Environ(), env...)
		out, err := c.CombinedOutput()
		if err == nil || !strings.Contains(string(out), tc.want) {
			t.Fatalf("%s: %v %s", tc.url, err, out)
		}
	}
	if calls.Load() != 5 {
		t.Fatalf("expected only five anonymous requests, got %d", calls.Load())
	}
}
