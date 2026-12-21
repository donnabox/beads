package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog/proposed"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage/depid"
)

func init() { bdpcatalog.RegisterProposedFixture(proposed.Files) }

// Test every declaration independently of which handlers a particular
// server has installed. Discovery and help must not invoke any of them.
func TestAsdesiredProposedLiveDeclarations(t *testing.T) {
	catalog, err := bdpcatalog.Proposed()
	if err != nil {
		t.Fatal(err)
	}
	ops := catalog.Ops()
	if len(ops) != 90 {
		t.Fatalf("got %d proposed operations, want 90", len(ops))
	}
	var raw []json.RawMessage
	for _, op := range ops {
		var member map[string]json.RawMessage
		if err := json.Unmarshal(op.Member, &member); err != nil {
			t.Fatal(err)
		}
		member["id"], err = json.Marshal(wire.Ref{ID: wire.PackagesPath + op.Path})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(member)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, data)
	}
	for _, qualified := range []bool{false, true} {
		members, err := operationDeclarations(raw, qualified)
		if err != nil {
			t.Fatal(err)
		}
		tree, err := buildLiveTree(members, func(string, []wire.CallArgument, bool) (*wire.CallResult, error) {
			t.Fatal("discovery invoked a command")
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range ops {
			names := append([]string{op.CLI}, op.CLIAliases...)
			if qualified {
				names = []string{op.Path}
			}
			for _, name := range names {
				path := strings.Fields(strings.ReplaceAll(name, "/", " "))
				leaf, rest, err := tree.Find(path)
				if err != nil || len(rest) != 0 || leaf == nil || !leaf.Runnable() || !strings.HasSuffix(leaf.Long, "BDP member: "+op.Path) {
					t.Fatalf("missing binding for %q to %q, rest=%q err=%v", path, op.Path, rest, err)
				}
				for _, p := range op.Params {
					if p.Name == "scope" {
						continue
					}
					var metadata struct{ Extern struct{ CLI liveParamHints } }
					if len(p.Metadata) > 0 {
						if err := json.Unmarshal(p.Metadata, &metadata); err != nil {
							t.Fatal(err)
						}
					}
					hint := metadata.Extern.CLI
					flagName := hint.Flag
					if flagName == "" {
						flagName = p.Name
					}
					f := leaf.Flags().Lookup(flagName)
					if f == nil || f.Shorthand != hint.Short {
						t.Fatalf("%q missing flag %q (-%s)", name, flagName, hint.Short)
					}
					for _, alias := range hint.Aliases {
						a := leaf.Flags().Lookup(alias)
						if a == nil || a.Value != f.Value {
							t.Fatalf("%q flag %q missing alias %q", name, flagName, alias)
						}
					}
				}
			}
		}
	}
}

func TestAsdesiredEdge(t *testing.T) {
	source, target := wire.Ref{ID: "bd-a"}, wire.Ref{ID: "bd-b"}
	id := depid.New(source.ID, target.ID)
	for path, format := range map[string]string{
		desiredDepAdd: `{"id":{"id":"%s"},"type":"issue/Blocks","body":{"source":{"id":"bd-a"},"target":{"id":"bd-b"}}}`,
		desiredLink:   `{"edge":{"id":"%s"},"type":"issue/Blocks","source":{"id":"bd-a"},"target":{"id":"bd-b"}}`,
	} {
		raw := fmt.Sprintf(format, id)
		if err := validateAsdesiredEdge(path, []byte(raw), source, target); err != nil {
			t.Fatal(err)
		}
		for from, to := range map[string]string{id: "another", "bd-b": "bd-c", "issue/Blocks": "issue/Related", `"bd-a"`: `"bd-a","scope":{"url":"https://elsewhere.invalid"}`} {
			bad := strings.Replace(raw, from, to, 1)
			if err := validateAsdesiredEdge(path, []byte(bad), source, target); err == nil {
				t.Errorf("accepted %s", bad)
			}
		}
	}
}

func TestAsdesiredProposedDependencyReads(t *testing.T) {
	const related = `{"id":{"id":"bd-b"},"type":"issue/task","body":{"title":"B"}}`
	edge := fmt.Sprintf(`[{"id":{"id":"%s"},"type":"issue/blocks","body":{"source":{"id":"bd-a"},"target":{"id":"bd-b"},"related":%s}}]`, depid.New("bd-a", "bd-b"), related)
	rows, err := proposedDepRows([]byte(edge), wire.Ref{ID: "bd-a"}, "down")
	if err != nil || len(rows) != 1 || rows[0].ID != "bd-b" || rows[0].Title != "B" || rows[0].DependencyType != "blocks" {
		t.Fatalf("dependency expansion: %+v, %v", rows, err)
	}
	if _, err := proposedDepRows([]byte(edge), wire.Ref{ID: "bd-a"}, "up"); err == nil {
		t.Fatal("accepted an edge in the wrong direction")
	}
	tree := `[{"issue":{"id":{"id":"bd-a"},"type":"issue/task","body":{"title":"A"}},"depth":0},{"issue":` + related + `,"depth":1,"parent":{"id":"bd-a"},"edge":"blocks","repeated":true}]`
	nodes, err := proposedDepTree([]byte(tree), "bd-a", 0, "")
	if err != nil || len(nodes) != 2 || nodes[1].ParentID != "bd-a" || !nodes[1].Deduped || nodes[1].EdgeFromParent != "blocks" {
		t.Fatalf("tree: %+v, %v", nodes, err)
	}
	report, err := proposedCycleReport([]byte("[]"))
	if err != nil || report.Cycles == nil || len(report.Cycles) != 0 {
		t.Fatalf("empty cycle report: %+v, %v", report, err)
	}
	if _, err := proposedCycleReport([]byte(`[[{"id":"bd-a"},{"id":"bd-b"}]]`)); err == nil || !strings.Contains(err.Error(), "member issue details") {
		t.Fatalf("references alone cannot establish missing member records, got %v", err)
	}
}

func TestAsdesiredStatistics(t *testing.T) {
	const raw = `{"total":10,"byStatus":{"open":4,"in_progress":3,"deferred":2,"closed":1},"blocked":3,"ready":1,"pinned":2,"templates":1,"gates":3,"epicsCloseable":4,"averageLeadTimeHours":1.5}`
	stats, err := asdesiredStatistics([]byte(raw))
	if err != nil || stats.TotalIssues != 10 || stats.OpenIssues != 4 || stats.InProgressIssues != 3 || stats.DeferredIssues != 2 || stats.ClosedIssues != 1 || *stats.BlockedIssues != 3 || *stats.ReadyIssues != 1 || stats.PinnedIssues != 2 || stats.TemplateIssues != 1 || stats.GateIssues != 3 || stats.EpicsEligibleForClosure != 4 || stats.AverageLeadTime != 1.5 {
		t.Fatalf("status: %+v, %v", stats, err)
	}
	for _, edit := range [][2]string{
		{`"total":10`, `"total":11`}, {`"total":10`, `"total":9`},
		{`"ready":1`, `"ready":null`}, {`"blocked":3`, `"blocked":null`},
		{`"averageLeadTimeHours":1.5`, `"averageLeadTimeHours":null`},
	} {
		bad := strings.Replace(raw, edit[0], edit[1], 1)
		if _, err := asdesiredStatistics([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestAsdesiredProjection(t *testing.T) {
	oldJSON, oldReadonly := jsonOutput, readonlyMode
	defer func() { jsonOutput, readonlyMode = oldJSON, oldReadonly }()
	ref := wire.CallArgument{Name: "ref", Value: wire.Ref{ID: "bd-a1"}}
	for _, tc := range []struct {
		argv []string
		path string
		args []wire.CallArgument
	}{
		{[]string{"list", "--limit", "0", "--json"}, "stdlib/list", []wire.CallArgument{arg("limit", 0)}},
		{[]string{"dep", "list", "bd-a1", "--direction", "up", "--json"}, "issue/dep/list", []wire.CallArgument{arg("refs", []wire.Ref{{ID: "bd-a1"}}), arg("direction", "up")}},
		{[]string{"ready", "--mol", "bd-a1", "--json"}, "issue/readyRead", []wire.CallArgument{arg("mol", wire.Ref{ID: "bd-a1"})}},
		{[]string{"ready", "--claim", "--json"}, "", nil},
		{[]string{"show", "bd-a1", "--json"}, "issue/show", []wire.CallArgument{ref}},
		{[]string{"show", "bd-a1", "--as-of", "HEAD", "--json"}, "", nil},
		{[]string{"stats", "--json"}, desiredStatus, nil},
		{[]string{"status", "--json"}, desiredStatus, nil},
		{[]string{"status", "--assigned"}, "", nil},
		{[]string{"count", "--json"}, "stdlib/count", asdesiredCountArgs(false)},
		{[]string{"count", "--include-ephemeral", "--json"}, "stdlib/count", nil},
		{[]string{"count", "--by-type"}, "", nil},
		{[]string{"types", "--json"}, "stdlib/types", nil},
		{[]string{"types", "--sections"}, "", nil},
		{[]string{"ping", "--json"}, "ops/ping", nil},
		{[]string{"config", "get", "issue_prefix", "--json"}, "ops/config/get", []wire.CallArgument{{Name: "key", Value: "issue_prefix"}}},
		{[]string{"config", "list", "--json"}, "ops/config/list", nil},
		{[]string{"config", "set", "custom.a", "x", "--json"}, "ops/config/set", []wire.CallArgument{{Name: "key", Value: "custom.a"}, {Name: "value", Value: "x"}}},
		{[]string{"config", "set", "custom.a"}, "", nil},
		{[]string{"config", "set", "custom.a", "x", "--force-git-tracked"}, "", nil},
		{[]string{"config", "get"}, "", nil},
		{[]string{"config", "unset", "custom.a", "--json"}, "ops/config/unset", []wire.CallArgument{{Name: "key", Value: "custom.a"}}},
		{[]string{"config", "unset"}, "", nil},
		{[]string{"config", "unset", "custom.a", "extra"}, "", nil},
		{[]string{"mol", "progress", "bd-a1", "--json"}, "issue/mol/progress", []wire.CallArgument{ref}},
		{[]string{"mol", "progress"}, "", nil},
		{[]string{"comments", "bd-a1", "--json"}, "stdlib/comments", []wire.CallArgument{ref}},
		{[]string{"label", "list", "bd-a1", "--json"}, "stdlib/label/list", []wire.CallArgument{ref}},
		{[]string{"state", "bd-a1", "mode", "--json"}, "issue/state", []wire.CallArgument{ref, {Name: "dimension", Value: "mode"}}},
		{[]string{"recall", "fdmem", "--json"}, "memory/recall", []wire.CallArgument{{Name: "key", Value: wire.Ref{ID: "fdmem"}}}},
		{[]string{"recall", "key@current", "--json"}, "memory/recall", []wire.CallArgument{{Name: "key", Value: wire.Ref{ID: "key@current"}}}},
		{[]string{"recall"}, "", nil},
		{[]string{"forget", "key@current", "--json"}, desiredForget, []wire.CallArgument{arg("key", wire.Ref{ID: "key@current"})}},
		{[]string{"dep", "add", "bd-a1", "bd-b2", "--json"}, desiredDepAdd, []wire.CallArgument{arg("source", wire.Ref{ID: "bd-a1"}), arg("target", wire.Ref{ID: "bd-b2"})}},
		{[]string{"link", "bd-a1", "bd-b2", "--json"}, desiredLink, []wire.CallArgument{arg("source", wire.Ref{ID: "bd-a1"}), arg("target", wire.Ref{ID: "bd-b2"})}},
		{[]string{"dep", "add", "bd-a1", "bd-b2", "--no-cycle-check"}, "", nil},
		{[]string{"link", "bd-a1", "bd-b2", "--type", "related"}, "", nil},
		{[]string{"dep", "remove", "bd-a1", "bd-b2", "--json"}, desiredDepRemove, []wire.CallArgument{arg("source", wire.Ref{ID: "bd-a1"}), arg("target", wire.Ref{ID: "bd-b2"})}},
		{[]string{"heartbeat", "bd-a1", "--json"}, desiredHeartbeat, []wire.CallArgument{ref}},
		{[]string{"heartbeat", "bd-a1", "--ttl", "2h"}, "", nil},
		{[]string{"state", "bd-a1"}, "", nil},
		{[]string{"set-state", "bd-a1", "mode=fast", "--reason", "ready", "--json"}, desiredSetState, []wire.CallArgument{ref, arg("assignment", "mode=fast"), arg("reason", "ready")}},
		{[]string{"set-state", "bd-a1"}, "", nil},
		{[]string{"label", "list", "bd-a1@"}, "", nil},
		{[]string{"label", "add", "bd-a1", "mode:active", "--json"}, desiredLabelAdd, []wire.CallArgument{arg("refs", []wire.Ref{{ID: "bd-a1"}}), arg("labels", []string{"mode:active"})}},
		{[]string{"label", "remove", "bd-a1", "x", "--json"}, desiredLabelRemove, []wire.CallArgument{arg("refs", []wire.Ref{{ID: "bd-a1"}}), arg("labels", []string{"x"})}},
		{[]string{"comments", "add", "bd-a1", "hello there", "--json"}, desiredComment, []wire.CallArgument{arg("target", wire.Ref{ID: "bd-a1"}), arg("body", "hello there")}},
		{[]string{"comments", "add", "bd-a1", "hello", "--author", "other"}, "", nil},
		{[]string{"comment", "bd-a1", "hello", "--json"}, desiredComment, []wire.CallArgument{arg("target", wire.Ref{ID: "bd-a1"}), arg("body", "hello")}},
		{[]string{"comments", "list"}, "", nil},
		{[]string{"comment", "list", "bd-a1"}, "", nil},
		{[]string{"comment", "add", "hello"}, "", nil},
		{[]string{"comment", "rm", "hello"}, "", nil},
		{[]string{"comment", "delete", "hello"}, "", nil},
		{[]string{"comments", "add", "list", "hello"}, "", nil},
		{[]string{"comments", "add", "add", "hello"}, "", nil},
		{[]string{"comments", "add", "rm", "hello"}, "", nil},
		{[]string{"comments", "add", "delete", "hello"}, "", nil},
		{[]string{"label", "add", "bd-a1"}, "", nil},
	} {
		jsonOutput = false
		calls := 0
		tree, err := asdesiredTree(func(path string, args []wire.CallArgument) error {
			calls++
			if path != tc.path || !reflect.DeepEqual(args, tc.args) || !jsonOutput {
				t.Errorf("%v: got %s %v (json=%v)", tc.argv, path, args, jsonOutput)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		tree.SetArgs(tc.argv)
		err = tree.Execute()
		// The local projection shares native pflag value bindings. Reset
		// them after every parse, including refusals such as show --as-of,
		// so subsequent cases and direct native command tests start clean.
		resetCommandFlags(rootCmd)
		if tc.path == "" {
			if err == nil || calls != 0 {
				t.Errorf("%v: expected refusal before calling, got err=%v calls=%d", tc.argv, err, calls)
			}
		} else if err != nil || calls != 1 {
			t.Errorf("%v: err=%v calls=%d", tc.argv, err, calls)
		}
	}
}

func TestAsdesiredParameters(t *testing.T) {
	before := serveCmd.Flags().Lookup("json")
	defer func() {
		if serveCmd.Flags().Lookup("json") != before {
			t.Fatal("projection merged inherited --json into native serve flags")
		}
	}()
	tree, err := asdesiredTree(nil)
	if err != nil {
		t.Fatal(err)
	}
	var paths map[string][]desiredParameter
	if err := json.Unmarshal(desiredParameterJSON, &paths); err != nil {
		t.Fatal(err)
	}
	n := 0
	for path := range paths {
		a, _, _ := rootCmd.Find(strings.Fields(path))
		b, _, _ := tree.Find(strings.Fields(path))
		flags := func(local *pflag.FlagSet) []desiredParameter {
			var out []desiredParameter
			local.VisitAll(func(f *pflag.Flag) {
				if !f.Hidden && f.Name != "help" && f.Deprecated == "" {
					out = append(out, desiredParameter{f.Name, f.Shorthand, f.Value.Type(), f.DefValue, f.NoOptDefVal, f.Usage, f.Annotations})
				}
			})
			return out
		}
		want, got := flags(projectionLocalFlags(a)), flags(b.LocalFlags())
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s: CLI descriptors differ", path)
		}
		n += len(got)
	}
	if len(paths) != 92 || n != 467 {
		t.Fatalf("%d paths %d flags", len(paths), n)
	}
}
func TestAsdesiredExplicitDependencyKind(t *testing.T) {
	source, target := wire.Ref{ID: "bd-source"}, wire.Ref{ID: "bd-target"}
	id := depid.New(source.ID, target.ID)
	raw := fmt.Sprintf(`{"source":{"id":"bd-source"},"target":{"id":"bd-target"},"type":"related","edge":{"id":"%s"}}`, id)
	if err := validateDesiredEdgeKind(desiredLink, []byte(raw), source, target, "related"); err != nil {
		t.Fatal(err)
	}
	for _, edit := range [][2]string{
		{"related", "blocks"},
		{"bd-source", "bd-other"},
		{"bd-target", "bd-other"},
		{id, "wrong-id"},
		{fmt.Sprintf(`"%s"`, id), fmt.Sprintf(`"%s","rev":"v1"`, id)},
		{`"bd-source"`, `"bd-source","scope":{"url":"https://elsewhere.invalid"}`},
	} {
		bad := strings.Replace(raw, edit[0], edit[1], 1)
		if err := validateDesiredEdgeKind(desiredLink, []byte(bad), source, target, "related"); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestAsdesiredHelpInventory(t *testing.T) {
	tree, err := asdesiredTree(nil)
	if err != nil {
		t.Fatal(err)
	}
	var traffic map[string][]string
	if err := json.Unmarshal(desiredV0JSON, &traffic); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tree.SetOut(&buf)
	if err := tree.Help(); err != nil {
		t.Fatal(err)
	}
	for kind, paths := range traffic {
		for _, path := range paths {
			if !strings.Contains(buf.String(), "\n  "+fmt.Sprintf("%-22s ", path)) {
				t.Errorf("missing %s path %q", kind, path)
			}
		}
	}
}

func TestAsdesiredEntireCommandTree(t *testing.T) {
	calls := 0
	tree, err := asdesiredTree(func(string, []wire.CallArgument) error { calls++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	rows := reflectedInventory(tree)
	native := map[string]*cobra.Command{}
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		native[cmd.CommandPath()] = cmd
		for _, child := range cmd.Commands() {
			if cmd == rootCmd && child.Name() == "reflected" {
				continue
			}
			walk(child)
		}
	}
	walk(rootCmd)
	for _, row := range rows {
		c := native[row.Path]
		if c == nil {
			t.Errorf("unexpected or duplicate path %q", row.Path)
			continue
		}
		delete(native, row.Path)
		if row.Path == "bd" {
			continue
		}
		if row.Runnable != c.Runnable() {
			t.Errorf("%s runnable=%v; native=%v", row.Path, row.Runnable, c.Runnable())
		}
		if row.Status == "unavailable" {
			leaf, rest, err := tree.Find(strings.Fields(strings.TrimPrefix(row.Path, "bd ")))
			if err != nil || len(rest) != 0 || leaf.RunE == nil {
				t.Fatalf("%s missing placeholder", row.Path)
			}
			if err := leaf.RunE(leaf, nil); err == nil || !strings.Contains(err.Error(), "not implemented") {
				t.Fatalf("%s did not refuse: %v", row.Path, err)
			}
		}
	}
	for k := range native {
		t.Errorf("missing command %s", k)
	}
	if calls != 0 {
		t.Fatalf("placeholders called transport %d times", calls)
	}
}

func TestAsdesiredUnavailableHelp(t *testing.T) {
	for _, argv := range [][]string{{"graph", "--help"}, {"kv", "list", "--help"}, {"admin", "cleanup", "--help"}} {
		tree, err := asdesiredTree(nil)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		tree.SetOut(&out)
		tree.SetArgs(argv)
		if err := tree.Execute(); err != nil || !strings.Contains(out.String(), "no reflected implementation") {
			t.Errorf("%v: %v %s", argv, err, out.String())
		}
	}
}

// A synthetic member absent from both the Go command registry and catalog
// must bind and execute solely from the remote declaration.
func TestAsdesiredLiveInventory(t *testing.T) {
	for _, mode := range []string{"success", "missing", "duplicate", "incompatible", "removed flag", "unavailable", "readonly", "invalid value", "invalid output", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			var rows []liveMember
			if err := json.Unmarshal([]byte(`[
 {"packageAuthority":{"id":"urn:beads:cli:reflected"},"memberName":"bd","metadata":{"extern":{"cli":{"path":"bd","status":"group"}}}},
 {"packageAuthority":{"id":"urn:beads:cli:reflected"},"memberName":"bd/unseen","safe":true,"metadata":{"extern":{"cli":{"path":"bd unseen","implemented":true,"status":"projected","runnable":true,"binding":"example/probe"}}},"signature":{"async":"no","parameters":[{"name":"limit","type":{"kind":"json-type","jsonSchema":{"text":"{\"type\":\"integer\"}"}}}]}}
 ]`), &rows); err != nil {
				t.Fatal(err)
			}
			argv := []string{"unseen", "--limit", "2"}
			switch mode {
			case "missing":
				rows = nil
			case "duplicate":
				rows = append(rows, rows[1])
			case "incompatible":
				rows[1].Signature.Parameters[0].Type = nil
			case "removed flag":
				rows[1].Signature.Parameters = nil
			case "unavailable":
				rows[1].Metadata.Extern.CLI.Binding = ""
				argv = []string{"unseen"}
			case "readonly":
				rows[1].Safe = false
				argv = append(argv, "--readonly")
			case "invalid value":
				argv[2] = "x"
			case "invalid output":
				argv = append(argv, "--output-mode", "bad")
			case "unknown":
				argv = []string{"list"}
			}
			var out bytes.Buffer
			calls := 0
			tree, err := buildLiveTree(rows, func(path string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if path != "bd/unseen" || !safe || len(args) != 1 || args[0].Name != "limit" || args[0].Value != int64(2) {
					t.Fatalf("bad call: %s %v", path, args)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":[{"unexpected":"server-value"}]}`)}, nil
			})
			if err == nil {
				tree.SetOut(&out)
				tree.SetArgs(argv)
				err = tree.Execute()
			}
			if mode == "success" {
				if err != nil || calls != 1 || !strings.Contains(out.String(), "UNEXPECTED") || !strings.Contains(out.String(), "server-value") {
					t.Fatalf("error=%v calls=%d output=%s", err, calls, out.String())
				}
			} else if err == nil || calls != 0 {
				t.Fatalf("error=%v calls=%d", err, calls)
			}
		})
	}
}

func TestAsdesiredWholeMembers(t *testing.T) {
	raw := []json.RawMessage{
		json.RawMessage(`{"id":{"id":"sys/packages/sample/check"},"type":"operation","metadata":{"extern":{"cli":{"name":"probe","mount":"/"}}},"body":{"pure":true,"signature":{"parameters":[{"name":"scope","required":true,"type":{"kind":"union"}},{"name":"refs","type":{"kind":"array","element":{"kind":"ref"}},"metadata":{"extern":{"cli":{"positional":0,"flag":"id"}}}},{"name":"maxRows","type":{"kind":"scalar","of":"integer"},"metadata":{"extern":{"cli":{"flag":"limit"}}}}]}}}`),
		json.RawMessage(`{"id":{"id":"sys/packages/sample/disabled"},"type":"operation","metadata":{"playground":{"previewOnly":true}},"body":{}}`),
	}
	for _, args := range [][]string{{"probe", "demo-one", "--limit", "2"}, {"disabled"}} {
		rows, err := liveDeclarations(raw)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		tree, err := buildLiveTree(rows, func(route string, arguments []wire.CallArgument, safe bool) (*wire.CallResult, error) {
			calls++
			if !safe || route != "sample/check" || len(arguments) != 3 || arguments[0].Name != "scope" || arguments[0].Value != nil || arguments[1].Name != "refs" || arguments[2].Name != "maxRows" || arguments[2].Value != int64(2) {
				t.Fatalf("%s %+v", route, arguments)
			}
			return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":2}`)}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		tree.SetArgs(args)
		tree.SetOut(new(bytes.Buffer))
		err = tree.Execute()
		if args[0] == "probe" && (err != nil || calls != 1) || args[0] == "disabled" && (err == nil || calls != 0) {
			t.Fatalf("%v: %v, %d calls", args, err, calls)
		}
	}
}

func TestAsdesiredLiveNestedHelp(t *testing.T) {
	var raw []json.RawMessage
	for _, name := range []string{"add", "list", "remove"} {
		raw = append(raw, json.RawMessage(fmt.Sprintf(`{"id":{"id":"sys/packages/issue/dep/%s"},"type":"operation","metadata":{"extern":{"cli":{"mount":"/","name":"dep %s"}},"playground":{"previewOnly":true}},"body":{"about":"Dependency %s"}}`, name, name, name)))
	}
	members, err := liveDeclarations(raw)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := buildLiveTree(members, func(string, []wire.CallArgument, bool) (*wire.CallResult, error) {
		t.Fatal("help invoked an operation")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tree.SetOut(&buf)
	tree.SetArgs([]string{"dep", "--help"})
	if err := tree.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"add", "list", "remove"} {
		if !strings.Contains(buf.String(), "\n  "+name+" ") {
			t.Fatalf("missing %s: %s", name, buf.String())
		}
	}
	for _, args := range [][]string{{"dep"}, {"dep", "missing", "--json"}} {
		group, err := buildLiveTree(members, func(string, []wire.CallArgument, bool) (*wire.CallResult, error) {
			t.Fatal("group invoked an operation")
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		buf.Reset()
		group.SetOut(&buf)
		group.SetArgs(args)
		err = group.Execute()
		if len(args) == 1 {
			if err != nil || !strings.Contains(buf.String(), "add") {
				t.Fatalf("bare group: %v %s", err, buf.String())
			}
		} else if err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("unknown command: %v", err)
		}
	}
}

func TestLivePositionalNameWithControlSequence(t *testing.T) {
	name := "id\x1b]0;title\x07"
	m := liveMember{hints: map[string]liveParamHints{name: {Flag: "ref", Positional: new(int)}}}
	m.Signature.Parameters = []reflectedParam{{Name: name, Required: true, Type: json.RawMessage(`{"kind":"json-type","jsonSchema":{"text":"{\"type\":\"string\"}"}}`)}}
	if _, err := liveParameters(&cobra.Command{Use: "show"}, m); err == nil {
		t.Fatal("accepted terminal escape in positional parameter with safe flag alias")
	}
}

// The command inventory is not a second source of signatures. The same
// operation must bind identically with or without an inventory.
func TestAsdesiredLiveOperationJoin(t *testing.T) {
	const root = `{"packageAuthority":{"id":"urn:beads:cli:reflected"},"memberName":"bd","metadata":{"extern":{"cli":{"path":"bd","status":"group"}}}}`
	const group = `{"packageAuthority":{"id":"urn:beads:cli:reflected"},"memberName":"bd/tools","metadata":{"extern":{"cli":{"path":"bd tools","status":"group"}}}}`
	const command = `{"packageAuthority":{"id":"urn:beads:cli:reflected"},"memberName":"bd/tools/read","safe":true,"signature":{"async":"no","parameters":[]},"metadata":{"extern":{"cli":{"path":"bd tools read","binding":"example/lookup","status":"projected","runnable":true,"implemented":true}}}}`
	const unavailable = `{"packageAuthority":{"id":"urn:beads:cli:reflected"},"memberName":"bd/tools/offline","metadata":{"extern":{"cli":{"path":"bd tools offline","status":"unavailable","runnable":true}}}}`
	const op = `{"type":"operation","id":{"id":"sys/packages/example/lookup"},"body":{"safe":false,"signature":{"parameters":[
		{"name":"scope","required":true,"type":{"kind":"union"}},
		{"name":"target","required":true,"type":{"kind":"ref"},"metadata":{"extern":{"cli":{"positional":0,"flag":"item","aliases":["ref"]}}}},
		{"name":"limit","type":{"kind":"scalar","of":"integer"},"metadata":{"extern":{"cli":{"short":"n"}}}}
	]}},"metadata":{"extern":{"cli":{"name":"read","mount":"/tools","aliases":["/inspect"]}}}}`
	full := []json.RawMessage{json.RawMessage(op), json.RawMessage(root), json.RawMessage(group), json.RawMessage(command), json.RawMessage(unavailable)}
	for _, tc := range []struct {
		name               string
		raw                []json.RawMessage
		argv               []string
		qualified, refused bool
	}{
		{"inventory", full, []string{"tools", "read", "abc", "-n", "3"}, false, false},
		{"alias", full, []string{"inspect", "--ref", "abc", "--limit", "3"}, false, false},
		{"standalone", full[:1], []string{"tools", "read", "--item", "abc", "-n", "3"}, false, false},
		{"package", full, []string{"example", "lookup", "abc", "-n", "3"}, true, false},
		{"unavailable", full, []string{"tools", "offline"}, false, true},
		{"readonly", full, []string{"tools", "read", "abc", "-n", "3", "--readonly"}, false, true},
		{"duplicate via alias", full, []string{"inspect", "--ref", "abc", "--item", "xyz"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := operationDeclarations(tc.raw, tc.qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				want := []wire.CallArgument{arg("scope", nil), arg("target", wire.Ref{ID: "abc"}), arg("limit", int64(3))}
				if route != "example/lookup" || safe || !reflect.DeepEqual(args, want) {
					t.Fatalf("got %q safe=%v args=%#v", route, safe, args)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":3}`)}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(tc.argv)
			err = tree.Execute()
			if tc.refused {
				if err == nil || calls != 0 {
					t.Fatalf("expected refusal, err=%v calls=%d", err, calls)
				}
			} else if err != nil || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
	for _, bad := range []string{op, strings.Replace(op, "example/lookup", "other/lookup", 1), strings.Replace(op, `"short":"n"`, `"short":"h"`, 1)} {
		raw := []json.RawMessage{json.RawMessage(bad)}
		if bad == op || strings.Contains(bad, "other/lookup") {
			raw = append(raw, json.RawMessage(op))
		}
		rows, err := liveDeclarations(raw)
		if err == nil {
			_, err = buildLiveTree(rows, nil)
		}
		if err == nil {
			t.Fatalf("accepted ambiguous or invalid declaration %s", bad)
		}
	}
	wrong := append([]json.RawMessage(nil), full...)
	wrong[3] = json.RawMessage(strings.Replace(command, "example/lookup", "other/lookup", 1))
	if _, err := liveDeclarations(wrong); err == nil {
		t.Fatal("accepted a binding to an undeclared operation")
	}
}

func TestAsdesiredLiteralChoices(t *testing.T) {
	const literal = `{"kind":"literal","value":"human"}`
	for _, tc := range []struct{ other, kind string }{
		{`{"kind":"literal","value":"gh:pr"}`, "choice"},
		{`{"kind":"literal","value":null}`, ""},
		{`{"kind":"literal","value":true}`, ""},
		{`{"kind":"record","fields":[]}`, ""},
	} {
		schema, err := liveCoreSchema(json.RawMessage(`{"kind":"union","options":[` + literal + "," + tc.other + `]}`))
		var parsed liveSchema
		if err != nil || json.Unmarshal(schema, &parsed) != nil || parsed.Type != tc.kind {
			t.Fatalf("%s: got %s, %v", tc.other, schema, err)
		}
	}
	for _, word := range []string{"human", `"human"`} {
		if got, err := liveValue("choice", word); err != nil || got != "human" {
			t.Errorf("%q: %v %v", word, got, err)
		}
	}
	if _, err := liveValue("", "human"); err == nil {
		t.Error("mixed union accepted a bare word")
	}
}

func TestLiveDeleteDefault(t *testing.T) {
	catalog, err := bdpcatalog.Proposed()
	if err != nil {
		t.Fatal(err)
	}
	var member map[string]json.RawMessage
	if err := json.Unmarshal(catalog.Op("stdlib/delete").Member, &member); err != nil {
		t.Fatal(err)
	}
	member["id"] = json.RawMessage(`{"id":"sys/packages/stdlib/delete"}`)
	data, err := json.Marshal(member)
	if err != nil {
		t.Fatal(err)
	}
	for _, qualified := range []bool{false, true} {
		for _, flag := range []string{"", "--dryRun=true", "--dryRun=false"} {
			t.Run(fmt.Sprintf("qualified=%t/%s", qualified, flag), func(t *testing.T) {
				rows, err := operationDeclarations([]json.RawMessage{data}, qualified)
				if err != nil {
					t.Fatal(err)
				}
				argv := []string{"delete", "demo-one"}
				if qualified {
					argv = append([]string{"stdlib"}, argv...)
				}
				if flag != "" {
					argv = append(argv, flag)
				}
				calls := 0
				tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
					calls++
					got := map[string]any{}
					for _, a := range args {
						got[a.Name] = a.Value
					}
					b, err := json.Marshal(got)
					want := fmt.Sprintf(`{"dryRun":%t,"refs":[{"id":"demo-one"}]}`, flag != "--dryRun=false")
					if err != nil || route != "stdlib/delete" || safe || string(b) != want {
						t.Fatalf("%s %s want %s: %v", route, b, want, err)
					}
					return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"value":[]}`)}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				tree.SetArgs(argv)
				if err := tree.Execute(); err != nil || calls != 1 {
					t.Fatalf("calls=%d err=%v", calls, err)
				}
			})
		}
	}
}

func TestLiveReferenceStream(t *testing.T) {
	for _, stdin := range []string{"", "demo-b\r\ndemo-a\n"} {
		for _, qualified := range []bool{true, false} {
			raw := json.RawMessage(`{"id":{"id":"sys/packages/sample/check"},"type":"operation","body":{"safe":true,"signature":{"parameters":[{"name":"refs","type":{"kind":"array","element":{"kind":"ref"}},"metadata":{"extern":{"cli":{"source":{"stdin":true}}}}},{"name":"flags","type":{"kind":"scalar","of":"bool"}}]}}}`)
			members, err := operationDeclarations([]json.RawMessage{raw}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(members, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if stdin == "" {
					if len(args) != 1 || args[0].Name != "flags" || args[0].Value != true {
						t.Fatalf("empty stdin: %v", args)
					}
				} else {
					if len(args) != 2 || args[0].Name != "refs" || args[1].Value != true {
						t.Fatalf("arguments: %v", args)
					}
					b, err := json.Marshal(args[0].Value)
					if err != nil || string(b) != `[{"id":"demo-b"},{"id":"demo-a"}]` {
						t.Fatalf("refs %s %v", b, err)
					}
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"value":[]}`)}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			tree.SetIn(strings.NewReader(stdin))
			argv := []string{"check", "--flags=true"}
			if qualified {
				argv = append([]string{"sample"}, argv...)
			}
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		}
	}
}

// Operation body and CLI metadata from BDP 63d16070, with a disposable
// Model envelope. Its installed address has no relationship to the CLI.
func TestOSSProvenanceProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	op := cat.Op("beads-oss/provenance/byRef")
	raw := op.Member
	for _, bad := range [][]byte{
		bytes.ReplaceAll(raw, []byte(op.Revision), []byte("wrong-revision")),
		bytes.Replace(raw, []byte(`"safe": true`), []byte(`"safe": false`), 1),
		bytes.Replace(raw, []byte(`"required": true`), []byte(`"required": false`), 1),
	} {
		if _, _, err := installedOSS(bad); err == nil {
			t.Fatal("accepted incompatible provenance declaration")
		}
	}
	const ref = "work/0003:branch@a"
	for _, tc := range []struct {
		name      string
		qualified bool
		args      []string
	}{
		{"reflected", false, []string{"provenance", "by-ref", ref}},
		{"package", true, []string{"beads-oss", "provenance", "byRef", ref}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := operationDeclarations([]json.RawMessage{raw}, tc.qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if !safe || route != "beads-oss/provenance/byRef" || !reflect.DeepEqual(args, []wire.CallArgument{{Name: "ref", Value: ref}}) {
					t.Fatalf("route %q safe %v args %#v", route, safe, args)
				}
				for _, r := range rows {
					if r.route == route && r.installedID == "actions/42" {
						return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":[]}`)}, nil
					}
				}
				return nil, fmt.Errorf("missing installed address for %s", route)
			})
			if err != nil {
				t.Fatal(err)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(tc.args)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}

func TestOSSProvenanceLogProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	const name = "beads-oss/provenance/log"
	for _, qualified := range []bool{false, true} {
		rows, err := operationDeclarations([]json.RawMessage{cat.Op(name).Member}, qualified)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].MemberName != "bd" || rows[0].installedID != "" || rows[1].route != name || rows[1].installedID != "actions/43" {
			t.Fatal("missing log binding")
		}
		calls := 0
		tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
			calls++
			want := []wire.CallArgument{{Name: "issue", Value: "abc"}, {Name: "kind", Value: "commit"}}
			if !safe || route != name || !reflect.DeepEqual(args, want) {
				t.Fatalf("%q %v %#v", route, safe, args)
			}
			return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":[]}`)}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"provenance", "log", "abc", "--kind", "commit"}
		if qualified {
			args = append([]string{"beads-oss"}, args...)
		}
		tree.SetOut(new(bytes.Buffer))
		tree.SetArgs(args)
		if err := tree.Execute(); err != nil || calls != 1 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	}
}

type adapterConfig string

func (c adapterConfig) GetConfig(context.Context, string) (string, error) { return string(c), nil }

func TestGenericOwnerFence(t *testing.T) {
	for _, dir := range []string{"", "path"} {
		t.Setenv(genericSnapshotEnv, dir)
		for _, serving := range []bool{false, true} {
			if err := checkGenericOwner(t.Context(), adapterConfig(""), serving); err != nil {
				t.Fatal(err)
			}
			err := checkGenericOwner(t.Context(), adapterConfig("generic-v1:pin"), serving)
			if (err == nil) != (serving && dir != "") {
				t.Fatalf("serve %v, snapshot %q: %v", serving, dir, err)
			}
		}
	}
}

func TestOSSQueueProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
	}{
		{"human/list", "actions/44", []string{"human", "list", "--status", "open,closed"}, []wire.CallArgument{{Name: "status", Value: "open,closed"}}},
		{"human/stats", "actions/45", []string{"human", "stats"}, nil},
		{"todo/list", "actions/46", []string{"todo", "list", "--all"}, []wire.CallArgument{{Name: "all", Value: true}}},
		{"todo/list", "actions/46", []string{"todo", "list", "--all=false"}, []wire.CallArgument{{Name: "all", Value: false}}},
	} {
		for _, qualified := range []bool{false, true} {
			name := "beads-oss/" + tc.member
			rows, err := operationDeclarations([]json.RawMessage{cat.Op(name).Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 || rows[0].MemberName != "bd" || rows[0].installedID != "" || rows[1].route != name || rows[1].installedID != tc.id {
				t.Fatalf("missing binding for %s", name)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if !safe || route != name || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatalf("%q %v %#v", route, safe, args)
				}
				result := json.RawMessage(`{"kind":"success","value":[]}`)
				if tc.member == "human/stats" {
					result = json.RawMessage(`{"kind":"success","value":{"total":0,"pending":0,"dismissed":0,"responded":0}}`)
				}
				return &wire.CallResult{Kind: "success", Outcome: result}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			args := tc.words
			if qualified {
				args = append([]string{"beads-oss"}, args...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(args)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		}
	}
}

func TestOSSDetailProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	var raw []json.RawMessage
	for _, op := range cat.Ops() {
		raw = append(raw, op.Member)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		result     string
	}{
		{"graph/check", "actions/47", []string{"graph", "check"}, nil, `{"clean":true,"cycles":null,"summary":{"cycle_count":0}}`},
		{"state/list", "actions/48", []string{"state", "list", "abc"}, []wire.CallArgument{{Name: "issueId", Value: "abc"}}, `{"issue_id":"bd-abc","states":{}}`},
		{"statuses", "actions/49", []string{"statuses"}, nil, `{"built_in_statuses":[]}`},
	} {
		for _, qualified := range []bool{false, true} {
			name := "beads-oss/" + tc.member
			rows, err := operationDeclarations(raw, qualified)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range rows {
				if row.route == name && row.installedID == tc.id {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing binding for %s", name)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if !safe || route != name || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatalf("%q %v %#v", route, safe, args)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.result + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			args := tc.words
			if qualified {
				args = append([]string{"beads-oss"}, args...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(args)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		}
	}
}

func TestOSSWorkflowProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	var raw []json.RawMessage
	for _, op := range cat.Ops() {
		raw = append(raw, op.Member)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		result     string
	}{

		{"swarm/list", "actions/55", []string{"swarm", "list"}, nil, `{"swarms":[]}`},
		{"swarm/status", "actions/56", []string{"swarm", "status", "bd-e"}, []wire.CallArgument{{Name: "epicOrSwarmId", Value: "bd-e"}}, `{"epic_id":"bd-e","epic_title":"Work","total_issues":0,"completed":[],"active":[],"ready":[],"blocked":[],"progress_percent":0,"active_count":0,"ready_count":0,"blocked_count":0}`},
		{"swarm/validate", "actions/57", []string{"swarm", "validate", "bd-e"}, []wire.CallArgument{{Name: "epicId", Value: "bd-e"}}, `{"epic_id":"bd-e","epic_title":"Work","total_issues":0,"closed_issues":0,"ready_fronts":null,"max_parallelism":0,"estimated_sessions":0,"warnings":["Epic has no children"],"errors":null,"swarmable":false}`},
		{"mergeSlot/check", "actions/50", []string{"merge-slot", "check"}, nil, `{"id":"bd-merge-slot","available":true,"waiters":null,"holder":null}`},
		{"gate/show", "actions/51", []string{"gate", "show", "bd-4"}, []wire.CallArgument{{Name: "gateId", Value: "bd-4"}}, `{"id":"bd-4","title":"Gate","status":"open","issue_type":"gate"}`},
		{"mol/lastActivity", "actions/52", []string{"mol", "last-activity", "bd-1"}, []wire.CallArgument{{Name: "moleculeId", Value: "bd-1"}}, `{"molecule_id":"bd-1","last_activity":"2026-01-01T00:00:00Z","source":"molecule_updated"}`},
		{"mol/stale", "actions/53", []string{"mol", "stale", "--blocking"}, []wire.CallArgument{{Name: "blocking", Value: true}}, `{"total_count":0,"blocking_count":0,"stale_molecules":[]}`},
		{"mol/wisp/list", "actions/54", []string{"mol", "wisp", "list", "--type=task"}, []wire.CallArgument{{Name: "type", Value: "task"}}, `{"wisps":[],"count":0}`},
	} {
		for _, qualified := range []bool{false, true} {
			name := "beads-oss/" + tc.member
			rows, err := operationDeclarations(raw, qualified)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range rows {
				if row.route == name && row.installedID == tc.id {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing binding for %s", name)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if !safe || route != name || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatalf("%q %v %#v", route, safe, args)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.result + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			args := tc.words
			if qualified {
				args = append(strings.Split(name, "/"), args[len(strings.Split(tc.member, "/")):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(args)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		}
	}
}

func TestOSSRecordProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	op := cat.Op("beads-oss/provenance/record")
	if op == nil || op.Safe || op.Idempotent || op.InstalledID != "actions/58" {
		t.Fatal("record must be an installed unsafe operation")
	}
	for _, bad := range []string{`"safe": true`, `"safe": false,"pure": true`, `"missing": false`} {
		if _, _, err := installedOSS(bytes.Replace(op.Member, []byte(`"safe": false`), []byte(bad), 1)); err == nil {
			t.Fatal("accepted unsafe override", bad)
		}
	}
	for _, qualified := range []bool{false, true} {
		rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
		if err != nil {
			t.Fatal(err)
		}
		for _, ro := range []bool{true, false} {
			calls := 0
			tree, err := buildLiveTree(rows, func(member string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe || member != op.Path {
					t.Fatal(member, safe)
				}
				got := map[string]any{}
				for _, a := range args {
					got[a.Name] = a.Value
				}
				want := map[string]any{"issue": "a", "kind": "commit", "source": "git", "ref": "test", "refKind": "branch", "payload": "details", "actor": "person", "at": "2026-12-18T12:00:00Z"}
				if len(args) != len(want) || !reflect.DeepEqual(got, want) {
					t.Fatalf("got %#v want %#v", got, want)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":{"id":"event","issue_id":"bd-a","inserted":true,"kind":"commit"}}`)}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			flag := "--ref-kind"
			argv := []string{"provenance", "record", "--issue", "a", "--source", "git", "--kind", "commit", "--ref", "test", flag, "branch", "--actor", "person", "--payload", "details", "--at", "2026-12-18T12:00:00Z"}
			if qualified {
				argv = append([]string{"beads-oss"}, argv...)
			}
			if ro {
				argv = append(argv, "--readonly")
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			err = tree.Execute()
			if ro && (err == nil || calls != 0) || !ro && (err != nil || calls != 1) {
				t.Fatalf("readonly %v calls %d err %v", ro, calls, err)
			}
		}
	}
}

func TestOSSBooleanHints(t *testing.T) {
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range cat.Ops() {
		if !strings.HasPrefix(op.Path, "beads-oss/") {
			continue
		}
		for _, p := range op.Params {
			if p.Type != "bool" {
				continue
			}
			var hint struct{ Lumen struct{ Type string } }
			if json.Unmarshal(p.Metadata, &hint) != nil || hint.Lumen.Type != "bool" {
				t.Fatalf("%s.%s needs a bool CLI kind", op.Path, p.Name)
			}
		}
	}
}

func TestOSSVersionProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	var raw []json.RawMessage
	for _, op := range cat.Ops() {
		raw = append(raw, op.Member)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		result     string
	}{
		{"info", "actions/302", []string{"info", "--schema"}, []wire.CallArgument{{Name: "schema", Value: true}}, `{"mode":"direct"}`},
		{"vc/status", "actions/300", []string{"vc", "status"}, nil, `{"branch":"main","commit":"abc12345"}`},
		{"diff", "actions/301", []string{"diff", "feature/test", "HEAD"}, []wire.CallArgument{{Name: "fromRef", Value: "feature/test"}, {Name: "toRef", Value: "HEAD"}}, `[]`},
	} {
		for _, qualified := range []bool{false, true} {
			name := "beads-oss/" + tc.member
			rows, err := operationDeclarations(raw, qualified)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range rows {
				if row.route == name && row.installedID == tc.id {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing binding for %s", name)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if !safe || route != name || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatalf("%q %v %#v", route, safe, args)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.result + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			args := tc.words
			if qualified {
				args = append([]string{"beads-oss"}, args...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(args)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		}
	}
}

func TestOSSGateMoleculeProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{
		{"gate/resolve", "actions/100", []string{"gate", "resolve", "demo-g", "--reason", "ok"}, []wire.CallArgument{{Name: "gateId", Value: "demo-g"}, {Name: "reason", Value: "ok"}}, false, "null"},
		{"mol/show", "actions/101", []string{"mol", "show", "demo-e", "--parallel"}, []wire.CallArgument{{Name: "moleculeId", Value: "demo-e"}, {Name: "parallel", Value: true}}, true, `{"root":{"id":"demo-e"},"issues":[]}`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append([]string{"beads-oss"}, argv...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSWorkflowLabelProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"label/propagate", "actions/102", []string{"label", "propagate", "p", "green"}, []wire.CallArgument{{Name: "parentId", Value: "p"}, {Name: "label", Value: "green"}}, false, "[]"},
		{"label/rename", "actions/103", []string{"label", "rename", "old", "new", "--dry-run"}, []wire.CallArgument{{Name: "oldLabel", Value: "old"}, {Name: "newLabel", Value: "new"}, {Name: "dryRun", Value: true}}, false, `{"old_label":"old","new_label":"new","count":0,"issues":[],"merged":0,"dry_run":true}`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSHumanAnswersProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"human/respond", "actions/105", []string{"human", "respond", "id", "--response", "answer"}, []wire.CallArgument{{Name: "issueId", Value: "id"}, {Name: "response", Value: "answer"}}, false, "null"},
		{"human/dismiss", "actions/104", []string{"human", "dismiss", "id", "--reason", "ready"}, []wire.CallArgument{{Name: "issueId", Value: "id"}, {Name: "reason", Value: "ready"}}, false, "null"},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSTodoWritesProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"todo/add", "actions/106", []string{"todo", "add", "new", "-d", "details"}, []wire.CallArgument{{Name: "title", Value: "new"}, {Name: "description", Value: "details"}, {Name: "priority", Value: json.RawMessage("2")}}, false, `{"id":"id","title":"new","status":"open"}`},
		{"todo/done", "actions/107", []string{"todo", "done", "one", "two", "--reason", "done"}, []wire.CallArgument{{Name: "ids", Value: []any{"one", "two"}}, {Name: "reason", Value: "done"}}, false, `{"closed":["one","two"],"reason":"done"}`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSReplacementProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"duplicate", "actions/108", []string{"duplicate", "old", "--of", "new"}, []wire.CallArgument{{Name: "id", Value: "old"}, {Name: "of", Value: "new"}}, false, `{"duplicate":"old","canonical":"new","status":"closed"}`},
		{"supersede", "actions/109", []string{"supersede", "old", "--with", "new"}, []wire.CallArgument{{Name: "id", Value: "old"}, {Name: "replacement", Value: "new"}}, false, `{"superseded":"old","replacement":"new","status":"closed"}`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSSlotWritesProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"mergeSlot/create", "actions/110", []string{"merge-slot", "create"}, nil, false, `{"id":"bd-merge-slot","status":"open"}`},
		{"mergeSlot/acquire", "actions/111", []string{"merge-slot", "acquire", "--holder", "first", "--wait"}, []wire.CallArgument{{Name: "holder", Value: "first"}, {Name: "wait", Value: true}}, false, `{"id":"bd-merge-slot","acquired":true,"holder":"first"}`},
		{"mergeSlot/release", "actions/112", []string{"merge-slot", "release", "--holder", "first"}, []wire.CallArgument{{Name: "holder", Value: "first"}}, false, `{"id":"bd-merge-slot","released":true}`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSShipProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"ship", "actions/113", []string{"ship", "ready", "--force", "--dry-run"}, []wire.CallArgument{{Name: "capability", Value: "ready"}, {Name: "dryRun", Value: true}, {Name: "force", Value: true}}, false, `{"status":"dry_run","capability":"ready","issue_id":"bd-1","would_add":"provides:ready"}`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSSwarmCreateProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"swarm/create", "actions/114", []string{"swarm", "create", "e", "--coordinator", "pilot", "--force"}, []wire.CallArgument{{Name: "epicId", Value: "e"}, {Name: "coordinator", Value: "pilot"}, {Name: "force", Value: true}}, false, `{"swarm_id":"s","epic_id":"e","coordinator":"pilot","analysis":{"epic_id":"e","epic_title":"Work","total_issues":0,"closed_issues":0,"ready_fronts":null,"max_parallelism":0,"estimated_sessions":0,"warnings":["Epic has no children"],"errors":null,"swarmable":true}}`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestRC7DomainProjection(t *testing.T) {
	files, _, err := httpapi.RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var ops []json.RawMessage
	for _, file := range []string{"memory.members.json", "issue.members.json", "annotation.members.json"} {
		f, err := files.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		var entries []json.RawMessage
		err = json.NewDecoder(f).Decode(&entries)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range entries {
			var rep struct{ ID struct{ ID string } }
			if err := json.Unmarshal(data, &rep); err != nil {
				t.Fatal(err)
			}
			if httpapi.VerifiedRC7Operation(rep.ID.ID, data) {
				ops = append(ops, data)
			}
		}
	}
	if len(ops) != 47 {
		t.Fatalf("verified %d operations", len(ops))
	}
	for _, qualified := range []bool{true, false} {
		rows, err := operationDeclarations(ops, qualified)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ path, argv, want string }{
			{"memory/recall", "recall notes/path", `{"key":{"id":"notes/path"}}`},
			{"issue/metadata/compare-and-set", "metadata compare-and-set --issue bd-aaa --key mode --value true", `{"issue":{"id":"bd-aaa"},"key":"mode","value":true}`},
			// force has a service default, no extern.cli default. Omission
			// must stay distinct from either explicit value.
			{"issue/close", "close bd-aaa --reason done", `{"closeReason":"done","issue":{"id":"bd-aaa"}}`},
			{"issue/close", "close bd-aaa --reason done --force=false", `{"closeReason":"done","force":false,"issue":{"id":"bd-aaa"}}`},
			{"issue/close", "close bd-aaa --force=true", `{"force":true,"issue":{"id":"bd-aaa"}}`},
			{"issue/reopen", "reopen bd-aaa --reason check", `{"issue":{"id":"bd-aaa"},"reason":"check"}`},
			{"issue/stats", "stats", `{}`},
			{"issue/context", "context --assignee amy", `{"assignee":"amy"}`},
			{"issue/reclaim", "reclaim", `{}`},
			{"issue/reclaim", `reclaim --where [{"kind":"is-type","type":{"type":"Task"}}]`, `{"where":[{"kind":"is-type","type":{"type":"Task"}}]}`},
			{"issue/claim", "claim bd-aaa", `{"issue":{"id":"bd-aaa"}}`},
			{"issue/claim-next", "claim-next --type Task", `{"type":"Task"}`},
			{"issue/unclaim", "unclaim bd-aaa --if-assignee amy", `{"ifAssignee":"amy","issue":{"id":"bd-aaa"}}`},
			{"issue/heartbeat", "heartbeat bd-aaa", `{"issue":{"id":"bd-aaa"}}`},
			{"issue/defer", "defer bd-aaa 2035-01-01T00:00:00Z", `{"issue":{"id":"bd-aaa"},"until":"2035-01-01T00:00:00Z"}`},
			{"annotation/comment", "comment bd-aaa hello", `{"body":"hello","target":{"id":"bd-aaa"}}`},
			{"annotation/label/add", `label add --refs bd-aaa,bd-bbb --refs bd-ccc --labels red,blue --labels "pool:1,pool:2",green`, `{"labels":["red","blue","pool:1,pool:2","green"],"refs":[{"id":"bd-aaa"},{"id":"bd-bbb"},{"id":"bd-ccc"}]}`},
			{"annotation/label/remove", `label remove bd-aaa pool:1,pool:2 [brackets]`, `{"labels":["pool:1,pool:2","[brackets]"],"refs":[{"id":"bd-aaa"}]}`},
			{"annotation/comments", "comments bd-aaa", `{"ref":{"id":"bd-aaa"}}`},
			{"issue/ready", "ready --type Task --assignee pat --limit 2", `{"assignee":"pat","limit":2,"type":"Task"}`},
			{"issue/ready-count", "ready-count --type Issue", `{"type":"Issue"}`},
			{"issue/blocked", "blocked --limit 3", `{"limit":3}`},
			{"issue/listBlockingDependencies", "blocking-annotations --issue bd-aaa", `{"issue":{"id":"bd-aaa"}}`},
			{"issue/dep/add", "dep add bd-aaa bd-bbb", `{"source":{"id":"bd-aaa"},"target":{"id":"bd-bbb"}}`},
		} {
			calls := 0
			tree, err := buildLiveTree(rows, func(route string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				got := map[string]any{}
				for _, a := range args {
					got[a.Name] = a.Value
				}
				b, err := json.Marshal(got)
				if err != nil || route != tc.path || string(b) != tc.want || safe != (tc.path != "annotation/label/add" && tc.path != "annotation/label/remove" && tc.path != "annotation/comment" && tc.path != "issue/dep/add" && tc.path != "issue/metadata/compare-and-set" && tc.path != "issue/close" && tc.path != "issue/reopen" && tc.path != "issue/claim" && tc.path != "issue/claim-next" && tc.path != "issue/unclaim" && tc.path != "issue/heartbeat" && tc.path != "issue/defer" && tc.path != "issue/reclaim") {
					t.Fatalf("%s %s safe=%t: %v", route, b, safe, err)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"value":{}}`)}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := strings.Fields(tc.argv)
			if qualified {
				if tc.path == "issue/listBlockingDependencies" {
					argv[0] = "listBlockingDependencies"
				}
				argv = append([]string{strings.Split(tc.path, "/")[0]}, argv...)
			}
			tree.SetArgs(append(argv, "--json"))
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatalf("%v calls=%d err=%v", argv, calls, err)
			}
		}
		for _, bad := range []string{`"unclosed`, `one,t"wo`, "a,b\nc,d", "\nsecond", ""} {
			calls := 0
			tree, err := buildLiveTree(rows, func(string, []wire.CallArgument, bool) (*wire.CallResult, error) {
				calls++
				return nil, fmt.Errorf("unexpected call")
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := []string{"label", "add", "--refs", "bd-aaa", "--labels", "first", "--labels", bad}
			if qualified {
				argv = append([]string{"annotation"}, argv...)
			}
			tree.SetArgs(argv)
			tree.SilenceUsage = true
			if err = tree.Execute(); err == nil || !strings.Contains(err.Error(), "CSV") || calls != 0 {
				t.Fatalf("bad CSV %q: %v, calls=%d", bad, err, calls)
			}
		}
		ids := map[string]bool{}
		for _, row := range rows {
			if row.installedID == "" {
				continue
			}
			ids[row.installedID] = true
			if row.route == "memory/recall" && row.hints["key"].Positional == nil {
				t.Fatal("missing positional hint")
			}
		}
		if len(ids) != len(ops) || !ids["sys/packages/issue/close"] || !ids["sys/packages/issue/reopen"] || !ids["sys/packages/issue/metadata/compare-and-set"] || !ids["sys/packages/issue/dep/count"] || !ids["sys/packages/memory/recall"] {
			t.Fatalf("incomplete projection %v", ids)
		}
	}
	t.Run("local snapshot", func(t *testing.T) {
		_, digest, err := httpapi.RC7Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := os.CopyFS(dir, files); err != nil {
			t.Fatal(err)
		}
		t.Setenv(genericSnapshotEnv, dir)
		t.Setenv("BD_EXPERIMENTAL_GENERIC_SHA256", digest)
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations(ops, qualified)
			if err != nil || len(rows) < len(ops) {
				t.Fatalf("projection: %d rows, %v", len(rows), err)
			}
		}
		for _, bad := range []string{"", strings.Repeat("0", 64)} {
			t.Setenv("BD_EXPERIMENTAL_GENERIC_SHA256", bad)
			if _, err := operationDeclarations(ops, true); err == nil {
				t.Fatal("accepted missing or unknown pin")
			}
		}
		t.Setenv("BD_EXPERIMENTAL_GENERIC_SHA256", digest)
		if err := os.WriteFile(filepath.Join(dir, "issue.members.json"), []byte("[]"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := operationDeclarations(ops, false); err == nil {
			t.Fatal("trusted changed installation")
		}
	})
	changed := bytes.ReplaceAll(ops[0], []byte(`"memberName":`), []byte(`"renamed":`))
	if _, err := operationDeclarations([]json.RawMessage{changed}, true); err == nil {
		t.Fatal("accepted a modified descriptor")
	}
}

func TestOSSSetManyProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"config/setMany", "actions/309", []string{"config", "set-many", "types.custom=pilot", "status.custom=triage"}, []wire.CallArgument{{Name: "pairs", Value: []any{"types.custom=pilot", "status.custom=triage"}}}, false, `[{"key":"types.custom","value":"pilot","location":"database"},{"key":"status.custom","value":"triage","location":"database"}]`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSBranchProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		member, id string
		words      []string
		expected   []wire.CallArgument
		safe       bool
		value      string
	}{

		{"branch", "actions/310", []string{"branch"}, nil, false, `{"current":"main","branches":["main"]}`},
		{"branch", "actions/310", []string{"branch", "review"}, []wire.CallArgument{{Name: "name", Value: "review"}}, false, `{"created":"review"}`},
	} {
		op := cat.Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID != tc.id {
			t.Fatal(tc.member)
		}
		for _, qualified := range []bool{true, false} {
			rows, err := operationDeclarations([]json.RawMessage{op.Member}, qualified)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			tree, err := buildLiveTree(rows, func(name string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
				calls++
				if safe != tc.safe || name != op.Path || len(args) != len(tc.expected) || len(args) > 0 && !reflect.DeepEqual(args, tc.expected) {
					t.Fatal(name, args, safe)
				}
				return &wire.CallResult{Kind: "success", Outcome: json.RawMessage(`{"kind":"success","value":` + tc.value + "}")}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			argv := tc.words
			if qualified {
				argv = append(strings.Split(op.Path, "/"), argv[len(strings.Fields(op.CLI)):]...)
			}
			tree.SetOut(new(bytes.Buffer))
			tree.SetArgs(argv)
			if err := tree.Execute(); err != nil || calls != 1 {
				t.Fatal(tc.member, calls, err)
			}
		}
	}
}

func TestOSSBranchPolicy(t *testing.T) {
	for _, bad := range []string{"", "main", "main,main", "main,-D", "main,--force", "main,also/main", "main,head", "main,\nother", "main,review,review", "main,branch;"} {
		if _, err := ossBranchPolicy(bad); err == nil {
			t.Errorf("unexpected authorization %q", bad)
		}
	}
	if allowed, err := ossBranchPolicy("main,review,try-1"); err != nil || len(allowed) != 3 {
		t.Fatal(allowed, err)
	}
}

func TestOSSCompleteProjection(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	var members []json.RawMessage
	ids := map[string]bool{}
	for _, op := range cat.Ops() {
		if strings.HasPrefix(op.Path, "beads-oss/") {
			if ids[op.InstalledID] || op.InstalledID == "" {
				t.Fatal(op.Path, op.InstalledID)
			}
			ids[op.InstalledID] = true
			members = append(members, op.Member)
		}
	}
	if len(members) != 119 {
		t.Fatalf("got %d OSS members", len(members))
	}
	for _, qualified := range []bool{false, true} {
		rows, err := operationDeclarations(members, qualified)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, row := range rows {
			if row.route == "" {
				continue
			}
			if !ids[row.installedID] || !row.Metadata.Extern.CLI.Implemented {
				t.Errorf("unverified %s", row.route)
			}
			found[row.installedID] = true
			if _, err := liveParameters(&cobra.Command{}, row); err != nil {
				t.Errorf("%s: %v", row.route, err)
			}
		}
		if len(found) != len(members) {
			t.Fatalf("qualified=%v: got %d distinct installs", qualified, len(found))
		}
		_, err = buildLiveTree(rows, func(string, []wire.CallArgument, bool) (*wire.CallResult, error) { panic("projection made a call") })
		if err != nil {
			t.Fatalf("qualified=%v: %v", qualified, err)
		}
	}
}

func TestOSSNativeCommands(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	if len(ossNativeMembers) != 45 {
		t.Fatalf("%d native commands", len(ossNativeMembers))
	}
	for path, member := range ossNativeMembers {
		cmd, left, err := rootCmd.Find(strings.Fields(path))
		if err != nil || len(left) != 0 || commandRegistryPath(cmd) != path || !cmd.Runnable() {
			t.Errorf("missing command %s", path)
			continue
		}
		op := cat.Op("beads-oss/" + member)
		if op == nil {
			t.Fatal(member)
		}
		rows, err := operationDeclarations([]json.RawMessage{op.Member}, false)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, row := range rows {
			if row.route == op.Path && row.Metadata.Extern.CLI.Path == "bd "+path {
				found = true
			}
		}
		if !found {
			t.Errorf("no binding for %s", path)
		}
	}
}

func TestOSSMaintenancePolicy(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	t.Setenv("BD_EXPERIMENTAL_OSS_MAINTENANCE", "")
	cfg := httpapi.Config{Protocol: httpapi.ServeProtocolBDP}
	if err := configureOSSMaintenance(&cfg, nil); err != nil || len(cfg.OSSMaintenance) != 0 {
		t.Fatal("maintenance must be opt-in")
	}
	t.Setenv("BD_EXPERIMENTAL_OSS_MAINTENANCE", "sql")
	cfg.AllowNonLoopback = true
	if err := configureOSSMaintenance(&cfg, nil); err == nil || len(cfg.OSSMaintenance) != 0 {
		t.Fatal("unexpected maintenance activation")
	}
	for _, q := range []string{"select * from issues", "SELECT 1 AS ok; SELECT 2", "SELECT 1 AS ok -- extra"} {
		if _, err := ossMaintenanceQuery(context.Background(), nil, q); err != httpapi.ErrOSSAdministrationDenied {
			t.Fatalf("accepted %s", q)
		}
	}
	for _, tc := range []struct {
		op string
		in ossMaintenanceArgs
	}{
		{"events/prune", ossMaintenanceArgs{Before: 0}}, {"admin/cleanup", ossMaintenanceArgs{OlderThan: json.RawMessage("-1")}},
		{"prune", ossMaintenanceArgs{OlderThan: json.RawMessage(`"-1d"`)}},
	} {
		if _, err := tc.in.call(context.Background(), nil, tc.op, "operator", ""); err == nil {
			t.Fatal(tc.op)
		}
	}
}

func TestOSSNativeInput(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ member, input, key, value string }{
		{"vc/commit", "message with spaces\n", "message", "message with spaces"},
		{"audit/record", `{"kind":"tool_call","tool_name":"build"}`, "toolName", "build"},
	} {
		rows, err := operationDeclarations([]json.RawMessage{cat.Op("beads-oss/" + tc.member).Member}, false)
		if err != nil {
			t.Fatal(err)
		}
		cmd := &cobra.Command{Use: "test"}
		cmd.SetIn(strings.NewReader(tc.input))
		cmd.Flags().Bool("stdin", false, "")
		if err := cmd.Flags().Set("stdin", "true"); err != nil {
			t.Fatal(err)
		}
		params, err := ossNativeParameters(cmd, rows[1], nil)
		if err != nil {
			t.Fatal(err)
		}
		ok := false
		for _, p := range params {
			if p.Name == tc.key && p.Value == tc.value {
				ok = true
			}
		}
		if !ok {
			t.Errorf("missing %s for %s", tc.key, tc.member)
		}
	}
	for status, want := range map[string]int{syncStatusConflict: ExitSyncConflict, syncStatusRetriesExhausted: ExitSyncRetriesExhausted, syncStatusDirtyStuck: ExitSyncDirtyStuck} {
		if got, ok := syncStatusExit(status).(*exitError); !ok || got.Code != want {
			t.Errorf("sync %s exit %v", status, got)
		}
	}
}

func TestRC7LabelPrefixRoute(t *testing.T) {
	op := liveMember{rc7Verified: true, route: "annotation/label/removeByPrefix"}
	op.Metadata.Extern.CLI.Binding = op.route
	invoke := func(m liveMember, argv ...string) ([]wire.CallArgument, error) {
		cmd := &cobra.Command{}
		for _, key := range []string{"prefix", "refs", "labels"} {
			cmd.Flags().Var(&liveFlag{}, key, "")
		}
		if err := cmd.ParseFlags(argv); err != nil {
			return nil, err
		}
		return labelPrefixInputs(cmd, cmd.Flags().Args(), []liveMember{m})
	}
	args, err := invoke(op, "demo-a", "demo-b", "--prefix", "pool:")
	if err != nil || len(args) != 2 || args[0].Name != "refs" || args[1].Name != "prefix" || args[1].Value != "pool:" || !reflect.DeepEqual(args[0].Value, []wire.Ref{{ID: "demo-a"}, {ID: "demo-b"}}) {
		t.Fatal(args, err)
	}
	for _, argv := range [][]string{{"--prefix", "p"}, {"a", "--prefix", ""}, {"a", "--prefix", "p", "--labels", "label"}, {"a", "--prefix", "p", "--refs", "b"}, {"a", "--prefix", "p", "--prefix", "p"}, {"a@r1", "--prefix", "p"}, {"//west/a", "--prefix", "p"}} {
		if _, err := invoke(op, argv...); err == nil {
			t.Fatalf("accepted %v", argv)
		}
	}
	for _, bad := range []string{"unverified", "binding", "safe"} {
		m := op
		switch bad {
		case "unverified":
			m.rc7Verified = false
		case "binding":
			m.Metadata.Extern.CLI.Binding = "other"
		case "safe":
			m.Safe = true
		}
		if _, err := invoke(m, "demo-a", "--prefix", "pool:"); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestRC7NativeInstalledMember(t *testing.T) {
	files, _, err := httpapi.RC7Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	f, err := files.Open("memory.members.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var members []json.RawMessage
	if err := json.NewDecoder(f).Decode(&members); err != nil {
		t.Fatal(err)
	}
	verify := httpapi.VerifiedRC7Operation
	id, err := installedMemberID(members, "memory", "remember", verify)
	if err != nil || id != "sys/packages/memory/remember" {
		t.Fatal(id, err)
	}
	var selected json.RawMessage
	for _, m := range members {
		var row struct{ ID wire.Ref }
		if err := json.Unmarshal(m, &row); err != nil {
			t.Fatal(err)
		}
		if row.ID.ID == id {
			selected = m
		}
	}
	var altered map[string]any
	if err := json.Unmarshal(selected, &altered); err != nil {
		t.Fatal(err)
	}
	altered["authority"] = "urn:untrusted"
	forged, err := json.Marshal(altered)
	if err != nil {
		t.Fatal(err)
	}
	for name, rows := range map[string][]json.RawMessage{"absent": {}, "duplicate": {selected, selected}, "wrong authority": {forged}, "conflict": {selected, forged}} {
		if _, err := installedMemberID(rows, "memory", "remember", verify); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if _, err := installedMemberID(members, "issue", "remember", verify); err == nil {
		t.Fatal("accepted wrong package")
	}
}

func TestRC7SingleNativePrefix(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		last  string
		valid bool
	}{
		{[]string{"--prefix", "pool:"}, "pool:", true},
		{[]string{"--prefix="}, "", false},
		{[]string{"--prefix", "pool:", "--prefix", "pool:"}, "pool:", false},
		{[]string{"--prefix=pool:", "--prefix", "pool-"}, "pool-", false},
		{[]string{"--prefix=", "--prefix=pool-"}, "pool-", false},
	} {
		cmd := &cobra.Command{Use: "remove"}
		cmd.Flags().Var(&labelPrefixValue{}, "prefix", "")
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatal(err)
		}
		if got, err := cmd.Flags().GetString("prefix"); err != nil || got != tc.last {
			t.Fatalf("legacy %q: %q %v", tc.args, got, err)
		}
		if err := checkInstalledLabelPrefix(cmd); (err == nil) != tc.valid {
			t.Errorf("%q: %v", tc.args, err)
		}
	}
}

func TestRC7GuardedUndefer(t *testing.T) {
	const row = `{"id":{"id":"a","rev":"opaque"},"type":"Task","authority":"urn:issue","body":{"status":"deferred"}}`
	for _, bad := range []string{strings.Replace(row, `"a"`, `"b"`, 1), strings.Replace(row, "Task", "Policy", 1), strings.Replace(row, "urn:issue", "urn:foreign", 1), strings.Replace(row, `"rev"`, `"scope":"elsewhere","rev"`, 1)} {
		if _, err := undeferPatch("a", "urn:issue", json.RawMessage(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	for _, c := range []struct{ body, op string }{
		{`"status":"deferred"`, "replace"},
		{`"status":"in_progress","deferUntil":"2031-01-01T00:00:00Z"`, "remove"},
		{`"status":"open"`, ""},
	} {
		raw := strings.Replace(row, `"status":"deferred"`, c.body, 1)
		args, err := undeferPatch("a", "urn:issue", json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		if c.op == "" {
			if len(args) != 0 {
				t.Fatal(args)
			}
			continue
		}
		if len(args) != 4 || args[3].Name != "ifRevision" || args[3].Value != "opaque" {
			t.Fatal(args)
		}
		guards := args[2].Value.([]map[string]any)
		if len(guards) != 3 || guards[2]["match"] != "exact" || !reflect.DeepEqual(guards[2]["type"], map[string]string{"type": "Task", "authority": "urn:issue"}) || (guards[1]["kind"] == "missing") != (c.op == "replace") {
			t.Fatal(guards)
		}
		ops := args[1].Value.(map[string]any)["operations"].([]map[string]any)
		if len(ops) != 1 || ops[0]["op"] != c.op {
			t.Fatal(ops)
		}
	}
}

func TestLiveStructuredArrayFlags(t *testing.T) {
	const first = `{"field":["id","id"],"direction":"asc"}`
	const second = `{"field":["body","title"],"direction":"desc"}`
	for _, tc := range []struct {
		name       string
		structured bool
		raw, want  []string
	}{
		{"repeat sort", true, []string{first, second}, []string{first, second}},
		{"refs and csv", true, []string{"a,b", `{"id":"c","rev":"r"}`}, []string{"a", "b", `{"id":"c","rev":"r"}`}},
		{"literal labels", false, []string{`{a,b},c`, `"one,two"`}, []string{"{a", "b}", "c", "one,two"}},
		{"quoted CSV object", true, []string{`"{""id"":""a""}",b`}, []string{`{"id":"a"}`, "b"}},
	} {
		got, err := liveArrayFlags(tc.raw, tc.structured)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s got %q, %v", tc.name, got, err)
		}
	}
	for _, bad := range []string{`{"field":["id"]`, first + "\n" + second, first + ",junk"} {
		if _, err := liveArrayFlags([]string{first, bad}, true); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestRC7PeerReadTransport(t *testing.T) {
	const authority = "urn:bdp:rc7:252b7e2251de2712cfe189cb801e6b092603dea1d71975ed746530e86be70aa9:core"
	for _, name := range []string{"list", "show"} {
		id := "sys/packages/core/" + name
		raw := json.RawMessage(`{"id":{"id":"` + id + `","rev":"r"},"body":{"packageAuthority":"` + authority + `","memberName":"` + name + `","limitsFor":"0.2.3","limits":{"maxLimit":50}}}`)
		var verify httpapi.RC7Verifier = func(string, json.RawMessage) bool { return false }
		if _, err := snapshotCoreBinding(raw, &verify); err == nil {
			t.Fatal("peer authority bypassed descriptor verification", name)
		}
		verify = func(address string, got json.RawMessage) bool { return id == address && string(raw) == string(got) }
		op, err := snapshotCoreBinding(raw, &verify)
		if err != nil || op == nil {
			t.Fatal(name, err)
		}
		read, err := boundCoreRead(raw, op)
		if err != nil || read == nil || read.Name != name || read.Path != id {
			t.Fatal(name, read, err)
		}
		if name == "list" && read.Limits.check([]wire.CallArgument{arg("limit", 51)}) == nil {
			t.Fatal("lost peer limit")
		}
	}
}

func TestRC7AnnotationWriterChoice(t *testing.T) {
	old := json.RawMessage(`{"id":{"id":"sys/packages/issue/comment"},"body":{"memberName":"addComment"}}`)
	now := json.RawMessage(`{"id":{"id":"sys/packages/annotation/comment"},"body":{"memberName":"addComment"}}`)
	for _, c := range []struct {
		rows  []json.RawMessage
		trust bool
		want  string
	}{
		{[]json.RawMessage{old}, true, "sys/packages/issue/comment"},
		{[]json.RawMessage{now}, true, "sys/packages/annotation/comment"},
		{[]json.RawMessage{old, now}, true, ""},
		{[]json.RawMessage{old}, false, ""},
		{[]json.RawMessage{now}, false, ""},
	} {
		got, err := installedMemberID(c.rows, "annotation", "addComment", func(string, json.RawMessage) bool { return c.trust })
		if got != c.want || (err != nil) != (c.want == "") {
			t.Fatal(got, err)
		}
	}
}
