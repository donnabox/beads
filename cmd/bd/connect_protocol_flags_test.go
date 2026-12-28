package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestConnectProtocolAliases(t *testing.T) {
	cases := []struct {
		argv  []string
		want  string
		given bool
		bad   bool
	}{
		{nil, "", false, false},
		{[]string{"--bdp"}, "bdp", true, false},
		{[]string{"--v0"}, "v0", true, false},
		{[]string{"--protocol", "bdp"}, "bdp", true, false},
		{[]string{"--protocol", "bdp", "--bdp"}, "bdp", true, false},
		{[]string{"--protocol", "v0", "--v0"}, "v0", true, false},
		{[]string{"--bdp=false"}, "", false, false},
		{[]string{"--bdp", "--v0"}, "", true, true},
		{[]string{"--protocol", "v0", "--bdp"}, "", true, true},
		{[]string{"--protocol", "bdp", "--v0"}, "", true, true},
	}
	for _, tc := range cases {
		cmd := &cobra.Command{Use: "connect"}
		cmd.Flags().StringVar(&connectProtocol, "protocol", "", "")
		cmd.Flags().BoolVar(&connectBDP, "bdp", false, "")
		cmd.Flags().BoolVar(&connectV0, "v0", false, "")
		if err := cmd.Flags().Parse(tc.argv); err != nil {
			t.Fatalf("%q: %v", tc.argv, err)
		}
		got, given, err := connectProtocolChoice(cmd)
		if tc.bad {
			if err == nil {
				t.Errorf("%q = %q, want a usage error", tc.argv, got)
			}
			continue
		}
		if err != nil || got != tc.want || given != tc.given {
			t.Errorf("%q = %q, given=%v, %v; want %q, given=%v", tc.argv, got, given, err, tc.want, tc.given)
		}
	}
	connectProtocol, connectBDP, connectV0 = "", false, false
}

func TestMissingRootRoute(t *testing.T) {
	const miss = `{"code":"not_found","title":"Not Found","status":404,"request_id":"a","detail":"no such route on this server"}`
	const media = "application/problem+json"
	for _, tc := range []struct {
		name, raw, content string
		status             int
		want               bool
	}{
		{"native", miss, media + "; charset=utf-8", 404, true},
		{"generic", "{}", media, 404, false},
		{"duplicate", `{"code":"resource-not-found",` + miss[1:], media, 404, false},
		{"alias", `{"Code":"resource-not-found",` + miss[1:], media, 404, false},
		{"escaped", strings.Replace(miss, "such", `such\t`, 1), media, 404, false},
		{"media", miss, "application/json", 404, false},
		{"trailing", miss + "{}", media, 404, false},
		{"status", strings.Replace(miss, "404", "403", 1), media, 404, false},
		{"forbidden", miss, media, 403, false},
		{"denied", miss, media, 401, false},
		{"error", miss, media, 500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" || r.Method != "GET" {
					t.Error("unexpected request")
				}
				w.Header().Set("Content-Type", tc.content)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.raw)
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			c, err := wire.New(u, nil, wire.Options{Protocol: wire.ProtocolBDP, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, observed := c.DiscoveryJSON(t.Context(), "0.2.3-rc.8.1.1", false)
			if observed == nil || (observed == wire.ErrNativeRouteMiss) != tc.want {
				t.Fatalf("observed %v, want native miss %v", observed, tc.want)
			}
		})
	}
}

func TestDetectedDiscovery(t *testing.T) {
	const v = "0.2.3-rc.8.1.1"
	const root = `{"version":"0.2.3-rc.8.1.1"}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			name, service string
			success       bool
		}{
			{"current", root, true},
			{"future", `{"version":"0.2.3-rc.9"}`, false},
			{"duplicate", `{"version":"0.2.3-rc.8.1.1","version":"0.2.3-rc.8.1.1"}`, false},
			{"omitted", `{"version":"0.2.3-rc.8.1.1","supportedVersions":[]}`, false},
			{"legacy", `{"version":"0.2.3"}`, false},
			{"missingHeader", root, false}, {"duplicateHeader", root, false}, {"denied", root, false}, {"wrongHeader", root, false},
		} {
			t.Run(tc.name+mount, func(t *testing.T) {
				var paths []string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					paths = append(paths, r.RequestURI)
					if r.Method != "GET" || r.Header.Get("BDP-Version") != v || r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "" {
						t.Error("unexpected discovery request")
					}
					w.Header().Set("Content-Type", "application/json")
					if tc.name != "missingHeader" {
						w.Header().Set("BDP-Version", v)
					}
					if tc.name == "duplicateHeader" {
						w.Header().Add("BDP-Version", v)
					}
					if tc.name == "wrongHeader" {
						w.Header().Set("BDP-Version", "0.2.3")
					}
					if tc.name == "denied" {
						w.WriteHeader(403)
					}
					_, _ = io.WriteString(w, tc.service)
				}))
				u, err := url.Parse(srv.URL + mount)
				if err != nil {
					t.Fatal(err)
				}
				c, err := wire.New(u, nil, wire.Options{Protocol: wire.ProtocolBDP, HTTPClient: srv.Client()})
				if err != nil {
					t.Fatal(err)
				}
				hs, err := checkDetected(t.Context(), c)
				srv.Close()
				if (err == nil) != tc.success || len(paths) != 1 || paths[0] != mount {
					t.Fatalf("requests %v, error %v", paths, err)
				}
				if tc.success && (hs.Context != nil || hs.BDPVersion != v || !hs.V0NotOffered) {
					t.Fatal(hs)
				}
			})
		}
	}
}

func TestConnectAnonymousRoot(t *testing.T) {
	bd := buildBDForInitTests(t)
	const version = "0.2.3-rc.8.1.1"
	for _, mount := range []string{"/", "/v-bdp/", "/nested/bdp/"} {
		t.Run(mount, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				leg := requests.Add(1)
				if r.Method != "GET" || r.RequestURI != mount || r.Header.Get("Authorization") != "" || r.Header.Get("BDP-Version") != version || r.Header.Get("Accept") != "application/json" || r.Header.Get("Bd-Wire-Revision") != "" {
					t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
				}
				w.Header().Set("Content-Type", "application/json")
				if leg == 6 {
					http.NotFound(w, r)
					return
				}
				if leg == 1 {
					_, _ = io.WriteString(w, `{"version":"0.2.3"}`)
					return
				}
				w.Header().Set("BDP-Version", version)
				_, _ = io.WriteString(w, `{"version":"0.2.3-rc.8.1.1"}`)
			}))
			defer srv.Close()
			home := t.TempDir()
			run := func(ok bool, legs int32, args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), bd, args...)
				cmd.Dir = home
				cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "BEADS_HTTP_TOKEN=invalid"}
				var diagnostic strings.Builder
				cmd.Stderr = &diagnostic
				out, err := cmd.Output()
				both := string(out) + diagnostic.String()
				if (err == nil) != ok || requests.Load() != legs {
					t.Fatalf("%v: %v after %d requests: %s", args, err, requests.Load(), both)
				}
				for _, claim := range []string{"v0_operations", "v0 operations", "bd call", "not-offered", "does not offer"} {
					if strings.Contains(both, claim) {
						t.Errorf("unverified assertion for %v: %s", args, both)
					}
				}
				return string(out)
			}
			target := srv.URL + mount
			path := filepath.Join(home, ".beads", httpclient.TargetFileName)
			run(false, 1, "connect", target)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("legacy response changed selection")
			}
			run(false, 2, "connect", target, "--expect-project-id", "required")
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("pin was dropped")
			}
			run(true, 3, "connect", target)
			saved, err := httpclient.LoadTarget(filepath.Dir(path))
			if err != nil || !saved.AnonymousBDP || !saved.V0NotOffered || saved.Protocol != "bdp" {
				t.Fatalf("invalid saved selection: %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(raw), `"protocol": "bdp-anonymous"`) {
				t.Fatal("missing downgrade guard")
			}
			if got := strings.TrimSpace(run(true, 3, "connect")); got != target {
				t.Errorf("local status %q, want %q", got, target)
			}
			if got := run(true, 3, "connect", "--json"); strings.Contains(got, "bdp_version") || !strings.Contains(got, target) {
				t.Errorf("local JSON %s", got)
			}
			if got := run(true, 4, "connect", target, "--json"); !strings.Contains(got, version) {
				t.Errorf("missing selected version %s", got)
			}
			run(false, 5, "connect", target, "--expect-project-id", "required", "--json")
			run(false, 5, "bdp", "get", "example")
			run(false, 5, "show", "example/id")
			run(false, 5, "call", "core/show")
			run(false, 5, "list")
			run(true, 5, "connect", "--clear")
			// Clearing selects local Dolt. Start fresh so discovery is exercised.
			home = t.TempDir()
			path = filepath.Join(home, ".beads", httpclient.TargetFileName)
			run(false, 6, "connect", target)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("generic miss changed selection")
			}
		})
	}
}

func TestRehearsalEntrypointsExcluded(t *testing.T) {
	binary := buildBDForInitTests(t)
	for _, flag := range []string{"--rc8-read", "--rc811-workspace"} {
		t.Run(flag, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), binary, flag)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"HOME=" + cmd.Dir}
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "unknown flag: "+flag) {
				t.Fatalf("expected ordinary flag rejection for %q, got %v: %s", flag, err, out)
			}
		})
	}
}
