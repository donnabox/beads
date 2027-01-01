package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
)

func TestBDPProjectCommands(t *testing.T) {
	const version = "0.2.3-rc.8.1.3"
	const minimal = `{"id":{"id":"a/b+c"},"type":"v0/Issue"}`
	const row = `{"id":{"id":"a/b+c"},"type":"v0/Issue","storageClass":"durable","body":{"id":"a/b+c","serial":9007199254740993}}`
	const missing = `{"type":"tag:bdp.dev,2026:problem/resource-not-found","title":"Missing","status":404,"code":"resource-not-found","retry":"after-state-change"}`
	const unsupported = `{"type":"tag:bdp.dev,2026:problem/capability-not-supported","title":"Unsupported","retry":"never","status":501,"code":"capability-not-supported"}`
	const busy = `{"type":"tag:bdp.dev,2026:problem/temporarily-unavailable","title":"Busy","retry":"after-delay","status":503,"code":"temporarily-unavailable"}`
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == "GET" && r.Header.Get("Accept") == "application/json;bdp=page" && (r.URL.RequestURI() == "/mount/-/list" || r.URL.RequestURI() == "/mount/-/list?limit=2&orderById=true") {
			w.Header().Set("BDP-Version", version)
			w.Header().Set("Content-Type", "application/json;bdp=page")
			_, _ = fmt.Fprintf(w, `{"items":[%s],"next":"http://%s/mount/-/pages/t"}`, row, r.Host)
			return
		}
		if r.Method != "GET" || r.Header.Get("Accept") != "application/json" {
			t.Errorf("unexpected %s %s", r.Method, r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("BDP-Version", version)
		var data string
		switch r.URL.RequestURI() {
		case "/mount/":
			data = `{"version":"0.2.3-rc.8.1.3","revision":"db8d9f78f0b7dd55ae11afba614b3c210d430424"}`
		case "/mount/-/capabilities":
			data = `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"operations":{},"show":{},"list":{}}}`
			if r.Header.Get("X-Test-Expansion") == "yes" {
				data = strings.Replace(data, `"show":{}`, `"show":{"expand":true}`, 1)
			}
		case "/mount/-/operations":
			data = "[]"
		case "/mount/a/b+c?select=%7B%22include%22%3A%5B%22%2Fbody%22%5D%2C%22omit%22%3A%5B%22%2Fbody%22%5D%7D",
			"/mount/a/b+c?select=%7B%22omit%22%3A%5B%22%22%5D%7D":
			data = minimal
		case "/mount/a/b+c?select=%7B%22expand%22%3A%5B%22owner%22%2C%22author%22%5D%2C%22include%22%3A%5B%22%2Fid%22%2C%22%2Fx%2Cy%22%2C%22%2Fid%22%5D%2C%22omit%22%3A%5B%22%2Fid%22%2C%22%2Fx%2Cy%22%5D%7D":
			data = minimal
		case "/mount/a/b+c":
			data = row
		case "/mount/-/list?orderById=true", "/mount/-/list?afterId=a%2Fa%2B%25&limit=1&orderById=true", "/mount/-/list", "/mount/-/list?limit=1":
			data = "[" + row + "]"
		case "/mount/no":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(404)
			data = missing
		case "/mount/busy", "/mount/bad":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(503)
			data = busy
			if r.URL.Path == "/mount/bad" {
				data = `{"status":503,"code":"bad"}`
			}
		case "/mount/wrong", "/mount/unknown", "/mount/hint":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(501)
			data = strings.ReplaceAll(unsupported, "capability-not-supported", "resource-not-found")
			if r.URL.Path == "/mount/unknown" {
				data = strings.ReplaceAll(unsupported, "capability-not-supported", "unknown")
			}
			if r.URL.Path == "/mount/hint" {
				data = strings.Replace(unsupported, "never", "after-delay", 1)
			}
		case "/mount/off":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(501)
			data = unsupported
		default:
			t.Errorf("unexpected target %s", r.URL.RequestURI())
		}
		_, _ = io.WriteString(w, data)
	}))
	defer srv.Close()
	var explicitCalls atomic.Int32
	override := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		explicitCalls.Add(1)
		if r.URL.Path == "/mount/-/capabilities" {
			r.Header.Set("X-Test-Expansion", "yes")
		}
		srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer override.Close()
	base := override.URL + "/mount/"
	dir := t.TempDir()
	t.Setenv("BEADS_DIR", dir)
	path := filepath.Join(dir, "http_target.json")
	saved := fmt.Sprintf(`{"url":%q,"api":"v0","protocol":"bdp","v0_not_offered":true}`, srv.URL+"/mount/")
	if err := os.WriteFile(path, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args   string
		status int
		body   string
	}{
		{"--output-format json show a/b+c", 0, row},
		{"show a/b+c --include /body --omit /body", 0, minimal},
		{"show a/b+c --expand owner", 1, ""},
		{"--scope " + base + " show a/b+c --include /id --expand owner --include /x,y --omit /id --expand author --omit /x,y --include /id", 0, minimal},
		{"get a/b+c --omit=", 0, minimal},
		{"show a/b+c --select {}", 1, ""},
		{"show a/b+c --include bad", 1, ""},
		{"show a/b+c --omit /a~2", 1, ""},
		{"show a/b+c --expand a.b", 1, ""},
		{"list --include /id", 1, ""}, {"list --omit /body", 1, ""}, {"list --expand owner", 1, ""},
		{"get a/b+c --output-format json", 0, row},
		{"--scope " + base + " list --limit 1", 0, "[" + row + "]"},
		{"list --output-format page", 0, `{"items":[` + row + `],"next":"` + srv.URL + `/mount/-/pages/t"}`},
		{"--output-format page list --scan -n 2", 0, `{"items":[` + row + `],"next":"` + srv.URL + `/mount/-/pages/t"}`},
		{"show a/b+c --output-format page", 1, ""},
		{"list --output-format page --output-format json", 1, ""},
		{"show no", 4, missing}, {"show off", 3, unsupported},
		{"show a@r", 1, ""}, {"show a/-/call", 1, ""},
		{"--output-mode raw list", 1, ""}, {"list --output-format bad", 1, ""},
		{"--output-format json list --output-format json", 1, ""},
		{"show wrong", 5, ""}, {"show hint", 5, ""}, {"show unknown", 5, ""}, {"show busy", 5, busy}, {"show bad", 5, ""},
		{"show", 1, ""}, {"show a/b+c bad@r", 1, ""},
		{"show a/b+c no a/b+c", 4, "[" + row + "," + missing + "," + row + "]"},
		{"get a/b+c a/b+c --omit=", 0, "[" + minimal + "," + minimal + "]"},
		{"show busy no off a/b+c", 5, "[" + busy + "," + missing + "," + unsupported + "," + row + "]"},
		{"show off no busy a/b+c", 5, "[" + unsupported + "," + missing + "," + busy + "," + row + "]"},
		{"show a/b+c bad a/b+c", 5, ""}, {"list extra", 1, ""}, {"show --unknown", 1, ""},
		{"list --scan", 0, "[" + row + "]"},
		{"list --scan --after-id a/a+% --limit 1", 0, "[" + row + "]"},
		{"list --after-id x", 1, ""}, {"list --scan --after-id=", 1, ""},
		{"list --scan --after-id a/../b", 1, ""}, {"list --scan --after-id a/-/call", 1, ""},
		{"list --scan --after-id a --after-id b", 1, ""}, {"list --scan --scan", 1, ""},
		{"list --scan --sort id", 1, ""}, {"list --scan=false", 1, ""}, {"list --scan=", 1, ""}, {"list --limit=", 1, ""}, {"list --output-format=", 1, ""},
		{"list -n 0", 0, "[" + row + "]"}, {"list -n -1", 1, ""}, {"list -n 1 --limit 2", 1, ""},
		{"list --scope=" + base, 0, "[" + row + "]"},
		{"--scope " + base + " show a/b+c --scope=" + base, 1, ""},
		{"list --scope= --scope " + base, 1, ""},
		{"--scope " + base + " --scope " + base + " list", 1, ""},
		{"--scope http://:80 list", 1, ""},
		{"--scope http://localhost: list", 1, ""},
		{"--scope http://localhost:0 list", 1, ""},
		{"--scope http://localhost:65536 list", 1, ""},
		{"--scope= list", 1, ""}, {"--scope https://name@example.invalid list", 1, ""},
	} {
		t.Run(tc.args, func(t *testing.T) {
			cmd := &cobra.Command{Use: "bdp"}
			cmd.PersistentFlags().String("scope", "", "")
			cmd.PersistentFlags().String("output-mode", "", "")
			cmd.AddCommand(projectReadCommands()...)
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(strings.Fields(tc.args))
			calls.Store(0)
			explicitCalls.Store(0)
			err := cmd.Execute()
			code := 0
			if err != nil {
				var ok bool
				code, ok = exitCodeFromError(err)
				if !ok {
					t.Fatal(err)
				}
			}
			count := int32(4)
			if tc.status == 1 {
				count = 0
			}
			if tc.args == "show a/b+c --expand owner" {
				count = 3
			}
			switch tc.args {
			case "show a/b+c no a/b+c":
				count = 6
			case "get a/b+c a/b+c --omit=", "show a/b+c bad a/b+c":
				count = 5
			case "show off no busy a/b+c", "show busy no off a/b+c":
				count = 7
			}
			var wantExplicit int32
			if strings.Contains(tc.args, "--scope") {
				wantExplicit = count
			}
			if got := explicitCalls.Load(); got != wantExplicit {
				t.Errorf("explicit requests %d want %d", got, wantExplicit)
			}
			if code != tc.status || strings.TrimSpace(stdout.String()) != tc.body || calls.Load() != count {
				t.Fatalf("exit %d stdout %q stderr %q requests %d", code, stdout.String(), stderr.String(), calls.Load())
			}
		})
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != saved {
		t.Fatal("saved target changed")
	}
}
