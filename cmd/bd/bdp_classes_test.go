package main

import (
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/httpclient"
)

// Every command path has a class: what it needs from a BDP service. A new
// top-level command with no row fails here, so nobody ships one that dies
// inside a workspace connected to a service with whatever its first store
// call happens to say.
func TestBDPClassTableCoversCommandTree(t *testing.T) {
	var missing []string
	counts := map[bdpClass]int{}
	for path := range walkCommandPaths(rootCmd) {
		row, ok := bdpClassOf(path)
		if !ok {
			missing = append(missing, path)
			continue
		}
		counts[row.Class]++
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("%d command path(s) have no class in cmd/bd/bdp_classes.go:\n  %s", len(missing), strings.Join(missing, "\n  "))
	}
	// The classes this design builds or refuses, counted as the design
	// counts them (gastownhall/bdp#810). A change here is a change to it.
	want := map[bdpClass]int{bdpClassRouted: 8, bdpClassGeneric: 41, bdpClassOps: 17, bdpClassGap: 4}
	for class, n := range want {
		if counts[class] != n {
			t.Errorf("class %s has %d command paths, and the design counts %d", class, counts[class], n)
		}
	}
}

// A row for a path that is not a command is policy for nothing.
func TestBDPClassTableHasNoStaleRows(t *testing.T) {
	tree := walkCommandPaths(rootCmd)
	for path := range bdpCommandClasses {
		if _, ok := tree[path]; !ok && path != "" && !cobraBuiltinCommands[path] {
			t.Errorf("class row for %q, which is not a command", path)
		}
	}
	for path := range bdpAnswersForItself {
		if _, ok := tree[path]; !ok {
			t.Errorf("exemption for %q, which is not a command", path)
		}
	}
}

func TestBDPClassOf(t *testing.T) {
	for path, want := range map[string]bdpClass{
		"kv set":          bdpClassGeneric,
		"label propagate": bdpClassIssue,
		"label rename":    bdpClassGeneric,
		"comments list":   bdpClassClient,
		"config set":      bdpClassOps,
		"config drift":    bdpClassBackend,
		"events prune":    bdpClassOps,
		"events tail":     bdpClassGeneric,
		"human":           bdpClassClient,
		"human list":      bdpClassIssue,
		"dolt push":       bdpClassBackend,
		"rename":          bdpClassGap,
		"jira sync":       bdpClassIntegration,
		"show":            bdpClassRouted,
	} {
		if row, ok := bdpClassOf(path); !ok || row.Class != want {
			t.Errorf("bd %s is class %q, want %q", path, row.Class, want)
		}
	}
	if _, ok := bdpClassOf("no-such-command"); ok {
		t.Error("a path nothing covers has a class")
	}
}

// In a workspace connected to a native BDP service the gate refuses a
// command that needs bd's own store, with exit 3 and the reason; it passes
// every other class, the commands that answer for themselves, and every
// other workspace.
func TestBDPClassGate(t *testing.T) {
	find := func(path string) *cobra.Command {
		cmd, _, err := rootCmd.Find(strings.Fields(path))
		if err != nil || commandRegistryPath(cmd) != path {
			t.Fatalf("no command %q", path)
		}
		return cmd
	}
	gate := func(path string) (code int, stderr string) {
		t.Helper()
		errFile, err := os.CreateTemp(t.TempDir(), "stderr")
		if err != nil {
			t.Fatal(err)
		}
		old := os.Stderr
		os.Stderr = errFile
		gerr := bdpClassGate(find(path))
		os.Stderr = old
		_ = errFile.Close()
		raw, _ := os.ReadFile(errFile.Name())
		if gerr != nil {
			c, ok := exitCodeFromError(gerr)
			if !ok {
				t.Fatalf("err %v is not an exit code", gerr)
			}
			code = c
		}
		return code, string(raw)
	}
	old := bdpNativeTarget
	t.Cleanup(func() { bdpNativeTarget = old })
	target := httpclient.Target{Protocol: "bdp", V0NotOffered: true}
	var native bool
	bdpNativeTarget = func() (httpclient.Target, bool) { return target, native }

	native = true
	for path, reason := range map[string]string{
		"compact":       "administers bd's own store",
		"config set":    "administers bd's own store",
		"events prune":  "gap 5",
		"rename":        "changes the id a resource has",
		"diff":          "bd history ID",
		"sql":           "works on a local database",
		"dolt push":     "works on a local database",
		"admin reset":   "works on a local database",
		"admin compact": "administers bd's own store",
	} {
		code, stderr := gate(path)
		if code != bdpExitNotSupported || !strings.Contains(stderr, reason) || !strings.Contains(stderr, "bd "+path+" does not run") {
			t.Errorf("bd %s: exit %d, stderr %q; want exit %d and %q", path, code, stderr, bdpExitNotSupported, reason)
		}
	}
	for _, path := range []string{"show", "kv set", "count", "close", "jira sync", "version", "config show", "dolt status", "recompute-blocked", "doctor"} {
		if code, stderr := gate(path); code != 0 || stderr != "" {
			t.Errorf("bd %s was refused: exit %d, %q", path, code, stderr)
		}
	}
	native = false
	for _, path := range []string{"compact", "rename", "sql"} {
		if code, stderr := gate(path); code != 0 || stderr != "" {
			t.Errorf("bd %s was refused outside a BDP workspace: exit %d, %q", path, code, stderr)
		}
	}
}
