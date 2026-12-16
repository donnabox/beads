//go:build cgo

package main

import (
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
)

func TestNamedRemoteCLI(t *testing.T) {
	isolateBeadsDirForTest(t)
	bin := buildBDUnderTest(t)
	dir, home := t.TempDir(), t.TempDir()
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "BD_DB=", "BEADS_DIR=", "BEADS_DB=", "BD_QUIET=1", "BD_NO_UPDATE=1"}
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
			case "/sys/packages/stdlib/reflect/-/call":
				fmt.Fprint(w, `{"outcome":{"kind":"success","value":[{"id":{"id":"sys/packages/example/show"},"type":"operation","body":{"safe":true,"about":"Read a demo object","signature":{"parameters":[{"name":"ref","required":true,"type":{"kind":"ref"}}]}}}]}}`)
			case "/sys/packages/example/show/-/call":
				calls.Add(1)
				body, _ := io.ReadAll(r.Body)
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
	east, west := service("east-service"), service("west-service")
	run("east", "remote", "add", "east", east)
	run("west", "connect", west, "--name", "west", "--default", "--bdp")
	run("west", "remote", "default")
	run(east, "remote", "list", "--json")
	run(west, "remote", "show", "west")
	refuse("choose one", "-R", "east", "bdp", "scope", "--scope", west)
	refuse("does not apply", "-R", "east", "remote", "list")
	refuse("already exists", "remote", "add", "east", west)
	refuse("reserved", "remote", "add", "list", west)
	refuse("unknown remote", "-R", "missing", "bdp", "scope")
	run("west-service", "bdp", "scope", "--output-mode", "json")
	run("east-service", "-R", "east", "bdp", "scope", "--output-mode", "json")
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
	v0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"api_version":"v0","wire_revision":2,"project_id":"project-one"}`)
	}))
	defer v0.Close()
	run("project-one", "connect", v0.URL, "--name", "classic", "--v0", "--json")
	run("project-one", "-R", "classic", "context", "--json")
	refuse("projection requires", "remote", "classic", "--help")
	refuse("project", "connect", v0.URL, "--name", "wrong", "--expect-project-id", "other", "--default")
	refuse("unknown remote", "remote", "show", "wrong")
	run("west", "remote", "default")
	refuse("default", "remote", "remove", "west")
	run("east", "remote", "default", "east")
	run("west", "remote", "remove", "west")
	run("No default", "remote", "default", "--clear")
	refuse("unknown remote", "remote", "show", "west")
	if _, err := os.Stat(filepath.Join(dir, ".beads")); !os.IsNotExist(err) {
		t.Fatalf("workspace was modified: %v", err)
	}

	data, err := os.ReadFile(configPath)
	if err != nil || !strings.Contains(string(data), "# personal settings\nactor: demo") {
		t.Fatalf("lost user config: %s (%v)", data, err)
	}
	run("east", "remote", "default", "east")
	run("", "connect", west, "--bdp")
	run("west-service", "bdp", "scope", "--output-mode", "json")
	run("east-service", "--remote", "east", "bdp", "scope", "--output-mode", "json")
	run("west-service", "bdp", "scope", "--output-mode", "json")
}
