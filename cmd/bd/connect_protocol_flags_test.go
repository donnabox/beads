package main

import (
	"encoding/pem"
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
		{[]string{"--protocol", "auto"}, "auto", true, false},
		{[]string{"--protocol", "auto", "--bdp"}, "", true, true},
		{[]string{"--v0", "--protocol", "auto"}, "", true, true},
		{[]string{"--protocol="}, "", true, true},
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
			_, observed := c.DiscoveryJSON(t.Context(), "0.2.3-rc.8.1.3", false)
			if observed == nil || (observed == wire.ErrNativeRouteMiss) != tc.want {
				t.Fatalf("observed %v, want native miss %v", observed, tc.want)
			}
		})
	}
}

func TestDetectedDiscovery(t *testing.T) {
	const v = "0.2.3-rc.8.1.3"
	const root = `{"version":"0.2.3-rc.8.1.3"}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			name, service string
			success       bool
		}{
			{"current", root, true},
			{"future", `{"version":"0.2.3-rc.9"}`, false},
			{"duplicate", `{"version":"0.2.3-rc.8.1.3","version":"0.2.3-rc.8.1.3"}`, false},
			{"omitted", `{"version":"0.2.3-rc.8.1.3","supportedVersions":[]}`, false},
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
	const version = "0.2.3-rc.8.1.3"
	for _, mount := range []string{"/", "/v-bdp/", "/nested/bdp/"} {
		t.Run(mount, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				leg := requests.Add(1)
				if r.Method != "GET" || r.RequestURI != mount || r.Header.Get("Authorization") != "" || r.Header.Get("BDP-Version") != version || r.Header.Get("Accept") != "application/json" || r.Header.Get("Bd-Wire-Revision") != "" {
					t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
				}
				w.Header().Set("Content-Type", "application/json")
				if leg >= 6 {
					http.NotFound(w, r)
					return
				}
				if leg == 1 {
					_, _ = io.WriteString(w, `{"version":"0.2.3"}`)
					return
				}
				w.Header().Set("BDP-Version", version)
				_, _ = io.WriteString(w, `{"version":"0.2.3-rc.8.1.3"}`)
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
			// Ordinary Show, Call and List can now probe the saved root anonymously.
			// A generic miss must stop each before any other route.
			run(false, 6, "show", "example/id")
			run(false, 7, "call", "core/show")
			run(false, 8, "list")
			run(true, 8, "connect", "--clear")
			// Clearing selects local Dolt. Start fresh so discovery is exercised.
			home = t.TempDir()
			path = filepath.Join(home, ".beads", httpclient.TargetFileName)
			run(false, 9, "connect", target)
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

func TestSavedScope(t *testing.T) {
	bd := buildBDForInitTests(t)
	const v = "0.2.3-rc.8.1.3"
	const root = `{"version":"0.2.3-rc.8.1.3","revision":"live"}`
	const caps = `{"scope":{"revisionModel":"unversioned","idModel":"reusable","storageClasses":["ephemeral"],"provenance":false},"intrinsics":{"show":{},"list":{},"types":{},"operations":{}}}`
	const unsupported = `{"type":"tag:bdp.dev,2026:problem/unsupported-version","title":"Unavailable","status":406,"code":"unsupported-version","retry":"never"}`
	const denial = `{"type":"tag:bdp.dev,2026:problem/forbidden","title":"Forbidden","status":403,"code":"forbidden","retry":"never"}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, mode := range []string{"ok", "tls", "workspace-ca", "poison", "root-redirect", "caps-redirect", "denied", "mismatch", "none", "v0", "unsupported", "repeated", "conflicting", "bad-retry"} {
			t.Run(mount+mode, func(t *testing.T) {
				var n atomic.Int32
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					leg := n.Add(1)
					if r.Header.Get("Authorization") != "" || r.Method != "GET" || r.Header.Get("Accept") != "application/json" || r.Header.Get("BDP-Version") != v || r.Header.Get("Bd-Wire-Revision") != "" || leg == 1 && r.RequestURI != mount || leg == 2 && r.RequestURI != mount+"-/capabilities" {
						t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
					}
					if mode == "root-redirect" && leg == 1 || mode == "caps-redirect" && leg == 2 {
						http.Redirect(w, r, "/trap", 307)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("BDP-Version", v)
					switch mode {
					case "unsupported", "repeated", "conflicting", "bad-retry":
						w.Header().Del("BDP-Version")
						body := unsupported
						switch mode {
						case "repeated":
							w.Header().Add("BDP-Version", v)
							w.Header().Add("BDP-Version", v)
						case "conflicting":
							w.Header().Set("BDP-Version", "0.2.3")
						case "bad-retry":
							body = strings.Replace(body, "never", "after-state-change", 1)
						}
						w.Header().Set("Content-Type", "application/problem+json")
						w.WriteHeader(406)
						_, _ = io.WriteString(w, body)
						return
					}
					if leg == 1 {
						_, _ = io.WriteString(w, root)
						return
					}
					switch mode {
					case "denied":
						w.Header().Set("Content-Type", "application/problem+json")
						w.WriteHeader(403)
						_, _ = io.WriteString(w, denial)
						return
					case "mismatch":
						w.Header().Set("BDP-Version", "0.2.3")
					}
					_, _ = io.WriteString(w, caps)
				}))
				if mode == "tls" || mode == "workspace-ca" {
					srv.StartTLS()
				} else {
					srv.Start()
				}
				defer srv.Close()
				home := t.TempDir()
				dir := filepath.Join(home, ".beads")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				u, err := url.Parse(srv.URL + mount)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"backend":"http"}`), 0600); err != nil {
					t.Fatal(err)
				}
				target := httpclient.Target{BaseURL: u, Protocol: "bdp", V0NotOffered: true, AnonymousBDP: true}
				if mode == "tls" || mode == "workspace-ca" {
					certDir := t.TempDir()
					if mode == "workspace-ca" {
						certDir = home
					}
					target.CAFile = filepath.Join(certDir, "ca.pem")
					if err := os.WriteFile(target.CAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "v0" {
					target.AnonymousBDP = false
					target.Protocol = ""
					target.V0NotOffered = false
				}
				if mode != "none" {
					if err := httpclient.SaveTarget(dir, target); err != nil {
						t.Fatal(err)
					}
				}
				read := func() string {
					p, e := os.ReadFile(filepath.Join(dir, httpclient.TargetFileName))
					if e != nil && !(mode == "none" && os.IsNotExist(e)) {
						t.Fatal(e)
					}
					return string(p)
				}
				before := read()
				cmd := exec.CommandContext(t.Context(), bd, "scope")
				cmd.Dir = home
				cmd.Env = []string{"HOME=" + home, "BEADS_DIR=" + dir, "PATH=" + os.Getenv("PATH")}
				token := u.Host + "=synthetic"
				if mode == "poison" {
					token = "invalid"
				}
				cmd.Env = append(cmd.Env, "BEADS_HTTP_TOKEN="+token)
				out, _ := cmd.Output()
				want, legs, body := 5, int32(2), ""
				switch mode {
				case "unsupported":
					want, legs, body = 4, 1, unsupported+"\n"
				case "repeated", "conflicting", "bad-retry":
					legs = 1
				case "none", "v0", "workspace-ca":
					legs = 0
				case "root-redirect":
					legs = 1
				case "ok", "tls", "poison":
					want = 0
					body = `{"service":` + root + `,"capabilities":` + caps + "}\n"
				case "denied":
					want = 4
					body = denial + "\n"
				}
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || string(out) != body || n.Load() != legs || before != read() {
					t.Fatalf("scope state=%v got %q requests=%d", cmd.ProcessState, out, n.Load())
				}
			})
		}
	}
}

func TestSavedInventory(t *testing.T) {
	bd := buildBDForInitTests(t)
	const v = "0.2.3-rc.8.1.3"
	const caps = `{"scope":{"revisionModel":"versioned","idModel":"permanent","storageClasses":["durable"],"provenance":true},"intrinsics":{"show":{},"list":{},"types":{},"operations":{}}}`
	const typesBody = `[{"id":{"id":"model/B","rev":"one"},"type":"BeadType","body":{"memberName":"B","bodySchema":{"kind":"record","properties":[]},"supertypes":[]}},{"id":{"id":"model/R","rev":"two"},"type":"RelationshipType","body":{"memberName":"R","bodySchema":{"kind":"record","properties":[]},"supertypes":[]}}]`
	const opsBody = `[{"id":{"id":"tools/find","rev":"three"},"type":"Operation","body":{"memberName":"find","signature":{}}}]`
	const unacceptable = `{"type":"tag:bdp.dev,2026:problem/not-acceptable","title":"Not Acceptable","code":"not-acceptable","status":406,"retry":"never"}`
	const forbidden = `{"type":"tag:bdp.dev,2026:problem/forbidden","title":"Forbidden","code":"forbidden","status":403,"retry":"never"}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, index := range []string{"types", "operations"} {
			for _, mode := range []string{"whole", "empty", "denied", "malformed", "truncated", "wrong", "discovery", "redirect", "flags", "pin", "stray", "lines", "lines-empty", "lines-late", "lines-blank", "lines-duplicate", "lines-unfinished", "lines-media", "lines-next", "lines-close", "lines-chunked", "lines-406", "md", "md-empty", "md-media", "md-next", "md-cut", "md-wrong", "md-dup", "md-406"} {
				if (mode == "flags" || mode == "stray") && index != "types" {
					continue
				}
				t.Run(mount+index+"-"+mode, func(t *testing.T) {
					body := typesBody
					if index == "operations" {
						body = opsBody
					}
					markdown := strings.HasPrefix(mode, "md")
					front := "---\n" + body + "\n---\n# Example\n\nLiteral **summary**"
					if mode == "md-empty" {
						front = "---\n[]\n---\n"
					}
					lines := strings.HasPrefix(mode, "lines")
					raw := " " + strings.ReplaceAll(body[1:len(body)-1], "},{", "}\n{") + " \n"
					var requests atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						n := requests.Add(1)
						want := []string{mount, mount + "-/capabilities", mount + "-/" + index}
						accept := "application/json"
						if n == 3 && markdown {
							accept = "text/markdown"
						}
						if n == 3 && lines {
							accept = "application/jsonl"
						}
						if n > 3 || r.RequestURI != want[n-1] || r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("Bd-Wire-Revision") != "" || r.Header.Get("BDP-Version") != v || r.Header.Get("Accept") != accept {
							t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
							return
						}
						w.Header().Set("BDP-Version", v)
						w.Header().Set("Content-Type", "application/json")
						if n == 1 {
							_, _ = io.WriteString(w, `{"version":"0.2.3-rc.8.1.3"}`)
							return
						}
						if n == 2 {
							if mode == "discovery" {
								_, _ = io.WriteString(w, "{}")
							} else {
								_, _ = io.WriteString(w, caps)
							}
							return
						}
						if markdown {
							w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
							data := front
							switch mode {
							case "md-406":
								w.Header().Set("Content-Type", "application/problem+json")
								w.WriteHeader(406)
								data = unacceptable
							case "md-media":
								w.Header().Set("Content-Type", "application/json")
							case "md-next":
								w.Header().Set("Link", `</else>; rel="next"`)
							case "md-cut":
								data = "---\n" + body + "\n---"
							case "md-wrong":
								data = "---\n[null]\n---\n"
							case "md-dup":
								data = strings.Replace(front, `"type":`, `"type":"Operation","type":`, 1)
							}
							_, _ = io.WriteString(w, data)
							return
						}
						if lines {
							w.Header().Set("Content-Type", "application/jsonl")
							switch mode {
							case "lines-empty":
								return
							case "lines-late":
								_, _ = io.WriteString(w, raw+"null\n")
								return
							case "lines-blank":
								_, _ = io.WriteString(w, raw+"\n")
								return
							case "lines-duplicate":
								_, _ = io.WriteString(w, raw+raw)
								return
							case "lines-unfinished":
								_, _ = io.WriteString(w, strings.TrimSuffix(raw, "\n"))
								return
							case "lines-media":
								w.Header().Set("Content-Type", "application/json")
							case "lines-next":
								w.Header().Set("Link", `</untrusted>; rel="next"`)
							case "lines-close":
								w.Header().Set("Transfer-Encoding", "identity")
								w.Header().Set("Connection", "close")
								w.WriteHeader(200)
								_ = http.NewResponseController(w).Flush()
							case "lines-chunked":
								_ = http.NewResponseController(w).Flush()
							case "lines-406":
								w.Header().Set("Content-Type", "application/problem+json")
								w.WriteHeader(406)
								_, _ = io.WriteString(w, unacceptable)
								return
							}
							_, _ = io.WriteString(w, raw)
							return
						}
						switch mode {
						case "empty":
							_, _ = io.WriteString(w, "[]")
							return
						case "malformed":
							_, _ = io.WriteString(w, body[:len(body)-1]+",null]")
							return
						case "truncated":
							w.Header().Set("Link", `</elsewhere>; rel="next"`)
						case "wrong":
							w.Header().Set("BDP-Version", "0.2.3")
						case "denied":
							w.Header().Set("Content-Type", "application/problem+json")
							w.WriteHeader(403)
							_, _ = io.WriteString(w, forbidden)
							return
						case "redirect":
							http.Redirect(w, r, "/unexpected", 307)
							return
						}
						_, _ = io.WriteString(w, body)
					}))
					defer srv.Close()
					home := t.TempDir()
					dir := filepath.Join(home, ".beads")
					if err := os.Mkdir(dir, 0700); err != nil {
						t.Fatal(err)
					}
					if mode != "stray" {
						if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"backend":"http"}`), 0600); err != nil {
							t.Fatal(err)
						}
					}
					u, err := url.Parse(srv.URL + mount)
					if err != nil {
						t.Fatal(err)
					}
					target := httpclient.Target{BaseURL: u, Protocol: "bdp", AnonymousBDP: true, V0NotOffered: true}
					if err = httpclient.SaveTarget(dir, target); err != nil {
						t.Fatal(err)
					}
					if mode == "pin" {
						path := filepath.Join(dir, httpclient.TargetFileName)
						data, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						if err = os.WriteFile(path, append([]byte(`{"expect_project_id":"unverifiable",`), data[1:]...), 0600); err != nil {
							t.Fatal(err)
						}
					}
					args := []string{index, "--json"}
					if markdown {
						args = []string{"--output-format", "markdown", index}
						if index == "operations" {
							args = []string{index, "--output-format=markdown"}
						}
					}
					if lines {
						args = []string{"--output-format", "jsonl", index}
						if index == "operations" {
							args = []string{index, "--output-format=jsonl"}
						}
					}
					want, n, stdout := 5, int32(3), ""
					switch mode {
					case "md", "md-empty":
						want, stdout = 0, front
					case "lines", "lines-chunked":
						want, stdout = 0, raw
					case "lines-empty":
						want = 0
					case "lines-406", "md-406":
						want, stdout = 4, unacceptable+"\n"
					case "flags":
						args = append(args, "--sections")
						want, n = 1, 0
						stdout = "{\n  \"error\": \"BDP types takes no arguments or --sections\",\n  \"schema_version\": 1\n}\n"
					case "stray", "pin":
						n = 0
					case "discovery":
						n = 2
					case "whole":
						want, stdout = 0, body+"\n"
					case "empty":
						want, stdout = 0, "[]\n"
					case "denied":
						want, stdout = 4, forbidden+"\n"
					}
					cmd := exec.CommandContext(t.Context(), bd, args...)
					cmd.Dir = home
					cmd.Env = []string{"HOME=" + home, "BEADS_DIR=" + dir, "PATH=" + os.Getenv("PATH"), "BEADS_HTTP_TOKEN=invalid"}
					var stderr strings.Builder
					cmd.Stderr = &stderr
					out, _ := cmd.Output()
					if mode == "stray" {
						if requests.Load() != 0 || string(out) == body+"\n" {
							t.Fatal("stray target selected")
						}
						return
					}
					if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || requests.Load() != n || string(out) != stdout {
						t.Fatalf("got %v, %d requests, %s %s", cmd.ProcessState, requests.Load(), out, stderr.String())
					}
				})
			}
		}
	}
}

func TestGlobalOutputFormat(t *testing.T) {
	bd := buildBDForInitTests(t)
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run(mount, func(t *testing.T) {
			var count atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := count.Add(1)
				path := mount
				if n%2 == 0 {
					path += "-/capabilities"
				}
				if r.Method != "GET" || r.RequestURI != path || r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "" {
					t.Errorf("unexpected: %s %s", r.Method, r.RequestURI)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("BDP-Version", "0.2.3-rc.8.1.3")
				if n%2 == 1 {
					_, _ = io.WriteString(w, `{"version":"0.2.3-rc.8.1.3"}`)
					return
				}
				_, _ = io.WriteString(w, `{"scope":{"revisionModel":"versioned","idModel":"permanent","storageClasses":["durable"],"provenance":true},"intrinsics":{"show":{},"list":{},"types":{},"operations":{}}}`)
			}))
			defer srv.Close()
			home := t.TempDir()
			dir := filepath.Join(home, ".beads")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"backend":"http"}`), 0600); err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(srv.URL + mount)
			if err != nil {
				t.Fatal(err)
			}
			if err := httpclient.SaveTarget(dir, httpclient.Target{BaseURL: u, Protocol: "bdp", AnonymousBDP: true, V0NotOffered: true}); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				args       string
				exit, gets int
				contains   string
			}{
				{"--output-format json scope", 0, 2, `"capabilities":`},
				{"connect --json=false --output-format=json", 0, 0, srv.URL},
				{"scope --output-format=json", 0, 2, `"service":`},
				{"--output-format json connect", 0, 0, srv.URL},
				{"connect --output-format json", 0, 0, srv.URL},
				{"--output-format json scope --output-format json", 1, 0, ""},
				{"scope --output-format bogus", 1, 0, ""},
				{"--output-mode json scope", 1, 0, ""},
				{"scope --output-mode json", 1, 0, ""},
				{"scope --output-format --json", 1, 0, ""},
				{"scope --output-format=", 1, 0, ""},
			} {
				count.Store(0)
				cmd := exec.CommandContext(t.Context(), bd, strings.Fields(tc.args)...)
				cmd.Dir = home
				cmd.Env = []string{"HOME=" + home, "BEADS_DIR=" + dir, "PATH=" + os.Getenv("PATH")}
				var stderr strings.Builder
				cmd.Stderr = &stderr
				out, _ := cmd.Output()
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit || int(count.Load()) != tc.gets || !strings.Contains(string(out), tc.contains) || tc.exit == 0 && !strings.HasPrefix(string(out), "{") {
					t.Errorf("%s: got %v %d requests %q %s", tc.args, cmd.ProcessState, count.Load(), out, stderr.String())
				}
			}
		})
	}
}

func TestDiscoveryMetadata(t *testing.T) {
	bd := buildBDForInitTests(t)
	const v = "0.2.3-rc.8.1.3"
	const caps = `{"scope":{"revisionModel":"versioned","idModel":"permanent","storageClasses":["durable"],"provenance":true},"intrinsics":{"show":{},"list":{},"types":{},"operations":{}},"requestMetadata":[{"name":"Budget","type":{"kind":"scalar","of":"integer"},"default":1.0},{"name":"region","required":true,"type":{"kind":"scalar","of":"string"}}],"replyMetadata":[{"name":"ok","type":{"kind":"scalar","of":"bool"},"required":true}]}`
	const mixed = `{"Budget":9007199254740993,"tags":[null,"π"],"budget":false}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			name, raw  string
			exit, gets int
		}{
			{"scope", mixed, 0, 4}, {"types", mixed, 0, 3}, {"operations", mixed, 0, 3}, {"empty", "{}", 0, 2}, {"undeclared", mixed, 0, 3}, {"bad", "[]", 1, 0}, {"duplicate", `{"nested":{"a":1,"\u0061":2}}`, 1, 0}, {"reserved", `{"OutputMode":null}`, 1, 0}, {"fraction", `{"Budget":0.01}`, 1, 2}, {"missing-reply", mixed, 5, 2}, {"bad-reply", mixed, 5, 2}, {"late", mixed, 5, 3}, {"both-invalid", mixed, 5, 2},
		} {
			t.Run(mount+tc.name, func(t *testing.T) {
				var count atomic.Int32
				command := "types"
				if tc.name == "scope" || tc.name == "empty" {
					command = "scope"
				} else if tc.name == "operations" {
					command = "operations"
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := int(count.Add(1))
					path := mount
					if n == 2 || n == 4 {
						path += "-/capabilities"
					} else if n == 3 && command != "scope" {
						path += "-/" + command
					}
					if r.RequestURI != path || r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("BDP-Version") != v {
						t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
					}
					budget, extra := "", ""
					if n > 2 {
						budget = "9007199254740993"
						extra = `{"budget":false,"tags":[null,"\u03c0"]}`
						if tc.name == "undeclared" {
							budget = ""
							extra = `{"Budget":9007199254740993,"budget":false,"tags":[null,"\u03c0"]}`
						}
					}
					if r.Header.Get("BDP-Meta-Budget") != budget || r.Header.Get("BDP-Request-Metadata") != extra || r.Header.Get("BDP-Meta-region") != "" {
						t.Errorf("bad metadata leg %d", n)
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("BDP-Version", v)
					if !((tc.name == "missing-reply" || tc.name == "both-invalid") && n == 1) {
						w.Header().Set("BDP-Meta-ok", "true")
					}
					if tc.name == "both-invalid" && n == 2 {
						w.Header().Set("BDP-Meta-ok", "42")
					}
					if tc.name == "bad-reply" && n == 2 || tc.name == "late" && n == 3 {
						w.Header().Add("BDP-Meta-ok", "true")
					}
					switch path {
					case mount:
						_, _ = io.WriteString(w, `{"version":"0.2.3-rc.8.1.3"}`)
					case mount + "-/capabilities":
						data := caps
						if tc.name == "undeclared" {
							data = strings.Split(caps, `,"requestMetadata"`)[0] + `,"replyMetadata":` + strings.Split(caps, `,"replyMetadata":`)[1]
						}
						_, _ = io.WriteString(w, data)
					default:
						_, _ = io.WriteString(w, "[]")
					}
				}))
				defer srv.Close()
				home := t.TempDir()
				dir := filepath.Join(home, ".beads")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"backend":"http"}`), 0600); err != nil {
					t.Fatal(err)
				}
				u, err := url.Parse(srv.URL + mount)
				if err != nil {
					t.Fatal(err)
				}
				if err := httpclient.SaveTarget(dir, httpclient.Target{BaseURL: u, Protocol: "bdp", AnonymousBDP: true, V0NotOffered: true}); err != nil {
					t.Fatal(err)
				}
				args := []string{"--request-metadata", tc.raw, command}
				if command == "operations" {
					args = []string{command, "--request-metadata=" + tc.raw}
				}
				cmd := exec.CommandContext(t.Context(), bd, args...)
				cmd.Dir = home
				cmd.Env = []string{"HOME=" + home, "BEADS_DIR=" + dir, "PATH=" + os.Getenv("PATH")}
				var stderr strings.Builder
				cmd.Stderr = &stderr
				out, _ := cmd.Output()
				if tc.name == "both-invalid" && !strings.Contains(stderr.String(), "invalid reply metadata type") {
					t.Errorf("expected capabilities error before root: %s", stderr.String())
				}
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit || int(count.Load()) != tc.gets || (len(out) > 0) != (tc.exit == 0) {
					t.Fatalf("got %v %d requests %s %s", cmd.ProcessState, count.Load(), out, stderr.String())
				}
			})
		}
	}
}

func TestIndexTerminal(t *testing.T) {
	var out strings.Builder
	if err := renderIndex(&out, []byte(`[{"id":{"id":"a","rev":"r"},"type":"Operation","body":{"a":"\u001b[2J`+"\u202e"+`","n":9007199254740993,"ok":false}}]`)); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if strings.ContainsAny(s, "\x1b\u202e") || !strings.Contains(s, `"a"  "Operation"`) || !strings.Contains(s, `"rev":"r"`) || !strings.Contains(s, "9007199254740993") || !strings.Contains(s, "false") {
		t.Fatal(s)
	}
}

func TestSavedApplication(t *testing.T) {
	bd := buildBDForInitTests(t)
	const v = "0.2.3-rc.8.1.3"
	for _, mount := range []string{"/", "/v-bdp/"} {
		t.Run(mount, func(t *testing.T) {
			var count atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, mount) || r.Header.Get("Authorization") != "" || r.Header.Get("BDP-Version") != v || r.Header.Get("Accept") != "application/json" {
					t.Errorf("unexpected request %s", r.URL)
					return
				}
				w.Header().Set("BDP-Version", v)
				w.Header().Set("Content-Type", "application/json")
				switch strings.TrimPrefix(r.RequestURI, mount) {
				case "":
					_, _ = io.WriteString(w, `{"version":"0.2.3-rc.8.1.3"}`)
				case "-/capabilities":
					_, _ = io.WriteString(w, `{"scope":{"revisionModel":"versioned","idModel":"permanent","storageClasses":["durable"],"provenance":true},"intrinsics":{"show":{},"list":{},"types":{},"operations":{},"revisions":{}}}`)
				case "-/operations", "-/types", "-/list?limit=2", "-/list?body.count=43", "-/list?body.count=43&body.active=true":
					_, _ = io.WriteString(w, "[]")
				case "a/b/-/revisions?limit=1":
					w.Header().Set("Link", "<other>; rel=prev, <?limit=1&after=r%2B1>; rel=\"next\"")
					_, _ = io.WriteString(w, `[{"type":"Bin","id":{"id":"a/b","rev":"p+1"},"body":{}}]`)
				case "a/b/-/revisions?limit=1&after=r%2B1":
					_, _ = io.WriteString(w, `[{"type":"Bin","id":{"id":"a/b","rev":"p2"},"retired":true,"body":null}]`)
				case "a/b?revision=p%2B1":
					_, _ = io.WriteString(w, `{"type":"Bin","id":{"id":"a/b","rev":"p+1"},"body":{}}`)
				default:
					t.Errorf("unexpected path %s", r.RequestURI)
				}
			}))
			defer srv.Close()
			home := t.TempDir()
			dir := filepath.Join(home, ".beads")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			meta := filepath.Join(dir, "metadata.json")
			const data = `{"backend":"http"}`
			if err := os.WriteFile(meta, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(srv.URL + mount)
			if err != nil {
				t.Fatal(err)
			}
			if err := httpclient.SaveTarget(dir, httpclient.Target{BaseURL: u, Protocol: "bdp", AnonymousBDP: true, V0NotOffered: true}); err != nil {
				t.Fatal(err)
			}
			for command, topics := range map[string][]string{
				"list":   {"--where", "count = 43", "bd operations", "whole", "--include", "--omit", "--expand"},
				"show":   {"--include", "--omit", "--expand", "whole"},
				"create": {"--id-prefix", "literal", "delegate"},
				"delete": {"--if-affected", "--dry-run=false", "membership"},
				"export": {"--data-only", "partial", "matching installed packages"},
			} {
				count.Store(0)
				proc := exec.CommandContext(t.Context(), bd, command, "--help")
				proc.Dir = home
				proc.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "BD_DISABLE_METRICS=1", "BD_DISABLE_EVENT_FLUSH=1"}
				out, err := proc.CombinedOutput()
				if err != nil || count.Load() != 0 {
					t.Errorf("%s help: %v requests %d", command, err, count.Load())
				}
				if command == "list" && strings.Contains(string(out), "(default 50)") || command == "create" && strings.Contains(string(out), `(default "task")`) {
					t.Errorf("%s printed native defaults", command)
				}
				for _, topic := range topics {
					if !strings.Contains(string(out), topic) {
						t.Errorf("%s help missing %s", command, topic)
					}
				}
			}
			for _, kind := range []string{"intrinsic", "ephemeral", "urn"} {
				source, class := "https://example.org"+mount, kind
				if kind == "urn" {
					source, class = "urn:example:x", "durable"
				}
				raw := `{"kind":"export-begin","scope":"` + source + `","cursor":"s"}
{"id":{"id":"a","rev":"1"},"type":"Note","storageClass":"` + class + `","body":{}}
{"kind":"export-end","count":1}
`
				if err := os.WriteFile(filepath.Join(home, kind+".jsonl"), []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, tc := range []struct {
				argv     string
				status   int
				requests int32
			}{
				{"--output-format json list --limit 2", 0, 5},
				{"show a/b@p+1 --output-format=json", 0, 5},
				{"create --id demo --type Bin --authority urn:example:bins --properties {}", 3, 4},
				{"create --type Bin --body {}", 3, 4},
				{"update demo --if-revision a --properties {}", 3, 4},
				{"update demo --if-revision a --if-revision a --properties {}", 1, 0},
				{"create --type Bin --body {} --properties {}", 1, 0},
				{"update demo@p --properties {}", 1, 0},
				{"list --closed", 1, 0},
				{"list\t--where\tcount =  43", 0, 5},
				{"list\t--where\tcount =  43\t--where\tactive = true", 0, 5},
				{"list\t--where\tcount > 43", 1, 4},
				{"list\t--where\tcount = 43 OR count = 44", 1, 0},
				{"list\t--where\tcount = 43 and", 1, 0},
				{"list\t--where\tcount in 43", 1, 0},
				{"list\t--where\tcount = 43\t--where\tcount = 42", 1, 4},
				{"create --type Bin --id-prefix notes/", 3, 4},
				{"create --type Bin --id-prefix notes/ --id x", 1, 0},
				{"delete demo --if-affected token", 1, 0},
				{"export --data-only", 3, 4},
				{"export --data-only=false", 3, 4},
				{"export --data-only=false --data-only", 1, 0},
				{"export --data-only=0", 1, 0},
				{"export --data-only --history", 1, 0},
				{"export --history --data-only", 1, 0},
				{"create --id=--demo --type Bin --properties {}", 3, 4},
				{"create --id --demo --type Bin --properties {}", 1, 0},
				{"update demo --if-revision --other --properties {}", 1, 0},
				{"--request-metadata {\"a\":1} create --type Bin --properties {}", 1, 0},
				{"create --type Bin --properties {} --request-metadata={\"a\":1}", 1, 0},
				{"--output-format markdown update demo --properties {}", 1, 0},
				{"update demo --properties {} --output-format=jsonl", 1, 0},
				{"show demo --output-format=page", 1, 0},
				{"list --output-format json --output-format json", 1, 0},
				{"show", 1, 0},
				{"delete demo", 3, 4},
				{"delete --target demo --if-revision r --dry-run=false", 3, 4},
				{"delete demo --dry-run=true --dry-run=false", 1, 0},
				{"core delete demo --dry-run=0", 1, 0},
				{"core delete demo --dry-run=true --dry-run=false", 1, 0},
				{"core delete demo --cascade=false --cascade=true", 1, 0},
				{"core delete demo --cascade=1", 1, 0},
				{"core update demo --patch-properties=[] --patch-properties=[]", 1, 0},
				{"update demo --patch-metadata=[] --patch-metadata=[]", 1, 0},
				{"update demo --replace-metadata={} --replace-metadata={}", 1, 0},
				{"delete demo --dry-run=0", 1, 0},
				{"delete demo --force", 1, 0},
				{"delete demo@r", 1, 0},
				{"delete demo --target demo", 1, 0},
				{"delete demo --if-revision r --if-revision r", 1, 0},
				{"revisions a/b --limit 1", 0, 6},
				{"revisions a/b --limit 0", 1, 0},
				{"revisions a/b@r", 1, 0},
				{"export", 3, 4},
				{"--output-format jsonl export --history=false", 3, 4},
				{"export --history=true", 1, 0},
				{"export --all", 1, 0},
				{"export --output-format json", 1, 0},
				{"export --request-metadata={\"x\":true}", 1, 0},
				{"import - --dry-run=true", 3, 4},
				{"import --file intrinsic.jsonl", 5, 0},
				{"import --file ephemeral.jsonl", 5, 0},
				{"import --file urn.jsonl", 5, 0},
				{"import --file - --conflict=replace", 3, 4},
				{"import --input - --conflict skip --dry-run=false", 3, 4},
				{"import --file missing.jsonl", 5, 0},
				{"import - --file other", 1, 0},
				{"import --file - --input -", 1, 0},
				{"import - --dry-run=0", 1, 0},
				{"import - --conflict skip --conflict skip", 1, 0},
				{"import - --conflict skip --output-format jsonl", 1, 0},
				{"import - --allow-stale", 1, 0},
				// RC813 reads stdin by default. This peer offers no Import.
				{"import", 3, 4},
				{"core import --dry-run=true", 3, 4},
				{"core import --dry-run=true --dry-run=false", 1, 0},
				{"core export --data-only --output-format jsonl", 3, 4},
				{"core export --data-only --data-only=false", 1, 0},
				{"list --include-system --include-system", 1, 0},
				{"core list --include-system --include-system", 1, 0},
			} {
				count.Store(0)
				argv := strings.Fields(tc.argv)
				if strings.Contains(tc.argv, "\t") {
					argv = strings.Split(tc.argv, "\t")
				}
				proc := exec.CommandContext(t.Context(), bd, argv...)
				proc.Stdin = strings.NewReader(`{"kind":"export-begin","scope":"https://example.org/","cursor":"cursor","history":false}
{"kind":"export-end","count":0}
`)
				proc.Dir = home
				proc.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "BEADS_HTTP_TOKEN=invalid", "BD_DISABLE_METRICS=1", "BD_DISABLE_EVENT_FLUSH=1"}
				output, _ := proc.CombinedOutput()
				if proc.ProcessState == nil || proc.ProcessState.ExitCode() != tc.status || count.Load() != tc.requests {
					t.Errorf("%s got %v requests %d output %s", tc.argv, proc.ProcessState, count.Load(), output)
				}
				if b, err := os.ReadFile(meta); err != nil || string(b) != data {
					t.Fatal("metadata changed")
				}
			}
		})
	}
}

func TestScopeMarkdownPair(t *testing.T) {
	bd := buildBDForInitTests(t)
	const v = "0.2.3-rc.8.1.3"
	const root = `{"version":"0.2.3-rc.8.1.3"}`
	const caps = `{"scope":{"revisionModel":"versioned","idModel":"permanent","storageClasses":["durable"],"provenance":true},"intrinsics":{"show":{},"list":{},"types":{},"operations":{}}}`
	const serviceMD = "---\nversion: 0.2.3-rc.8.1.3\n$bdp: {bodyProperty: about}\n---\nA\n---\nverbatim with no final LF"
	const capsMD = "---\n" + caps + "\n---\n# Capabilities\r\n"
	const refusal = `{"type":"tag:bdp.dev,2026:problem/not-acceptable","title":"Not Acceptable","code":"not-acceptable","status":406,"retry":"never"}`
	const denial = `{"type":"tag:bdp.dev,2026:problem/forbidden","title":"Forbidden","code":"forbidden","status":403,"retry":"never"}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			mode         string
			status, gets int
			want         string
		}{
			{"pipe", 0, 4, serviceMD + capsMD}, {"drift", 5, 3, ""}, {"lost", 5, 3, ""}, {"stable", 0, 4, strings.Replace(serviceMD, "$bdp", "scope: urn:scope:A\n$bdp", 1) + capsMD}, {"metadata", 0, 4, serviceMD + capsMD}, {"406", 4, 4, refusal + "\n"}, {"denied", 4, 4, denial + "\n"}, {"truncated", 5, 4, ""}, {"bad-root", 5, 3, ""}, {"duplicate", 5, 4, ""}, {"wrong-media", 5, 4, ""},
		} {
			t.Run(mount+tc.mode, func(t *testing.T) {
				var count atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := int(count.Add(1))
					path, accept, body := mount, "application/json", root
					if n%2 == 0 {
						path += "-/capabilities"
						body = caps
					}
					if n > 2 {
						accept = "text/markdown"
						body = serviceMD
					}
					meta := ""
					if tc.mode == "metadata" && n > 2 {
						meta = `{"region":"north"}`
					}
					if r.Method != "GET" || r.RequestURI != path || r.Header.Get("Accept") != accept || r.Header.Get("BDP-Version") != v || r.Header.Get("Authorization") != "" || r.Header.Get("BDP-Request-Metadata") != meta {
						t.Errorf("unexpected leg %d %s %s", n, r.Method, r.RequestURI)
					}
					w.Header().Set("BDP-Version", v)
					w.Header().Set("Content-Type", accept)
					if n == 1 && (tc.mode == "drift" || tc.mode == "lost" || tc.mode == "stable") {
						body = strings.Replace(root, "}", `,"scope":"urn:scope:A","about":"initial"}`, 1)
					}
					if n == 3 && (tc.mode == "drift" || tc.mode == "stable") {
						scope := "urn:scope:A"
						if tc.mode == "drift" {
							scope = "urn:scope:a"
						}
						body = strings.Replace(serviceMD, "$bdp", "scope: "+scope+"\n$bdp", 1)
					}
					if n == 3 && tc.mode == "bad-root" {
						body = strings.Replace(serviceMD, "about", "other", 1)
					}
					if n == 4 {
						body = capsMD
						switch tc.mode {
						case "406":
							w.Header().Set("Content-Type", "application/problem+json")
							w.WriteHeader(406)
							body = refusal
						case "denied":
							w.Header().Set("Content-Type", "application/problem+json")
							w.WriteHeader(403)
							body = denial
						case "truncated":
							body = "---\n" + caps
						case "duplicate":
							body = "---\nscope: {}\nscope: {}\n---\n"
						case "wrong-media":
							w.Header().Set("Content-Type", "application/json")
							body = caps
						}
					}
					_, _ = io.WriteString(w, body)
				}))
				defer srv.Close()
				home := t.TempDir()
				dir := filepath.Join(home, ".beads")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"backend":"http"}`), 0600); err != nil {
					t.Fatal(err)
				}
				u, err := url.Parse(srv.URL + mount)
				if err != nil {
					t.Fatal(err)
				}
				if err = httpclient.SaveTarget(dir, httpclient.Target{BaseURL: u, Protocol: "bdp", AnonymousBDP: true, V0NotOffered: true}); err != nil {
					t.Fatal(err)
				}
				args := []string{"scope", "--output-format", "markdown"}
				if mount == "/" {
					args = []string{"--output-format=markdown", "scope"}
				}
				if tc.mode == "metadata" {
					args = append(args, "--request-metadata", `{"region":"north"}`)
				}
				cmd := exec.CommandContext(t.Context(), bd, args...)
				cmd.Dir = home
				cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "BD_DISABLE_METRICS=1", "BD_DISABLE_EVENT_FLUSH=1"}
				out, _ := cmd.Output()
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.status || int(count.Load()) != tc.gets || string(out) != tc.want {
					t.Errorf("exit %v gets %d out %q", cmd.ProcessState, count.Load(), out)
				}
			})
		}
	}
}

func TestScopeTerminalControls(t *testing.T) {
	var text strings.Builder
	docs := [2][]byte{[]byte("root\x1b[2J\r"), []byte("caps\u202e\n")}
	if err := writeScopeMarkdown(&text, docs, true); err != nil {
		t.Fatal(err)
	}
	if text.String() != "== Service ==\nroot\\u001b[2J\\u000d\n== Capabilities ==\ncaps\\u202e\n" {
		t.Fatal(text.String())
	}
}

func TestSavedChanges(t *testing.T) {
	bd := buildBDForInitTests(t)
	const event = `{"epoch":"e","ordinal":8,"transaction":"tx","lastInTransaction":false,"at":"2026-01-02T03:04:05Z","kind":"created","subject":{"id":"a","rev":"r"},"representation":{"id":{"id":"a","rev":"r"},"type":"Note","body":9007199254740993}}`
	const live = "id: e:8\ndata: " + event + "\n\n"
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			argv, query, accept, body, want string
			code, gets                      int
		}{
			{"changes", "", "application/jsonl", event + "\n", event + "\n", 0, 3},
			{"--output-format jsonl changes --after 0", "after=0", "application/jsonl", "", "", 0, 3},
			{"changes --limit 1 --after 3 --epoch e --output-format sse", "epoch=e&after=3&limit=1", "text/event-stream", live, live, 0, 3},
			{"changes --limit 1 --output-format=sse", "limit=1", "text/event-stream", ":keep\rdata: {}\r\r:tail\n" + live, "", 5, 3},
			{"changes --output-format=sse", "", "text/event-stream", live + "id: e:9\n", live, 5, 3},
			{"changes --after 8 --epoch e", "epoch=e&after=8", "application/jsonl", event + "\n", "", 5, 3},
			{"changes --epoch other", "epoch=other", "application/jsonl", "", "", 5, 3},
			{"changes --limit 1", "limit=1", "application/jsonl", event + "\n" + strings.Replace(event, ":8,", ":9,", 1) + "\n", "", 5, 3},
			{"changes --after 1", "", "", "", "", 1, 0},
			{"changes --limit 0", "", "", "", "", 1, 0},
			{"changes --epoch e --epoch e", "", "", "", "", 1, 0},
			{"changes --output-format=json", "", "", "", "", 1, 0},
		} {
			t.Run(mount+tc.argv, func(t *testing.T) {
				var count atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := int(count.Add(1))
					want, accept, body := mount, "application/json", `{"version":"0.2.3-rc.8.1.3"}`
					if n == 2 {
						want += "-/capabilities"
						body = `{"scope":{"revisionModel":"versioned","idModel":"permanent","storageClasses":["durable"],"provenance":true},"intrinsics":{"changes":{"sse":true},"show":{},"list":{},"types":{},"operations":{}}}`
					}
					if n == 3 {
						want += "-/changes"
						if tc.query != "" {
							want += "?" + tc.query
						}
						accept, body = tc.accept, tc.body
						w.Header().Set("BDP-Change-Epoch", "e")
					}
					if r.RequestURI != want || r.Header.Get("Accept") != accept || r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("BDP-Version") != "0.2.3-rc.8.1.3" {
						t.Errorf("unexpected request %s", r.RequestURI)
					}
					w.Header().Set("BDP-Version", "0.2.3-rc.8.1.3")
					w.Header().Set("Content-Type", accept)
					_, _ = io.WriteString(w, body)
				}))
				defer srv.Close()
				home := t.TempDir()
				dir := filepath.Join(home, ".beads")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(`{"backend":"http"}`), 0600); err != nil {
					t.Fatal(err)
				}
				u, err := url.Parse(srv.URL + mount)
				if err != nil {
					t.Fatal(err)
				}
				if err := httpclient.SaveTarget(dir, httpclient.Target{BaseURL: u, Protocol: "bdp", AnonymousBDP: true, V0NotOffered: true}); err != nil {
					t.Fatal(err)
				}
				proc := exec.Command(bd, strings.Fields(tc.argv)...)
				proc.Dir = home
				proc.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "BEADS_HTTP_TOKEN=invalid", "BD_DISABLE_METRICS=1", "BD_DISABLE_EVENT_FLUSH=1"}
				out, _ := proc.Output()
				if proc.ProcessState == nil || proc.ProcessState.ExitCode() != tc.code || int(count.Load()) != tc.gets || string(out) != tc.want {
					t.Errorf("exit %v requests %d output %q", proc.ProcessState, count.Load(), out)
				}
			})
		}
	}
}
