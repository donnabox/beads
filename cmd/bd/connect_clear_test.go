package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
)

func TestClearAnonymous(t *testing.T) {
	const source = "{ \"unknown\":{\"backend\":1.200e+33}, \"b\\u0061ckend\" : \"http\" , \"other\":\"\\u0061\" }\n"
	restored := strings.Replace(source, `"http"`, `"dolt"`, 1)
	for _, mode := range []string{"success", "removal", "changed metadata", "changed target", "replaced workspace", "replaced metadata", "replaced target"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, ".beads")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.Mkdir(dir, 0700))
			meta := filepath.Join(dir, "metadata.json")
			side := httpclient.TargetPath(dir)
			read := func(path string) string { t.Helper(); b, err := os.ReadFile(path); must(err); return string(b) }
			write := func(path, data string) { t.Helper(); must(os.WriteFile(path, []byte(data), 0600)) }
			write(meta, source)
			u, err := url.Parse("http://127.0.0.1:1/v-bdp/")
			must(err)
			must(httpclient.SaveTarget(dir, httpclient.Target{BaseURL: u, Protocol: "bdp", AnonymousBDP: true, V0NotOffered: true, PreviousBackend: "dolt"}))
			target, err := httpclient.LoadTarget(dir)
			must(err)
			original := read(side)
			wantMeta, wantSide := restored, original
			called := false
			err = clearAnonymous(dir, target, func(d string) (bool, error) {
				called = true
				if read(meta) != restored || read(side) != original {
					t.Fatal("unexpected staged selection")
				}
				switch mode {
				case "success":
					return httpclient.RemoveTarget(d)
				case "removal":
					wantMeta = source
				case "changed metadata":
					wantMeta = restored + " "
					write(meta, wantMeta)
				case "changed target":
					wantSide = original + " "
					write(side, wantSide)
				case "replaced workspace":
					must(os.Rename(dir, dir+".prior"))
					must(os.Mkdir(dir, 0700))
					write(meta, restored)
					write(side, original)
				case "replaced metadata":
					must(os.Rename(meta, filepath.Join(root, "old")))
					write(meta, restored)
				case "replaced target":
					must(os.Rename(side, filepath.Join(root, "old")))
					write(side, original)
				}
				return false, errors.New("injected removal refusal")
			})
			if !called || read(meta) != wantMeta {
				t.Fatalf("metadata mismatch: %v", err)
			}
			entries, e := os.ReadDir(dir)
			must(e)
			if mode == "success" {
				must(err)
				if _, e = os.Lstat(side); !errors.Is(e, os.ErrNotExist) || len(entries) != 1 {
					t.Fatal("unexpected sidecar or leftovers")
				}
			} else if err == nil || strings.Contains(err.Error(), "partial clear") != (mode != "removal") || read(side) != wantSide || len(entries) != 2 {
				t.Fatalf("unexpected refusal: %v", err)
			}
		})
	}
	for _, raw := range []string{`{"backend":"http","Backend":"http"}`, `{"backend":"http","b\u0061ckend":"http"}`, `{"backend":"dolt"}`, `{"x":{"backend":"http"}}`} {
		if _, err := clearBackend([]byte(raw), "dolt"); err == nil {
			t.Fatal(raw)
		}
	}
}

// Exercise the same presentation path as connect --clear without a
// production fault-injection switch. A competing edit forbids rollback.
func TestClearPartialReport(t *testing.T) {
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, machine := range []bool{false, true} {
			name := "text"
			if machine {
				name = "json"
			}
			t.Run(mount+name, func(t *testing.T) {
				prior := jsonOutput
				jsonOutput = machine
				t.Cleanup(func() { jsonOutput = prior })
				dir := t.TempDir()
				meta := filepath.Join(dir, "metadata.json")
				u, err := url.Parse("http://127.0.0.1:1" + mount)
				if err != nil {
					t.Fatal(err)
				}
				if err = httpclient.SaveTarget(dir, httpclient.Target{BaseURL: u, Protocol: "bdp", AnonymousBDP: true, V0NotOffered: true, PreviousBackend: "dolt"}); err != nil {
					t.Fatal(err)
				}
				target, err := httpclient.LoadTarget(dir)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(meta, []byte(`{"backend":"http"}`), 0600); err != nil {
					t.Fatal(err)
				}
				before, err := readClearSnapshot(dir)
				if err != nil {
					t.Fatal(err)
				}
				const replacement = `{"backend":"dolt","changed":true}`
				stdout, stderr := captureStdio(t, func() {
					err = clearAnonymousCommand(dir, target, func(string) (bool, error) {
						if e := os.WriteFile(meta, []byte(replacement), 0600); e != nil {
							t.Fatal(e)
						}
						return false, errors.New("injected removal refusal")
					})
				})
				var exit *exitError
				if !errors.As(err, &exit) || exit.Code == 0 {
					t.Fatal("expected failing status")
				}
				if machine {
					var doc map[string]any
					if json.Unmarshal([]byte(stdout), &doc) != nil || doc["cleared"] != nil || !strings.Contains(stdout, "partial clear") || stderr != "" {
						t.Fatal(stdout, stderr)
					}
				} else if stdout != "" || !strings.Contains(stderr, "partial clear") {
					t.Fatal(stdout, stderr)
				}
				after, err := readClearSnapshot(dir)
				if err != nil || string(after.metadata) != replacement || string(before.target) != string(after.target) || !os.SameFile(before.dir, after.dir) {
					t.Fatal("changed selection overwritten", err)
				}
			})
		}
	}
}
