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

func TestBDPProjectHelp(t *testing.T) {
	isolateBeadsDirForTest(t)
	dir := t.TempDir()
	t.Setenv("BEADS_DIR", dir)
	const op = `{"id":{"id":"actions/42"},"type":"Operation","metadata":{"extern.cli":{"longHelp":"Use {{.Name}} with 100% care.","aliases":["/save","/get","/show","/help"]}},"body":{"definition":{"id":"def"},"memberName":"notes/saveAs","packageAuthority":"urn:example:notes","about":"Save  \nnotes. More guidance.","signature":{"parameters":[{"name":"title","type":{"kind":"scalar","of":"string"},"about":"Note title."},{"name":"secret","type":{"kind":"scalar","of":"string"},"metadata":{"extern.cli":{"hidden":true}}}]}}}`
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" {
			t.Errorf("unexpected %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("BDP-Version", "0.2.3-rc.8.1.3")
		var data string
		switch r.RequestURI {
		case "/m/":
			data = `{"version":"0.2.3-rc.8.1.3","revision":"db8d9f78f0b7dd55ae11afba614b3c210d430424"}`
		case "/m/-/capabilities":
			data = `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"list":{},"show":{},"operations":{},"types":{}}}`
		case "/m/-/operations", "/m/-/types":
			w.Header().Set("Content-Type", "application/json;bdp=page")
			data = `{"items":[]}`
			if r.URL.Path == "/m/-/operations" {
				data = `{"items":[` + op + `]}`
			}
		case "/m/actions/42":
			data = op
		case "/m/-/list?includeSystem=true&type=Package":
			data = `[{"id":{"id":"pkg"},"type":"Package","body":{"definition":{"id":"def"},"packageAuthority":"urn:example:notes","name":"archive","version":"1.0.0","imports":{},"members":{"notes/saveAs":{"id":"actions/42"}}}}]`
		default:
			t.Errorf("unexpected %s", r.RequestURI)
		}
		_, _ = io.WriteString(w, data)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		args     string
		protocol string
		count    int32
		want     string
		fail     bool
	}{
		{"--help", "bdp", 6, "archive", false},
		{"archive -h", "bdp", 6, "notes", false},
		{"archive notes --help", "bdp", 6, "save-as", false},
		{"archive notes save-as --help", "bdp", 6, "Note title.", false},
		{"save -h", "bdp", 6, "Note title.", false},
		{"missing --help", "bdp", 6, "", true},
		{"get --help", "bdp", 0, "", false},
		{"show --help", "bdp", 0, "", false},
		{"help --help", "bdp", 0, "", false},
		{"archive notes save-as", "bdp", 0, "", false},
		{"archive --help", "v0", 0, "", false},
		{"--help", "v0", 0, "", false},
	} {
		t.Run(tc.protocol+tc.args, func(t *testing.T) {
			target := fmt.Sprintf(`{"url":%q,"api":"v0","protocol":%q}`, srv.URL+"/m/", tc.protocol)
			if err := os.WriteFile(filepath.Join(dir, "http_target.json"), []byte(target), 0600); err != nil {
				t.Fatal(err)
			}
			root := &cobra.Command{Use: "bdp"}
			root.AddCommand(projectReadCommands()...)
			var out bytes.Buffer
			root.SetOut(&out)
			calls.Store(0)
			handled, err := projectConnectedHelp(t.Context(), root, strings.Fields(tc.args))
			text := out.String()
			if (err != nil) != tc.fail || handled != (tc.count > 0) || calls.Load() != tc.count || !strings.Contains(text, tc.want) || tc.want == "" && text != "" || strings.Contains(text, "secret") {
				t.Fatalf("handled %v err %v calls %d output %q", handled, err, calls.Load(), text)
			}
			if tc.want == "Note title." && (!strings.HasPrefix(text, "Save notes.\nMore guidance.\n") || strings.Count(text, "More guidance.") != 1 || !strings.Contains(text, "Use {{.Name}} with 100% care.") || !strings.Contains(text, "Usage:")) {
				t.Fatalf("detail %q", text)
			}
			if tc.args == "--help" && handled && (!strings.Contains(text, "show") || !strings.Contains(text, "list") || strings.Count(text, "Save notes.") != 1) {
				t.Fatalf("root %q", text)
			}
		})
	}
}
