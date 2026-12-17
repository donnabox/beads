//go:build cgo

// The bd connect front-door matrix (G3), run: every case in
// testdata/connect_front_door.yaml (classified by
// TestConnectFrontDoorClassifiesEveryCommand) driven through the real bd
// binary over `bd connect`, against an in-process server over embedded Dolt,
// and compared with embedded workspaces seeded the same way.
//
// Each part builds one server (startE2EServerWithStore, behind a counting
// proxy for per-case request diagnostics) and three workspaces: the served
// workspace S, an embedded twin T and an embedded oracle O. works cases run on
// S and T and must agree; refuses and pending-ruling cases run on S, must not
// write it (checked: the server's HEAD and working set, its config and wisps
// by content, and S's .beads; frontDoorStoreState says what is not compared),
// and run on O only to prove the argv is not broken. So S and T stay
// identical by construction and no case's outcome depends on its order in its
// part.
//
// The parts are declared consecutively so the binary's round-robin sharding
// deals them to distinct shards of //backend/http:http_served_test.
package bdhttp_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/types"
)

func TestE2E_ConnectFrontDoorMatrixPart1(t *testing.T) { testConnectFrontDoorMatrix(t, 1) }
func TestE2E_ConnectFrontDoorMatrixPart2(t *testing.T) { testConnectFrontDoorMatrix(t, 2) }
func TestE2E_ConnectFrontDoorMatrixPart3(t *testing.T) { testConnectFrontDoorMatrix(t, 3) }
func TestE2E_ConnectFrontDoorMatrixPart4(t *testing.T) { testConnectFrontDoorMatrix(t, 4) }

// frontDoorPartTests lists the Part tests above, in order. Every part checks
// it against frontDoorParts (frontDoorPartsDeclaredErr) before the engine
// gate, so raising the constant without declaring the new Part test, or
// dropping a Part test, fails instead of silently not running its cases.
// (A function, not a var: the Part tests call back into the check.)
func frontDoorPartTests() []func(*testing.T) {
	return []func(*testing.T){
		TestE2E_ConnectFrontDoorMatrixPart1,
		TestE2E_ConnectFrontDoorMatrixPart2,
		TestE2E_ConnectFrontDoorMatrixPart3,
		TestE2E_ConnectFrontDoorMatrixPart4,
	}
}

func frontDoorFuncName(fn func(*testing.T)) string {
	name := runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
	return name[strings.LastIndex(name, ".")+1:]
}

const (
	// frontDoorBDTimeout bounds every bd run; a hung command reports exit -1.
	frontDoorBDTimeout = 90 * time.Second
	// frontDoorListenTimeout bounds how long an observed listens case waits
	// for its listening line.
	frontDoorListenTimeout = 30 * time.Second
	frontDoorStopTimeout   = 15 * time.Second
	frontDoorFooter        = "if this change is intended (a native fix), flip the case in backend/http/" + connectFrontDoorPath + " and cite its decision record"
)

// frontDoorSide is one workspace: its directory (also its HOME) and its own
// assets directory, which {file:NAME} expands into.
type frontDoorSide struct {
	name, dir, files string
}

type frontDoorResult struct {
	stdout, stderr string
	code           int
	timedOut       bool
}

func (r frontDoorResult) String() string {
	return fmt.Sprintf("exit=%d timed_out=%v\nstdout:\n%s\nstderr:\n%s", r.code, r.timedOut, frontDoorClip(r.stdout, 3000), frontDoorClip(r.stderr, 3000))
}

func frontDoorClip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("\n... (%d more bytes)", len(s)-n)
}

// frontDoorCommonEnv keeps every bd run off the side channels that would make
// the sides differ for reasons the matrix does not test.
var frontDoorCommonEnv = []string{"BEADS_ACTOR=worker", "BD_BACKUP_ENABLED=false", "BD_EXPORT_AUTO=false"}

func frontDoorEnv(sd *frontDoorSide, extra []string) []string {
	env := append(append([]string(nil), frontDoorCommonEnv...), extra...)
	return minimalBDEnv(sd.dir, env...)
}

// frontDoorExec runs bd in sd; goroutine-safe, so it returns errors instead
// of failing a test.
func frontDoorExec(ctx context.Context, bin string, sd *frontDoorSide, stdin string, env []string, args ...string) (frontDoorResult, error) {
	ctx, cancel := context.WithTimeout(ctx, frontDoorBDTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = sd.dir
	cmd.Env = frontDoorEnv(sd, env)
	cmd.Stdin = strings.NewReader(stdin)
	var o, e strings.Builder
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	r := frontDoorResult{stdout: o.String(), stderr: e.String()}
	if err != nil {
		var ee *exec.ExitError
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			r.code, r.timedOut = -1, true
		case errors.As(err, &ee):
			r.code = ee.ExitCode()
		default:
			return r, fmt.Errorf("running bd %s on %s: %w", strings.Join(args, " "), sd.name, err)
		}
	}
	return r, nil
}

var frontDoorPlaceholder = regexp.MustCompile(`\{file:([^}]+)\}`)

// frontDoorExpand replaces {file:NAME} with sd's copy of NAME.
func frontDoorExpand(sd *frontDoorSide, args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = frontDoorPlaceholder.ReplaceAllStringFunc(a, func(m string) string {
			return filepath.Join(sd.files, frontDoorPlaceholder.FindStringSubmatch(m)[1])
		})
	}
	return out
}

func frontDoorWriteAssets(f *frontDoorFile, sd *frontDoorSide) error {
	for _, a := range f.Files {
		if err := os.WriteFile(filepath.Join(sd.files, a.Name), []byte(a.Content), 0o600); err != nil {
			return err
		}
		if a.InstallTo == "" {
			continue
		}
		dst := filepath.Join(sd.dir, filepath.FromSlash(a.InstallTo))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(a.Content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func frontDoorConnectArgs(addr string) []string {
	return e2eConnect(addr, "--expect-project-id", e2eProjectID, "--json")
}

var frontDoorInitArgs = []string{"init", "--prefix", "e2e", "--quiet", "--non-interactive", "--skip-hooks", "--skip-agents"}

// frontDoorPrepare attaches sd (attach is bd connect or bd init), writes the
// assets and, when seed is set, runs the seed; an embedded side also takes
// seed_kv through bd kv set (the served side's go into the store directly).
func frontDoorPrepare(ctx context.Context, bin string, f *frontDoorFile, sd *frontDoorSide, attach []string, seed, embedded bool) error {
	r, err := frontDoorExec(ctx, bin, sd, "", nil, attach...)
	if err != nil {
		return err
	}
	if r.code != 0 {
		return fmt.Errorf("bd %s on %s: %s", strings.Join(attach, " "), sd.name, r)
	}
	if err := frontDoorWriteAssets(f, sd); err != nil {
		return fmt.Errorf("%s assets: %w", sd.name, err)
	}
	if !seed {
		return nil
	}
	for _, args := range f.Seed {
		r, err := frontDoorExec(ctx, bin, sd, "", nil, frontDoorExpand(sd, args)...)
		if err != nil {
			return err
		}
		if r.code != 0 {
			return fmt.Errorf("seed %q on %s: %s", args, sd.name, r)
		}
	}
	if embedded {
		for _, kv := range f.SeedKV {
			r, err := frontDoorExec(ctx, bin, sd, "", nil, "kv", "set", kv.Key, kv.Value)
			if err != nil {
				return err
			}
			if r.code != 0 {
				return fmt.Errorf("seed_kv %s on %s: %s", kv.Key, sd.name, r)
			}
		}
	}
	return nil
}

// frontDoorMatrix is one part's server and workspaces.
type frontDoorMatrix struct {
	liveInputs map[string]reflectedFrontDoorInput
	asdesired  string
	proposed   bool
	expectedOp string
	calls      *frontDoorCalls
	bin        string
	file       *frontDoorFile
	store      *embeddeddolt.EmbeddedDoltStore
	proxy      string
	counter    *requestCounter
	served     *frontDoorSide
	twin       *frontDoorSide
	oracle     *frontDoorSide
}

func newFrontDoorSide(t *testing.T, name string) *frontDoorSide {
	return &frontDoorSide{name: name, dir: t.TempDir(), files: t.TempDir()}
}

// startFrontDoorServer is the one place a part's server is built.
func startFrontDoorServer(t *testing.T) (string, *embeddeddolt.EmbeddedDoltStore, *requestCounter) {
	t.Helper()
	addr, store := startE2EServerWithStore(t, e2eProjectID, e2eDatabase)
	proxy, counter := startCountingProxy(t, addr)
	return proxy, store, counter
}

func testConnectFrontDoorMatrix(t *testing.T, part int) {
	if err := frontDoorPartNameErr(t.Name(), part); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, fn := range frontDoorPartTests() {
		names = append(names, frontDoorFuncName(fn))
	}
	if err := frontDoorPartsDeclaredErr(names); err != nil {
		t.Fatal(err)
	}
	if err := frontDoorCompareErr(); err != nil {
		t.Fatal(err)
	}
	skipUnlessEmbeddedDolt(t)
	f := loadConnectFrontDoor(t)
	runs := frontDoorPart(frontDoorRuns(f), part, frontDoorParts)
	// Over BDP each case is judged by its bdp expectations, where it has them.
	if e2eBDP() {
		for i := range runs {
			runs[i].c = runs[i].c.overBDP()
		}
	}
	start := time.Now()
	m := prepareFrontDoorMatrix(t, f)
	setup := time.Since(start)

	type timing struct {
		id string
		d  time.Duration
	}
	var timings []timing
	worksFailed := ""
	for _, r := range runs {
		t.Run(r.c.ID, func(t *testing.T) {
			s := time.Now()
			fails := m.runCase(t, r)
			timings = append(timings, timing{r.c.ID, time.Since(s)})
			if len(fails) == 0 {
				return
			}
			fails = append(fails, frontDoorFooter)
			for _, msg := range fails {
				t.Errorf("%s case %s (%s): %s", r.command, r.c.ID, r.c.Class, msg)
			}
			if worksFailed != "" {
				t.Logf("an earlier works case in this part (%s) failed; the served workspace and its twin may have diverged since, so fix that one first", worksFailed)
			}
			if r.c.Class == classWorks && !r.c.Fresh && worksFailed == "" {
				worksFailed = r.c.ID
			}
		})
	}
	sort.Slice(timings, func(i, j int) bool { return timings[i].d > timings[j].d })
	var slowest []string
	for i, tm := range timings {
		if i == 8 {
			break
		}
		slowest = append(slowest, fmt.Sprintf("%s=%s", tm.id, tm.d.Round(100*time.Millisecond)))
	}
	t.Logf("part %d: setup %s; %d cases; total %s; slowest: %s", part, setup.Round(100*time.Millisecond), len(runs),
		time.Since(start).Round(100*time.Millisecond), strings.Join(slowest, " "))
}

func prepareFrontDoorMatrix(t *testing.T, f *frontDoorFile) *frontDoorMatrix {
	t.Helper()
	bin := buildBD(t)

	m := &frontDoorMatrix{bin: bin, file: f}
	m.proxy, m.store, m.counter = startFrontDoorServer(t)
	m.served = newFrontDoorSide(t, "served")
	m.twin = newFrontDoorSide(t, "embedded twin")
	m.oracle = newFrontDoorSide(t, "embedded oracle")

	// The sides prepare concurrently; the first failure cancels the others,
	// whose runs then die (exit -1), so only that first failure is reported.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		firstMu  sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		if err == nil {
			return
		}
		firstMu.Lock()
		defer firstMu.Unlock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	var wg sync.WaitGroup
	for _, sd := range []*frontDoorSide{m.twin, m.oracle} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fail(frontDoorPrepare(ctx, bin, f, sd, frontDoorInitArgs, true, true))
		}()
	}
	err := frontDoorPrepare(ctx, bin, f, m.served, frontDoorConnectArgs(m.proxy), true, false)
	for _, kv := range f.SeedKV {
		if err != nil {
			break
		}
		err = m.store.SetConfig(context.Background(), "kv."+kv.Key, kv.Value)
	}
	fail(err)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("MATRIX BUG: setup: %v", firstErr)
	}
	return m
}

// TestE2E_AsdesiredFrontDoor replays the same cases with both parsers.
// The normal fixture setup uses the existing transport. Only the command
// under test opts in. A successful response from the old tunnel must fail here.
func TestE2E_AsdesiredFrontDoor(t *testing.T) {
	testCatalogFrontDoor(t, nil)
}

// TestE2E_ProposedFrontDoor runs plain bd commands against the pinned proposed
// package. Pin each case and its wire destination independently of the legacy
// projection. Missing fixtures, unavailable operations and fallback must fail.
// Setup and verification use the ordinary transport outside the measured call.
func TestE2E_ProposedFrontDoor(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "1")
	t.Setenv("BD_EXPERIMENTAL_ASDESIRED", "")
	testCatalogFrontDoor(t, proposedNativeCases())
}

func proposedNativeCases() map[string]string {
	return map[string]string{
		"ado-status":                "ops/config/list",
		"assign":                    "issue/assign",
		"blocked":                   "issue/blocked",
		"children":                  "stdlib/children",
		"close":                     "issue/close",
		"codex-hook-session-start":  "memory/prime",
		"comment":                   "stdlib/comment",
		"comments":                  "stdlib/comments",
		"comments-add":              "stdlib/comment",
		"config-get":                "ops/config/get",
		"config-list":               "ops/config/list",
		"config-set":                "ops/config/set",
		"config-show":               "ops/config/list",
		"config-unset":              "ops/config/unset",
		"count":                     "stdlib/count",
		"count-all":                 "stdlib/count",
		"count-filtered":            "stdlib/count",
		"create":                    "issue/create",
		"create-graph":              "stdlib/createGraph",
		"create-parent":             "issue/create",
		"cursor-hook-session-start": "memory/prime",
		"delete":                    "stdlib/delete",
		"delete-dry-run":            "stdlib/delete",
		"dep-add":                   "issue/dep/add",
		"dep-cycles":                "issue/dep/cycles",
		"dep-list":                  "issue/dep/list",
		"dep-remove":                "issue/dep/remove",
		"dep-tree":                  "issue/dep/tree",
		"export":                    "stdlib/export",
		"forget":                    "memory/forget",
		"gate-add-waiter":           "issue/gate/addWaiter",
		"gate-check":                "issue/gate/list",
		"gate-create":               "issue/gate/create",
		"gate-discover":             "issue/gate/list",
		"gate-list":                 "issue/gate/list",
		"gate-resolve":              "issue/update",
		"gate-show":                 "stdlib/show",
		"github-status":             "ops/config/list",
		"gitlab-status":             "ops/config/list",
		"heartbeat":                 "issue/heartbeat",
		"human-dismiss":             "issue/close",
		"label-add":                 "stdlib/label/add",
		"label-list":                "stdlib/label/list",
		"label-remove":              "stdlib/label/remove",
		"link":                      "stdlib/link",
		"list":                      "stdlib/list",
		"list-filtered":             "stdlib/list",
		"list-label-view":           "stdlib/list",
		"memories":                  "stdlib/list",
		"mol-burn":                  "issue/mol/burn",
		"mol-current":               "stdlib/show",
		"mol-distill":               "stdlib/show",
		"mol-progress":              "issue/mol/progress",
		"mol-show":                  "stdlib/show",
		"mol-squash":                "issue/mol/squash",
		"notion-status":             "ops/config/list",
		"orphans":                   "issue/orphans",
		"ping":                      "ops/ping",
		"prime":                     "memory/prime",
		"promote":                   "issue/promote",
		"prune-dry-run":             "stdlib/list",
		"purge-dry-run":             "issue/purge",
		"query":                     "stdlib/query",
		"ready":                     "issue/ready",
		"ready-mol":                 "issue/ready",
		"recall":                    "memory/recall",
		"reclaim":                   "issue/reclaim",
		"recompute-blocked":         "issue/recomputeBlocked",
		"remember":                  "memory/remember",
		"reopen":                    "issue/reopen",
		"restore":                   "stdlib/show",
		"search":                    "stdlib/search",
		"set-state":                 "issue/setState",
		"set-state-reason":          "issue/setState",
		"show":                      "stdlib/show",
		"show-text":                 "stdlib/show",
		"state":                     "issue/state",
		"state-list":                "stdlib/label/list",
		"stats":                     "issue/status",
		"status":                    "issue/status",
		"statuses":                  "ops/config/list",
		"todo-done":                 "issue/close",
		"types":                     "stdlib/types",
		"update":                    "issue/update",
		"update-claim":              "issue/update",
		"where":                     "ops/config/list",
	}
}

// CI also checks this against the actual vendored proposed.lumen.md bytes.
const proposedSourceSHA256 = "a345fa869862692fd058191f1f64f73440783069ab739d0b13a506f9146ee40d"

// A correct-looking CLI response is insufficient if the old command shape
// crosses the wire. Check the native CRUD arguments against the fixture.
func checkProposedArguments(t *testing.T, c frontDoorCase, call frontDoorCall) {
	t.Helper()
	raw := call.envelope["arguments"]
	switch c.ID {
	case "list", "list-filtered", "list-label-view":
		checkProposedList(t, c.ID, raw)
		return
	case "show", "show-text", "gate-show", "restore", "update", "update-claim", "create", "create-parent",
		"remember", "memories", "human-dismiss", "todo-done", "reclaim", "export", "mol-show", "mol-current", "mol-distill",
		"gate-create", "gate-add-waiter", "gate-resolve", "gate-list", "gate-discover", "gate-check",
		"delete", "delete-dry-run", "mol-burn", "purge-dry-run", "recompute-blocked", "statuses", "create-graph", "prune-dry-run":
	default:
		return
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	ref := func(id string) any { return []any{map[string]any{"id": id}} }
	want := map[string]any{}
	switch c.ID {
	case "gate-create", "gate-add-waiter", "gate-resolve", "purge-dry-run", "recompute-blocked":
		var actor struct {
			Principals []struct{ ID, DisplayName string }
		}
		if json.Unmarshal(call.envelope["provenance"], &actor) != nil ||
			len(actor.Principals) != 1 || actor.Principals[0].ID != "urn:beads:actor:worker" || actor.Principals[0].DisplayName != "worker" {
			t.Error("expected the native actor in BDP provenance")
		}
		switch c.ID {
		case "purge-dry-run":
			want["force"] = false
		case "recompute-blocked":
			// No arguments. Compare the store before and after both of
			// these calls even though their declarations permit writes.
		case "gate-create":
			want["blocks"], want["type"], want["title"] = map[string]any{"id": c.Args[3]}, c.Args[5], c.Args[7]
		case "gate-add-waiter":
			want["gate"], want["waiter"] = map[string]any{"id": c.Args[2]}, c.Args[3]
		case "gate-resolve":
			want["refs"], want["status"] = ref(c.Args[2]), "closed"
			want["precondition"] = []any{map[string]any{"kind": "compare", "field": []any{"type"}, "op": "eq", "value": "issue/gate"}}
		}
	case "gate-list", "gate-discover", "gate-check":
		want["limit"] = map[string]float64{"gate-list": 50, "gate-discover": 0, "gate-check": 100}[c.ID]
		exclude := func(field string, value any) any {
			cond := map[string]any{"kind": "compare", "field": []any{"body", field}, "op": "eq", "value": value}
			return map[string]any{"kind": "not", "expr": map[string]any{"kind": "cond", "condition": cond}}
		}
		terms := []any{exclude("status", "closed")}
		if c.ID == "gate-check" {
			terms = append(terms, exclude("isTemplate", true))
		}
		want["where"] = map[string]any{"kind": "all", "of": terms}
	case "mol-show", "mol-current", "mol-distill":
		want["scope"], want["refs"] = nil, ref(c.Args[2])
		want["select"] = map[string]any{"include": []any{"/body/subgraph"}}
	case "delete", "delete-dry-run":
		want["refs"], want["dryRun"] = ref(c.Args[1]), c.ID == "delete-dry-run"
	case "mol-burn":
		want["refs"], want["force"] = ref(c.Args[2]), true
	case "prune-dry-run":
		want["limit"] = float64(0)
		cond := func(condition any) any { return map[string]any{"kind": "cond", "condition": condition} }
		want["scope"] = nil
		want["where"] = map[string]any{"kind": "all", "of": []any{
			cond(map[string]any{"kind": "compare", "field": []any{"storageClass"}, "op": "eq", "value": "durable"}),
			cond(map[string]any{"kind": "compare", "field": []any{"body", "status"}, "op": "eq", "value": "closed"}),
			cond(map[string]any{"kind": "missing", "field": []any{"body", "wispType"}}),
			cond(map[string]any{"kind": "matches", "field": []any{"id", "id"}, "pattern": "*", "using": "glob"}),
		}}
	case "create-graph":
		plan, _ := got["plan"].(map[string]any)
		nodes, _ := plan["nodes"].([]any)
		if len(nodes) != 2 {
			t.Fatal("expected proposed graph root and step")
		}
		root, _ := nodes[0].(map[string]any)
		body, _ := root["body"].(map[string]any)
		owner, ok := body["owner"].(string)
		if !ok {
			t.Fatal("missing proposed graph owner")
		}
		node := func(key, typ, id, title string) any {
			return map[string]any{"key": key, "type": typ, "body": map[string]any{"id": id, "title": title, "owner": owner}}
		}
		want["plan"] = map[string]any{
			"nodes": []any{node("g", "issue/epic", "e2e-ngraph", "FD graph root"), node("g.1", "issue/task", "e2e-ngraph.1", "FD graph step")},
			"edges": []any{map[string]any{"type": "issue/parent-child", "source": "g.1", "target": "g"}},
		}
	case "statuses":
		// The complete configuration listing needs no key parameter.
	case "reclaim":
		want["olderThan"] = "PT600S"
	case "remember":
		want["text"], want["key"] = c.Args[1], c.Args[3]
	case "memories":
		want["limit"] = float64(0)
		want["scope"] = nil
		want["where"] = map[string]any{
			"kind":      "cond",
			"condition": map[string]any{"kind": "compare", "field": []any{"type"}, "op": "eq", "value": "memory/memory"},
		}
	case "human-dismiss", "todo-done":
		want["refs"], want["force"], want["reason"] = ref(c.Args[2]), true, "Completed"
		if c.ID == "human-dismiss" {
			want["reason"] = "Dismissed"
		}
	case "export":
		where, _ := got["where"].(map[string]any)
		of, _ := where["of"].([]any)
		if where["kind"] != "all" || len(of) == 0 {
			t.Error("expected an export filter with the native exclusions")
		}
		want["scope"], want["where"], want["includeMemories"] = nil, where, false
	case "show", "show-text", "restore", "gate-show":
		id := c.Args[1]
		if c.ID == "gate-show" {
			id = c.Args[2]
		}
		want["scope"], want["refs"] = nil, ref(id)
	case "update", "update-claim":
		want["refs"] = ref(c.Args[1])
		if c.ID == "update" {
			want["priority"] = float64(1)
		} else {
			want["claim"] = true
		}
	case "create", "create-parent":
		want["priority"], want["waitsForGate"] = float64(2), "all-children"
		want["scope"], want["type"], want["status"], want["title"] = nil, "issue/task", "open", c.Args[1]
		body, _ := got["body"].(map[string]any)
		owner, ok := body["owner"].(string)
		if !ok {
			t.Fatal("missing proposed create owner")
		}
		want["body"] = map[string]any{"owner": owner}
		if c.ID == "create" {
			want["requestedId"] = map[string]any{"kind": "exact", "value": c.Args[3]}
		} else {
			want["parent"] = map[string]any{"id": c.Args[3]}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s arguments differ from the native fixture", c.ID)
	}
}

// The proposed list operation takes a QueryExpr and independent parameters.
// The native rendering checks alone cannot detect an old options envelope.
func checkProposedList(t *testing.T, id string, raw json.RawMessage) {
	t.Helper()
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatalf("decode list arguments: %v", err)
	}
	names := []string{"scope", "where", "limit"}
	if id == "list-filtered" {
		names = []string{"scope", "where", "sort", "limit"}
	}
	if len(args) != len(names) {
		t.Fatalf("got %d list arguments, want %v", len(args), names)
	}
	for _, name := range names {
		if _, ok := args[name]; !ok {
			t.Fatalf("missing list argument %q", name)
		}
	}
	var expr struct {
		Kind string
		Of   []json.RawMessage
	}
	if string(args["scope"]) != "null" || json.Unmarshal(args["where"], &expr) != nil || expr.Kind != "all" || len(expr.Of) == 0 {
		t.Error("expected scope null and a nonempty list predicate")
	}
	if id == "list-filtered" {
		var order []struct {
			Field     []string
			Direction string
		}
		if json.Unmarshal(args["sort"], &order) != nil || len(order) != 1 || !reflect.DeepEqual(order[0].Field, []string{"id", "id"}) || order[0].Direction != "asc" || string(args["limit"]) != "3" {
			t.Error("expected ascending ID order and limit 3")
		}
	} else if id == "list" && string(args["limit"]) != "0" {
		t.Error("expected explicit unlimited list")
	}
}

func testCatalogFrontDoor(t *testing.T, proposed map[string]string) {
	t.Helper()
	testCatalogFrontDoorWithInputs(t, proposed, nil)
}

func testCatalogFrontDoorWithInputs(t *testing.T, proposed map[string]string, inputs map[string]reflectedFrontDoorInput) {
	t.Helper()
	skipUnlessEmbeddedDolt(t)
	t.Setenv(e2eProtocolEnv, "bdp")
	f := loadConnectFrontDoor(t)
	runs := frontDoorRuns(f)
	byID := make(map[string]frontDoorRun)
	works := 0
	for _, r := range runs {
		if r.c.Class == classWorks {
			works++
			byID[r.c.ID] = r
		} else if r.c.Class == classRefuses && r.c.ID == "heartbeat-ttl" {
			byID[r.c.ID] = r
		}
	}
	type selection struct {
		id, op string
		write  bool
	}
	// Variants keep the original checks (including write verification)
	// but are counted separately from the unmodified corpus.
	variantIDs := make(map[string]bool)
	variant := func(base selection, id string, args ...string) selection {
		r, ok := byID[base.id]
		if _, exists := byID[id]; exists || !ok || r.c.Class != classWorks {
			t.Fatalf("invalid variant %s of %s", id, base.id)
		}
		r.c.ID, r.c.Args = id, args
		byID[id] = r
		variantIDs[id] = true
		return selection{id, base.op, base.write}
	}
	status := selection{"status", "issue/status", false}
	count := selection{"count", "stdlib/count", false}
	setState := selection{"set-state", "issue/setState", true}
	cases := []selection{
		{"audit-record", "", false},
		{"backup-status", "", false},
		{"config-validate", "", false},
		{"context", "", false},
		{"cook", "", false},
		{"init-safety", "", false},
		{"upgrade-status", "", false},
		{"ado-status", "ops/config/list", false},
		{"github-status", "ops/config/list", false},
		{"gitlab-status", "ops/config/list", false},
		{"notion-status", "ops/config/list", false},
		{"config-show", "ops/config/list", false},
		{"where", "ops/config/list", false},
		{"state-list", "issue/stateList", false},
		{"statuses", "issue/statuses", false},
		{"memories", "memory/listValues", false},
		{"remember", "memory/store", true},
		{"show", "issue/show", false},
		{"show-text", "issue/show", false},
		{"list", "stdlib/list", false},
		variant(selection{"list", "stdlib/list", false}, "list-filtered", "list", "--status", "open", "--type", "task", "--no-assignee", "--sort", "id", "--limit", "3", "--json"),
		variant(selection{"list", "stdlib/list", false}, "list-label-view", "list", "--id", "e2e-tclose", "--skip-labels", "--json"),
		{"query", "stdlib/query", false},
		{"search", "stdlib/search", false},
		{"children", "stdlib/children", false},
		{"blocked", "issue/blocked", false},
		{"ready", "issue/readyRead", false},
		{"ready-mol", "issue/readyRead", false},
		{"dep-list", "issue/dep/list", false},
		{"dep-tree", "issue/dep/tree", false},
		{"dep-cycles", "issue/dep/cycles", false},
		{"assign", "issue/assign", true},
		{"close", "issue/close", true},
		{"reopen", "issue/reopen", true},
		{"promote", "issue/promote", true},
		{"update", "issue/updateOne", true},
		{"update-claim", "issue/updateOne", true},
		{"reclaim", "issue/reclaim", false},
		{"rules-audit", "", false},
		{"rules-compact", "", false},
		{"mol-seed", "", false},
		{"mol-pour-dry-run", "", false},
		{"mol-wisp-create-dry-run", "", false},
		{"dep-bare", "", false},
		{"dolt-show", "", false},
		{"dolt-commit", "", false},
		{"vc-commit", "", false},
		{"restore", "issue/show", false},
		{"mol-show", "issue/mol/show", false},
		{"mol-current", "issue/mol/current", false},
		{"orphans", "issue/orphansRead", false},
		{"export", "stdlib/export", false},
		{"create", "issue/createOne", true},
		{"create-parent", "issue/createOne", true},
		{"create-graph", "issue/createGraph", true},
		{"delete", "issue/deleteOne", true},
		{"delete-dry-run", "issue/deleteOne", false},
		{"gate-check", "issue/gate/inspect", false},
		{"gate-discover", "issue/gate/pending", false},
		{"gate-list", "issue/gate/open", false},
		{"gate-show", "issue/gate/show", false},
		{"gate-add-waiter", "issue/gate/wait", true},
		{"gate-resolve", "issue/gate/resolve", true},
		{"human-dismiss", "issue/human/dismiss", true},
		{"todo-done", "issue/todo/done", true},
		{"prune-dry-run", "issue/prunePreview", false},
		{"purge-dry-run", "issue/purgePreview", false},
		{"recompute-blocked", "issue/blockedMaintenance", false},
		{"prime", "memory/listValues", false},
		{"cursor-hook-session-start", "memory/listValues", false},
		{"codex-hook-session-start", "memory/listValues", false},
		{"gate-create", "issue/gate/createHuman", true},
		{"mol-wisp", "", false},
		{"mol-burn", "issue/mol/burn", true},
		{"mol-distill", "issue/mol/distillGraph", false},
		{"mol-squash", "issue/mol/squash", true},
		status,
		variant(status, "stats", "stats", "--json"),
		count,
		variant(selection{"count", "issue/countFiltered", false}, "count-filtered", "count", "--status", "open", "--type", "task", "--by-priority", "--json"),
		variant(count, "count-all", "count", "--include-ephemeral", "--json"),
		{"ping", "ops/ping", false},
		{"config-get", "ops/config/get", false},
		{"config-list", "ops/config/list", false},
		{"types", "stdlib/types", false},
		{"mol-progress", "issue/mol/progress", false},
		{"label-list", "stdlib/label/list", false},
		{"state", "issue/state", false},
		{"comments", "stdlib/comments", false},
		{"comments-list", "", false}, // local usage error, never an issue lookup
		{"recall", "memory/recall", false},
		{"config-set", "ops/config/set", true},
		{"config-unset", "ops/config/unset", true},
		{"label-add", "stdlib/label/add", true},
		{"label-remove", "stdlib/label/remove", true},
		{"comment", "stdlib/comment", true},
		{"comments-add", "stdlib/comment", true},
		{"forget", "memory/forget", true},
		setState,
		variant(setState, "set-state-reason", "set-state", "e2e-tstate", "mode=slow", "--reason", "waiting for review", "--json"),
		{"heartbeat-ttl", "", false}, // refuse before renewing the lease
		{"heartbeat", "issue/heartbeat", true},
		{"dep-add", "issue/dep/add", true},
		{"link", "stdlib/link", true},
		{"dep-remove", "issue/dep/remove", true},
	}
	variants := len(variantIDs)
	selectedWorks := 0
	selected := make(map[string]bool, len(cases))
	for _, tc := range cases {
		if selected[tc.id] {
			t.Fatalf("duplicate asdesired case %q", tc.id)
		}
		selected[tc.id] = true
		if byID[tc.id].c.Class == classWorks {
			selectedWorks++
		}
		if proposed == nil {
			t.Logf("asdesired selected case: %s", tc.id)
		}
	}
	for id, r := range byID {
		if r.c.Class == classWorks && !selected[id] {
			t.Errorf("missing asdesired coverage for %q", id)
		}
	}
	if selectedWorks-variants != works {
		t.Fatalf("selected %d original works cases, want %d", selectedWorks-variants, works)
	}
	modes := []string{"current", "projected"}
	if proposed == nil {
		t.Logf("asdesired: %d selected for each CLI (%d of %d works, %d refusals, %d variants, %d total corpus cases)", len(cases), selectedWorks-variants, works, len(cases)-selectedWorks, variants, len(runs))
	} else {
		modes = []string{"current"}
		for i, tc := range cases {
			kind := "working"
			if variantIDs[tc.id] {
				kind = "variant"
			} else if byID[tc.id].c.Class == classRefuses {
				kind = "refusal"
			}
			if tc.op != "" {
				op, ok := proposed[tc.id]
				if !ok || op == "" || byID[tc.id].c.Class != classWorks {
					t.Fatalf("unclassified proposed data fixture %s", tc.id)
				}
				cases[i].op = op
			} else if _, ok := proposed[tc.id]; ok {
				t.Fatalf("client fixture %s cannot count as a proposed data call", tc.id)
			}
			t.Logf("proposed selected case: %s %s", tc.id, kind)
		}
		if want := len(proposed) + 18 + 1; len(cases) != want {
			t.Fatalf("found %d fixtures, want %d including 18 client-side cases and one refusal", len(cases), want)
		}
	}
	if inputs != nil {
		if len(inputs) != 86 || len(inputs) != len(proposed) || works != 98 || variants != 6 {
			t.Fatalf("stale reflected front door fixture inventory")
		}
		for id, op := range proposed {
			in, ok := inputs[id]
			if !ok || in.Operation != op || len(in.Argv) == 0 {
				t.Fatalf("missing or mismatched reflected input for %s", id)
			}
		}
		modes = append(modes, "reflected")
	}
	// Share only the observed requests, never the backing stores.
	calls := newFrontDoorCalls()
	// The two parsers start from independent copies of the same seed.
	// The second state change follows the original write and its replay.
	for _, mode := range modes {
		m := prepareFrontDoorMatrix(t, f)
		m.proposed = proposed != nil
		m.liveInputs = inputs
		if m.proposed && mode != "reflected" {
			t.Run("server-refusal", m.checkProposedRefusal)
		}
		for _, tc := range cases {
			if inputs != nil && tc.op == "" {
				// The existing native gate covers 18 local actions and a refusal.
				// This paired test exercises only actual remote operations.
				continue
			}
			r, ok := byID[tc.id]
			if tc.id == "gate-create" {
				r.c.Verify = [][]string{{"show", r.c.Args[3], "--json"}}
			}
			if tc.id == "heartbeat" && len(r.c.Verify) == 0 {
				// The original heartbeat case checks the response only. Also
				// compare the persisted lease on both independent stores.
				r.c.Verify = [][]string{{"show", r.c.Args[1], "--json"}}
			}
			if (tc.id == "heartbeat-ttl") != (r.c.Class == classRefuses) {
				t.Fatalf("unexpected fixture class for %q", tc.id)
			}
			if !ok || (r.c.Fresh && tc.id != "recompute-blocked" && tc.id != "gate-create") || tc.write != (len(r.c.Verify) > 0) {
				t.Fatalf("unexpected fixture or missing write verification for %q", tc.id)
			}
			t.Run(tc.id+"/"+mode, func(t *testing.T) {
				m.asdesired, m.expectedOp, m.calls = mode, tc.op, calls
				if mode == "reflected" {
					t.Cleanup(func() {
						if !t.Failed() && !t.Skipped() {
							kind := "original"
							if variantIDs[tc.id] {
								kind = "variant"
							}
							t.Logf("reflected verified %s %s %s %s", proposedSourceSHA256, kind, tc.id, tc.op)
						}
					})
				}
				for _, msg := range m.runCase(t, r) {
					t.Error(msg)
				}
				// After the original write and its persistence checks, replay
				// against the changed stores. The replay must match the native
				// no-op response and pass the read-only store snapshot check.
				replay := r
				switch tc.id {
				case "config-unset":
					// The fixture creates the row. Replay against absence.
					replay.c.Setup = nil
				case "set-state", "set-state-reason":
					replay.c.ExpectStdout = `"changed"\s*:\s*false`
				case "dep-add", "link":
					replay.c.ExpectStdout = `"status"\s*:\s*"added"`
				case "dep-remove":
					replay.c.ExpectStdout = `"removed"\s*:\s*false`
				default:
					return
				}
				replay.c.Verify = nil
				for _, msg := range m.runCase(t, replay) {
					t.Errorf("replay: %s", msg)
				}
			})
		}
	}
}

// A real server refusal is terminal. The nonexistent issue must provoke one
// proposed write, a 404 Problem and no other data request or local mutation.
func (m *frontDoorMatrix) checkProposedRefusal(t *testing.T) {
	const op = "stdlib/label/add"
	before, err := frontDoorStoreStateOf(m.store)
	if err != nil {
		t.Fatal(err)
	}
	local := frontDoorLocalSnapshot(m.served.dir)
	c := m.counter
	c.reset()
	c.mu.Lock()
	c.capturePath = "/v-bdp/sys/packages/" + op + "/-/call"
	c.mu.Unlock()
	res, err := frontDoorExec(t.Context(), m.bin, m.served, "", []string{"BD_EXPERIMENTAL_PROPOSED=1"},
		"label", "add", "e2e-missing-refusal-target", "fd:unwritten", "--json")
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	wire := append([]string(nil), c.wire...)
	status, digest := c.callStatus, c.proposedSHA256
	c.capturePath = ""
	c.mu.Unlock()
	if err := checkAsdesiredCall(wire, op, 1); err != nil {
		t.Errorf("refusal: %v, requests %v", err, wire)
	} else if wire[len(wire)-1] != "POST /v-bdp/sys/packages/"+op+"/-/call" {
		t.Errorf("additional requests after refusal: %v", wire)
	}
	if status != 404 || digest != proposedSourceSHA256 || res.code != 4 || !frontDoorHasCode(res, "resource-not-found") {
		t.Errorf("expected proposed resource-not-found and exit 4, got HTTP %d, digest %q, %s", status, digest, res)
	}
	after, err := frontDoorStoreStateOf(m.store)
	if err != nil {
		t.Fatal(err)
	}
	if diff := frontDoorStoreDiff(before, after); diff != "" {
		t.Errorf("server store changed after refusal: %s", diff)
	}
	if diff := frontDoorSnapshotDiff(local, frontDoorLocalSnapshot(m.served.dir)); len(diff) > 0 {
		t.Errorf("local workspace changed after refusal: %v", diff)
	}
}

// Compare the actual request, including named arguments and actor attribution.
// Each invocation must supply its own idempotency key. Never print payloads.
type frontDoorCall struct {
	envelope map[string]json.RawMessage
	fields   map[string]any
}

type frontDoorCalls struct {
	byCase map[string]frontDoorCall
	keys   map[string]bool
}

func newFrontDoorCalls() *frontDoorCalls {
	return &frontDoorCalls{byCase: make(map[string]frontDoorCall), keys: make(map[string]bool)}
}

func (calls *frontDoorCalls) record(id string, body []byte, provenance []string) error {
	if len(provenance) != 0 {
		return fmt.Errorf("%s: unexpected legacy caller provenance header", id)
	}
	var call frontDoorCall
	if err := json.Unmarshal(body, &call.envelope); err != nil {
		return fmt.Errorf("%s: invalid call envelope: %w", id, err)
	}
	var key string
	if json.Unmarshal(call.envelope["idempotencyKey"], &key) != nil || key == "" {
		return fmt.Errorf("%s: missing idempotency key", id)
	}
	delete(call.envelope, "idempotencyKey")
	var args map[string]json.RawMessage
	if json.Unmarshal(call.envelope["arguments"], &args) != nil || args == nil {
		return fmt.Errorf("%s: missing or invalid arguments", id)
	}
	if calls.keys[key] {
		return fmt.Errorf("%s: separate invocations reused an idempotency key", id)
	}
	// Object order is irrelevant, including inside structured arguments.
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&call.fields); err != nil {
		return err
	}
	delete(call.fields, "idempotencyKey")
	if before, ok := calls.byCase[id]; ok {
		if !reflect.DeepEqual(before.fields["provenance"], call.fields["provenance"]) {
			return fmt.Errorf("%s: caller provenance differs between invocations", id)
		}
		if !reflect.DeepEqual(before.fields, call.fields) {
			return fmt.Errorf("%s: catalog request differs between invocations", id)
		}
	}
	calls.keys[key] = true
	calls.byCase[id] = call
	return nil
}

func TestFrontDoorCallParity(t *testing.T) {
	body := func(key, value string) []byte {
		return []byte(fmt.Sprintf(`{"arguments":{"key":%q},"idempotencyKey":%q,"provenance":{"principals":[{"id":"urn:beads:actor:fixture"}]}}`, value, key))
	}
	calls := newFrontDoorCalls()
	for _, key := range []string{"current", "replay", "projected"} {
		if err := calls.record("get", body(key, "fd.get"), nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name       string
		payload    []byte
		provenance []string
		want       string
	}{
		{"different value", body("new", "fd.other"), nil, "catalog request"},
		{"missing actor", []byte(`{"arguments":{"key":"fd.get"},"idempotencyKey":"new"}`), nil, "caller provenance"},
		{"header actor", body("new", "fd.get"), []string{"fixture"}, "legacy caller provenance"},
		{"array arguments", []byte(`{"arguments":[],"idempotencyKey":"new"}`), nil, "arguments"},
		{"missing arguments", []byte("{\"idempotencyKey\":\"new\"}"), nil, "arguments"},
		{"missing key", body("", "fd.get"), nil, "missing idempotency"},
		{"reused first key", body("current", "fd.get"), nil, "reused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := calls.record("get", tc.payload, tc.provenance)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

func checkAsdesiredCall(wire []string, op string, want int) error {
	verified := false
	calls := 0
	for _, line := range wire {
		switch line {
		case "POST /v-bdp/sys/packages/" + op + "/-/call":
			if !verified {
				return fmt.Errorf("called %s before checking the project", op)
			}
			calls++
		case "POST /v-bdp/sys/packages/asbuilt/getContext/-/call":
			verified = true
		case
			"GET /v-bdp/sys/capabilities", "GET /v-bdp", "GET /v-bdp/":
		// Connection handshake.
		default:
			return fmt.Errorf("unexpected HTTP request %q", line)
		}
	}
	if calls != want {
		return fmt.Errorf("got %d calls to %s, want %d", calls, op, want)
	}
	return nil
}

// frontDoorStoreState is what the no-write check compares on the server's
// store: its HEAD (commit and root hashes), its working-set status, and the
// contents of two places those miss. The config table (where kv and config
// writes land) stays dirty for the whole part, since the server's own setup
// and seed_kv never commit, so status alone cannot see a further uncommitted
// write to it; and the wisp tables are dolt_ignore'd (migration 0019), so a
// wisp write reaches neither HEAD nor status. Of those tables only the wisps
// and their labels are compared. The other dolt_ignore'd tables (the wisps'
// dependencies, comments and events, events, leases, bd_events_journal and
// bd_events_seq; internal/storage/schema's doltIgnorePatterns) are not, so a
// refusal that wrote only to them would pass.
type frontDoorStoreState struct{ head, status, config, wisps string }

func frontDoorStoreStateOf(store *embeddeddolt.EmbeddedDoltStore) (frontDoorStoreState, error) {
	ctx := context.Background()
	commit, root, err := store.GetHeadHashes(ctx)
	if err != nil {
		return frontDoorStoreState{}, err
	}
	st, err := store.Status(ctx)
	if err != nil {
		return frontDoorStoreState{}, err
	}
	status, err := json.Marshal(st)
	if err != nil {
		return frontDoorStoreState{}, err
	}
	cfg, err := store.GetAllConfig(ctx)
	if err != nil {
		return frontDoorStoreState{}, err
	}
	config, err := json.Marshal(cfg) // map keys marshal sorted
	if err != nil {
		return frontDoorStoreState{}, err
	}
	wisps, err := store.ListWisps(ctx, types.WispFilter{IncludeClosed: true})
	if err != nil {
		return frontDoorStoreState{}, err
	}
	ids := make([]string, 0, len(wisps))
	for _, w := range wisps {
		ids = append(ids, w.ID)
	}
	labels, err := store.GetLabelsForIssues(ctx, ids)
	if err != nil {
		return frontDoorStoreState{}, err
	}
	sort.Slice(wisps, func(i, j int) bool { return wisps[i].ID < wisps[j].ID })
	wispState, err := json.Marshal(struct {
		Issues []*types.Issue
		Labels map[string][]string
	}{wisps, labels})
	if err != nil {
		return frontDoorStoreState{}, err
	}
	return frontDoorStoreState{head: commit + "/" + root, status: string(status), config: string(config), wisps: string(wispState)}, nil
}

// frontDoorStoreDiff names what changed between two states; "" when nothing.
func frontDoorStoreDiff(before, after frontDoorStoreState) string {
	var out []string
	for _, f := range []struct{ name, a, b string }{
		{"HEAD", before.head, after.head},
		{"status", before.status, after.status},
		{"config", before.config, after.config},
		{"wisps", before.wisps, after.wisps},
	} {
		if f.a != f.b {
			out = append(out, fmt.Sprintf("%s %s -> %s", f.name, frontDoorClip(f.a, 1500), frontDoorClip(f.b, 1500)))
		}
	}
	return strings.Join(out, "; ")
}

// frontDoorLocalVolatile is what a command may rewrite in .beads without
// writing anything: last-touched (the id --current resolves), the local
// version stamp, and lock files.
func frontDoorLocalVolatile(rel string) bool {
	base := filepath.Base(rel)
	return base == "last-touched" || base == ".local_version" || strings.HasSuffix(base, ".lock") || base == "LOCK"
}

// frontDoorLocalSnapshot hashes every non-volatile file under dir/.beads.
func frontDoorLocalSnapshot(dir string) map[string]string {
	out := map[string]string{}
	_ = filepath.WalkDir(filepath.Join(dir, ".beads"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || frontDoorLocalVolatile(rel) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		out[rel] = fmt.Sprintf("%x", sha256.Sum256(b))
		return nil
	})
	return out
}

func frontDoorSnapshotDiff(a, b map[string]string) []string {
	var out []string
	for k, v := range a {
		if w, ok := b[k]; !ok {
			out = append(out, k+" (removed)")
		} else if w != v {
			out = append(out, k+" (changed)")
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, k+" (new)")
		}
	}
	sort.Strings(out)
	return out
}

// freshPair is a fresh case's own unseeded served workspace and an embedded
// workspace that is both its twin and its oracle. A fresh works case also gets
// its own server, so the ids it mints never reach the part's server.
func (m *frontDoorMatrix) freshPair(t *testing.T, c frontDoorCase) (served, twin *frontDoorSide, store *embeddeddolt.EmbeddedDoltStore, counter *requestCounter, err error) {
	served, twin = newFrontDoorSide(t, "fresh served"), newFrontDoorSide(t, "fresh embedded")
	addr, store, counter := m.proxy, m.store, m.counter
	if c.Class == classWorks {
		addr, store, counter = startFrontDoorServer(t)
	}
	ctx := context.Background()
	if err := frontDoorPrepare(ctx, m.bin, m.file, served, frontDoorConnectArgs(addr), false, false); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("fresh served workspace: %w", err)
	}
	if err := frontDoorPrepare(ctx, m.bin, m.file, twin, frontDoorInitArgs, false, true); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("fresh embedded workspace: %w", err)
	}
	return served, twin, store, counter, nil
}

func (m *frontDoorMatrix) runCase(t *testing.T, r frontDoorRun) []string {
	c := r.c
	var fails []string
	failf := func(format string, a ...any) { fails = append(fails, fmt.Sprintf(format, a...)) }
	served, twin, oracle := m.served, m.twin, m.oracle
	store, counter := m.store, m.counter
	if c.Fresh {
		var err error
		if served, twin, store, counter, err = m.freshPair(t, c); err != nil {
			return []string{"MATRIX BUG: " + err.Error()}
		}
		oracle = twin
	}
	live := m.asdesired == "reflected"
	measuring := false
	run := func(sd *frontDoorSide, args []string) frontDoorResult {
		t.Helper()
		env := frontDoorExpand(sd, c.Env)
		if m.liveInputs != nil && (c.ID == "create" || c.ID == "create-parent" || c.ID == "create-graph") {
			// Only these create operations declare an owner in their input.
			// Gate ownership instead comes from the server environment.
			env = append(env, "GIT_AUTHOR_EMAIL="+matrixOwner)
		}
		if measuring && sd == served && m.asdesired != "" {
			if m.proposed {
				env = append(env, "BD_EXPERIMENTAL_PROPOSED=1")
			} else {
				env = append(env, "BD_EXPERIMENTAL_ASDESIRED=1")
			}
		}
		res, err := frontDoorExec(context.Background(), m.bin, sd, c.Stdin, env, frontDoorExpand(sd, args)...)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	sides := []*frontDoorSide{served, twin}
	if oracle != twin {
		sides = append(sides, oracle)
	}
	for _, args := range c.Setup {
		for _, sd := range sides {
			if res := run(sd, args); res.code != 0 {
				return []string{fmt.Sprintf("MATRIX BUG: setup %q failed on %s: %s", args, sd.name, res)}
			}
		}
	}

	if m.asdesired != "" && m.expectedOp == "ops/config/unset" && len(c.Verify) > 0 {
		stored, err := store.GetAllConfig(t.Context())
		if err != nil || stored[c.Args[2]] == "" {
			t.Fatalf("config unset needs a seeded row for %s: %v", c.Args[2], err)
		}
	}

	checkStore := (m.asdesired != "" && len(c.Verify) == 0) || c.Class == classRefuses || c.Class == classPendingRuling || c.Class == classServedOnly
	localOnly := m.asdesired != "" && m.expectedOp == ""
	checkLocal := (localOnly && c.ID != "audit-record" && c.ID != "upgrade-status") || c.Class == classRefuses || c.Class == classServedOnly || (c.Class == classPendingRuling && c.Observed.Writes == "none")
	var before frontDoorStoreState
	var beforeLocal map[string]string
	if checkStore {
		var err error
		if before, err = frontDoorStoreStateOf(store); err != nil {
			t.Fatal(err)
		}
		beforeLocal = frontDoorLocalSnapshot(served.dir)
	}
	counter.reset()
	var sr frontDoorResult
	listened := false
	if c.Class == classPendingRuling && c.Observed.Listens {
		sr, listened = m.runListening(t, served, c)
	} else {
		args := c.Args
		if live {
			input, ok := m.liveInputs[c.ID]
			if !ok || input.Operation != m.expectedOp {
				t.Fatalf("no reflected action for %s", c.ID)
			}
			args = append([]string{"reflected", "--json"}, input.Argv...)
		}
		if m.asdesired == "projected" {
			// The paired payload oracle exercises the local Lumen projection.
			// Live reflection has an additional discovery round trip and its
			// own output contract. Never treat this gate as reflected parity.
			args = append([]string{"asdesired"}, args...)
		}
		measuring = true
		if m.asdesired != "" && len(c.Verify) > 0 {
			// A projected write must honor the same local veto before any data call.
			if !live {
				switch m.expectedOp {
				case "memory/forget", "issue/dep/remove", "issue/dep/add", "stdlib/link":
					// These results lack fields the text renderers require.
					textArgs := make([]string, 0, len(args))
					for _, word := range args {
						if word != "--json" {
							textArgs = append(textArgs, word)
						}
					}
					rejected := run(served, textArgs)
					if rejected.code != 1 || !strings.Contains(rejected.stderr, "requires --json") {
						return []string{fmt.Sprintf("unsafe text write: %s", rejected)}
					}
				}
			}
			readonlyArgs := append(append([]string(nil), args...), "--readonly")
			refused := run(served, readonlyArgs)
			counter.mu.Lock()
			wire := append([]string(nil), counter.wire...)
			counter.mu.Unlock()
			if err := checkMatrixRequests(wire, m.expectedOp, 0, live); err != nil || refused.code != 1 || !strings.Contains(refused.stderr, "read-only") {
				return []string{fmt.Sprintf("readonly must refuse before a data call: %s, wire %v, error %v", refused, wire, err)}
			}
			counter.reset()
		}
		if m.asdesired != "" && !localOnly {
			counter.mu.Lock()
			counter.capturePath = "/v-bdp/sys/packages/" + m.expectedOp + "/-/call"
			counter.mu.Unlock()
		}
		sr = run(served, args)
		measuring = false
	}
	requests := counter.snapshot()
	if m.asdesired != "" {
		counter.mu.Lock()
		requests = append([]string(nil), counter.wire...)
		body, provenance := counter.callBody, counter.provenance
		observed, status := counter.proposedSHA256, counter.callStatus
		reply := counter.callReply
		counter.capturePath = ""
		counter.mu.Unlock()
		if localOnly {
			if m.proposed {
				// These commands may verify project identity. No data calls,
				// including compatibility reads, are allowed on this path.
				kind := "local"
				var want []string
				switch c.ID {
				case "audit-record", "backup-status", "config-validate", "cook", "init-safety", "upgrade-status",
					"rules-audit", "mol-seed", "dep-bare", "dolt-commit", "vc-commit", "mol-wisp":
					want = []string{"POST /v-bdp/sys/packages/asbuilt/getContext/-/call"}
				case "heartbeat-ttl":
					kind = "refusal"
				}
				if !reflect.DeepEqual(requests, want) {
					failf("%s made requests %v, want %v", c.ID, requests, want)
				} else {
					t.Logf("proposed %s %s", kind, c.ID)
				}
			}
			if err := checkAsdesiredCall(requests, "", 0); err != nil || ((c.ID == "heartbeat-ttl" || c.ID == "comments-list") && len(requests) != 0) {
				failf("%s reached the server: %v", c.ID, requests)
			}
		} else {
			if m.proposed {
				wantStatus := 200
				if c.ID == "dep-remove" && len(c.Verify) == 0 {
					// Replaying the removal returns resource-not-found.
					wantStatus = 404
				}
				if status != wantStatus {
					failf("%s returned HTTP %d, want %d", m.expectedOp, status, wantStatus)
				}
				if observed != proposedSourceSHA256 {
					failf("wrong or missing proposed digest for %s: got %q, want %s", m.expectedOp, observed, proposedSourceSHA256)
				} else {
					t.Logf("proposed verified %s %s %s", observed, c.ID, m.expectedOp)
				}
			}
			// record compares the full decoded RC6 envelope with the native
			// call, excluding only the separately checked per-invocation key.
			if err := m.calls.record(c.ID, body, provenance); err != nil {
				failf("%v", err)
			} else if live {
				if err := checkReflectedOutput(sr, reply, c.ID == "dep-remove" && len(c.Verify) == 0); err != nil {
					failf("%v", err)
				}
			} else if m.proposed {
				checkProposedArguments(t, c, m.calls.byCase[c.ID])
			}
			if err := checkMatrixRequests(requests, m.expectedOp, 1, live); err != nil {
				failf("%v; wire: %v", err, requests)
			}
		}
	}
	t.Logf("bd %s\nserved (%d requests: %s): %s", strings.Join(c.Args, " "), len(requests), strings.Join(requests, ", "), sr)
	if checkStore {
		after, err := frontDoorStoreStateOf(store)
		if err != nil {
			t.Fatal(err)
		}
		if d := frontDoorStoreDiff(before, after); d != "" {
			failf("the served run wrote the server's store: %s", d)
		}
		if d := frontDoorSnapshotDiff(beforeLocal, frontDoorLocalSnapshot(served.dir)); checkLocal && len(d) > 0 {
			failf("the served run wrote the workspace's .beads: %v", d)
		}
	}

	switch c.Class {
	case classWorks:
		lr := run(twin, c.Args)
		if live {
			// Native behavior is asserted by the current subtest. Here the
			// declared generic operation must return its exact value, even for
			// wrappers like restore (which refuses after a successful show).
			if lr.code != c.wantExit() {
				failf("embedded exit %d, want %d", lr.code, c.wantExit())
			}
		} else {
			if m.asdesired != "" && c.ID == "restore" && !strings.Contains(frontDoorRefusalText(sr), "not compacted") {
				failf("expected not compacted: %s", sr)
			}
			if m.asdesired != "" && c.ID == "comments-list" {
				if !strings.Contains(sr.stderr, "bd comments <issue-id>") || sr.stderr != lr.stderr {
					failf("missing or different usage hint: served %q, embedded %q", sr.stderr, lr.stderr)
				}
			}
			if sr.code != c.wantExit() || lr.code != c.wantExit() {
				failf("exit: served %d, embedded %d, want %d on both\nserved: %s\nembedded: %s", sr.code, lr.code, c.wantExit(), sr, lr)
				return fails
			}
			if c.ExpectStdout != "" && !regexp.MustCompile(c.ExpectStdout).MatchString(sr.stdout) {
				failf("served stdout does not match expect_stdout %q: %s", c.ExpectStdout, sr)
			}
			if d := frontDoorCompare(c, sr.stdout, lr.stdout); d != "" {
				failf("output parity with the embedded twin (%s): %s", c.compareMode(), d)
			}
		}
		if m.asdesired != "" && c.ID == "gate-create" {
			var created struct{ ID string }
			var decodeErr error
			if live {
				var gate struct{ ID struct{ ID string } }
				decodeErr = json.Unmarshal([]byte(sr.stdout), &gate)
				created.ID = gate.ID.ID
			} else {
				decodeErr = json.Unmarshal([]byte(sr.stdout), &created)
			}
			deps, err := store.GetDependencies(t.Context(), c.Args[3])
			if decodeErr != nil || created.ID == "" || err != nil || len(deps) != 1 || deps[0].ID != created.ID || deps[0].IssueType != "gate" {
				failf("created gate did not block %s: %v", c.Args[3], err)
			}
			// Gate IDs are independently minted. Compare the target after
			// replacing only the ID each side actually printed.
			left := created
			var right struct{ ID string }
			if json.Unmarshal([]byte(lr.stdout), &right) != nil || left.ID == "" || right.ID == "" {
				return append(fails, "gate IDs missing")
			}
			a, b := run(served, c.Verify[0]), run(twin, c.Verify[0])
			if a.code != 0 || b.code != 0 || !strings.Contains(a.stdout, left.ID) || !strings.Contains(b.stdout, right.ID) || frontDoorCompare(frontDoorCase{Compare: "json"}, strings.ReplaceAll(a.stdout, left.ID, "GATE"), strings.ReplaceAll(b.stdout, right.ID, "GATE")) != "" {
				failf("gate target verification mismatch: %s %s", a, b)
			}
			return fails
		}
		for _, args := range c.Verify {
			vs, vl := run(served, args), run(twin, args)
			// A successful forget is verified by a missing recall. Check its
			// exact JSON on both sides, not just matching nonzero exit codes.
			missing := m.asdesired != "" && m.expectedOp == "memory/forget"
			want := 0
			if missing || (m.asdesired != "" && (c.ID == "delete" || c.ID == "mol-burn")) {
				want = 1
			}
			if vs.code != vl.code || (m.asdesired != "" && vs.code != want) {
				failf("verify %q: exit served %d, embedded %d\nserved: %s\nembedded: %s", args, vs.code, vl.code, vs, vl)
				continue
			}
			if missing {
				var recalled struct {
					Key   string
					Found *bool
					Value string
				}
				if json.Unmarshal([]byte(vs.stdout), &recalled) != nil || recalled.Key != c.Args[1] || recalled.Found == nil || *recalled.Found || recalled.Value != "" {
					failf("verify missing memory: %s", vs)
				}
			}
			if m.asdesired != "" && m.expectedOp == "ops/config/unset" {
				var entry struct {
					Key   string
					Value *string
				}
				if json.Unmarshal([]byte(vs.stdout), &entry) != nil || entry.Key != c.Args[2] || entry.Value == nil || *entry.Value != "" {
					failf("verify unset setting: %s", vs)
				}
				stored, err := store.GetAllConfig(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if _, present := stored[c.Args[2]]; present {
					failf("unset left a database row for %s", c.Args[2])
				}
			}
			if m.asdesired != "" && m.expectedOp == "issue/heartbeat" {
				for _, side := range []frontDoorResult{vs, vl} {
					var issues []struct {
						ID, Status, Assignee string
						Heartbeat            time.Time `json:"heartbeat_at"`
						Expires              time.Time `json:"lease_expires_at"`
					}
					if json.Unmarshal([]byte(side.stdout), &issues) != nil || len(issues) != 1 || issues[0].ID != c.Args[1] ||
						issues[0].Status != "in_progress" || issues[0].Assignee != "worker" || issues[0].Heartbeat.IsZero() ||
						!issues[0].Expires.After(issues[0].Heartbeat) {
						failf("verify heartbeat lease: %s", side)
					}
				}
			}
			if vl.code == 0 || missing {
				if d := frontDoorCompareJSON(vs.stdout, vl.stdout, c.IgnoreFields); d != "" {
					failf("verify %q diverged after the write: %s", args, d)
				}
			}
		}
	case classRefuses:
		if sr.code != *c.Exit {
			failf("served exit %d, want %d (refuses): %s", sr.code, *c.Exit, sr)
		}
		if !regexp.MustCompile(c.Words).MatchString(frontDoorRefusalText(sr)) {
			failf("the served refusal does not match words %q: %s", c.Words, sr)
		}
		if c.Code != "" && !frontDoorHasCode(sr, c.Code) {
			failf("the served refusal carries no JSON code %q: %s", c.Code, sr)
		}
	case classServedOnly:
		if sr.code != c.wantExit() {
			failf("served exit %d, want %d (served-only): %s", sr.code, c.wantExit(), sr)
		}
		if !regexp.MustCompile(c.ExpectStdout).MatchString(sr.stdout) {
			failf("served stdout does not match expect_stdout %q: %s", c.ExpectStdout, sr)
		}
	case classPendingRuling:
		o := c.Observed
		if o.Listens {
			if !listened {
				failf("observed listens, but bd printed no listening line within %s: %s", frontDoorListenTimeout, sr)
			}
		} else if sr.code != *o.Exit {
			failf("served exit %d, observed %d: %s", sr.code, *o.Exit, sr)
		}
		for _, chk := range []struct{ name, re, text string }{{"stdout", o.Stdout, sr.stdout}, {"stderr", o.Stderr, sr.stderr}} {
			if chk.re != "" && !regexp.MustCompile(chk.re).MatchString(chk.text) {
				failf("served %s no longer matches the observed %q: %s", chk.name, chk.re, sr)
			}
		}
		if o.StdoutAbsent != "" && regexp.MustCompile(o.StdoutAbsent).MatchString(sr.stdout) {
			failf("served stdout now matches stdout_absent %q: %s", o.StdoutAbsent, sr)
		}
	}
	if (c.Class == classRefuses || c.Class == classPendingRuling || c.Class == classServedOnly) && !c.SkipEmbedded {
		if lr := run(oracle, c.Args); lr.code != c.wantEmbeddedExit() {
			failf("MATRIX BUG: the embedded oracle exited %d, want %d (embedded_exit), so the argv itself may be broken: %s", lr.code, c.wantEmbeddedExit(), lr)
		}
	}
	return fails
}

var (
	frontDoorListening    = regexp.MustCompile(`^bd serve: listening on http://`)
	frontDoorListeningAny = regexp.MustCompile(`(?m)^bd serve: listening on http://`)
)

// runListening starts bd, waits for its listening line, then stops it with
// an interrupt (a kill if it does not exit).
func (m *frontDoorMatrix) runListening(t *testing.T, sd *frontDoorSide, c frontDoorCase) (frontDoorResult, bool) {
	t.Helper()
	cmd := exec.Command(m.bin, frontDoorExpand(sd, c.Args)...)
	cmd.Dir = sd.dir
	cmd.Env = frontDoorEnv(sd, frontDoorExpand(sd, c.Env))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var errb strings.Builder
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var outb strings.Builder
	lines := make(chan string, 64)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			mu.Lock()
			outb.WriteString(sc.Text() + "\n")
			mu.Unlock()
			select {
			case lines <- sc.Text():
			default:
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	listened := false
	deadline := time.After(frontDoorListenTimeout)
wait:
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				break wait
			}
			if frontDoorListening.MatchString(l) {
				listened = true
				break wait
			}
		case <-deadline:
			break wait
		}
	}
	_ = cmd.Process.Signal(os.Interrupt)
	stopped := make(chan struct{})
	go func() {
		select {
		case <-stopped:
		case <-time.After(frontDoorStopTimeout):
			_ = cmd.Process.Kill()
		}
	}()
	<-readDone
	_ = cmd.Wait()
	close(stopped)
	mu.Lock()
	defer mu.Unlock()
	// A listening line the channel dropped (its buffer full) is still in outb.
	listened = listened || frontDoorListeningAny.MatchString(outb.String())
	return frontDoorResult{stdout: outb.String(), stderr: errb.String(), code: cmd.ProcessState.ExitCode()}, listened
}

// frontDoorJSONObjects decodes every JSON object that starts a line of s.
func frontDoorJSONObjects(s string) []map[string]any {
	var out []map[string]any
	for i := 0; i < len(s); i++ {
		if s[i] != '{' || (i > 0 && s[i-1] != '\n') {
			continue
		}
		var m map[string]any
		if err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&m); err == nil {
			out = append(out, m)
		}
	}
	return out
}

// frontDoorRefusalText is what words match: both streams, plus every string
// member of each JSON object either stream carries, decoded, so a --json
// refusal matches the same words as its text form (escaped quotes would
// otherwise break them).
func frontDoorRefusalText(r frontDoorResult) string {
	var b strings.Builder
	b.WriteString(r.stderr + "\n" + r.stdout)
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			b.WriteString("\n" + x)
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(x[k])
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	for _, s := range []string{r.stderr, r.stdout} {
		for _, m := range frontDoorJSONObjects(s) {
			walk(m)
		}
	}
	return b.String()
}

func frontDoorHasCode(r frontDoorResult, code string) bool {
	for _, s := range []string{r.stderr, r.stdout} {
		for _, m := range frontDoorJSONObjects(s) {
			if m["code"] == code {
				return true
			}
		}
	}
	return false
}

// frontDoorClock is a timestamp's optional time of day. It is optional
// because text renderings print bare dates ("Created: 2026-11-09"), and the
// sides are seeded seconds apart, possibly across midnight.
const frontDoorClock = `([T ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:?\d{2})?)?`

var (
	// frontDoorVolatileKey is a value each store keeps for itself: dropped.
	frontDoorVolatileKey = regexp.MustCompile(`^(revision|row_version|expected_revision|current_revision)$`)
	// frontDoorStampKey is a time bd stamps when it writes (created_at,
	// closed_at, ...). Its value is scrubbed like any string's, so when each
	// side wrote does not count, but whether the stamp is set, or zeroed,
	// does. A null counts as not set.
	frontDoorStampKey      = regexp.MustCompile(`(^|_)at$`)
	frontDoorTimestamp     = regexp.MustCompile(`\d{4}-\d{2}-\d{2}` + frontDoorClock)
	frontDoorZeroTimestamp = regexp.MustCompile(`0001-01-01` + frontDoorClock)
)

// frontDoorDeadlineKeys are the times a user sets (bd defer --until, bd
// update --due): compared as they are, never scrubbed, so a case that sets one
// gives an absolute date (a relative one resolves seconds apart on the sides).
var frontDoorDeadlineKeys = map[string]bool{"defer_until": true, "due_at": true}

// frontDoorScrubTimes replaces each timestamp in s with <ts>, or with
// <zero-ts> for the zero time a shallow row carries instead of a real stamp.
func frontDoorScrubTimes(s string) string {
	return frontDoorTimestamp.ReplaceAllString(frontDoorZeroTimestamp.ReplaceAllString(s, "<zero-ts>"), "<ts>")
}

// frontDoorCompareErr falsifies the works comparator: parity must see a
// deadline's value and a zeroed or missing stamp, and must not see when each
// side ran. Every part runs it before the engine gate, as it does
// frontDoorPartsDeclaredErr, so it holds in every lane without a top-level
// test of its own (which would spend one of http_served_test's
// unmeasured-test allowances).
func frontDoorCompareErr() error {
	for _, p := range []struct {
		compare, served, embedded string
		equal                     bool
	}{
		{"json", `{"defer_until":"2099-01-01T00:00:00Z"}`, `{"defer_until":"2099-02-01T00:00:00Z"}`, false},
		{"json", `{"due_at":"2099-01-01T00:00:00Z"}`, `{"due_at":"2099-01-01"}`, false},
		{"json", `{"created_at":"0001-01-01T00:00:00Z"}`, `{"created_at":"2026-11-09T04:20:13Z"}`, false},
		{"json", `{"closed_at":"2026-11-09T04:20:13Z"}`, `{"closed_at":null}`, false},
		{"lines", `{"reason":"since 0001-01-01T00:00:00Z"}`, `{"reason":"since 2026-11-09T04:20:13Z"}`, false},
		{"text", "Created: 0001-01-01", "Created: 2026-11-09", false},
		{"json", `[{"created_at":"2026-11-09T04:20:13Z","started_at":null,"revision":7,"note":"by 2026-11-09"}]`,
			`[{"created_at":"2026-11-10T00:00:00.5-08:00","revision":9,"note":"by 2026-11-10"}]`, true},
		{"text", "Created: 2026-11-09 23:59", "Created: 2026-11-10 00:00", true},
	} {
		if equal := frontDoorCompare(frontDoorCase{Compare: p.compare}, p.served, p.embedded) == ""; equal != p.equal {
			return fmt.Errorf("the works comparator (compare: %s) finds served %s and embedded %s equal=%v, want %v: frontDoorNormalize and frontDoorScrubTimes must hide when each side ran, but not a deadline or a zeroed or missing stamp", p.compare, p.served, p.embedded, equal, p.equal)
		}
	}
	return nil
}

// frontDoorCompare is a works case's output parity under its compare mode;
// "" when the outputs agree.
func frontDoorCompare(c frontDoorCase, served, local string) string {
	switch c.compareMode() {
	case "exit":
		return ""
	case "text":
		a := strings.TrimSpace(frontDoorScrubTimes(served))
		b := strings.TrimSpace(frontDoorScrubTimes(local))
		if a != b {
			return fmt.Sprintf("text differs\nserved:\n%s\nembedded:\n%s", frontDoorClip(a, 2500), frontDoorClip(b, 2500))
		}
		return ""
	case "lines":
		drop := frontDoorDrop(c.IgnoreFields)
		norm := func(s string) ([]string, error) {
			var out []string
			for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
				if strings.TrimSpace(l) == "" {
					continue
				}
				var v any
				if err := json.Unmarshal([]byte(l), &v); err != nil {
					return nil, err
				}
				raw, err := json.Marshal(frontDoorNormalize(v, drop))
				if err != nil {
					return nil, err
				}
				out = append(out, string(raw))
			}
			sort.Strings(out)
			return out, nil
		}
		a, ea := norm(served)
		b, eb := norm(local)
		if ea != nil || eb != nil {
			return fmt.Sprintf("lines are not JSON: served err=%v, embedded err=%v", ea, eb)
		}
		if !reflect.DeepEqual(a, b) {
			return fmt.Sprintf("lines differ: served %d, embedded %d\nserved:\n%s\nembedded:\n%s", len(a), len(b),
				frontDoorClip(strings.Join(a, "\n"), 2500), frontDoorClip(strings.Join(b, "\n"), 2500))
		}
		return ""
	default:
		return frontDoorCompareJSON(served, local, c.IgnoreFields)
	}
}

func frontDoorDrop(fields []string) map[string]bool {
	drop := map[string]bool{}
	for _, k := range fields {
		drop[k] = true
	}
	return drop
}

// frontDoorCompareJSON, frontDoorNormalize and frontDoorFirstDiff follow
// backend/http/corpus's compareJSON/normalize/firstDiff (corpus_test.go),
// unordered, with string timestamps scrubbed (frontDoorScrubTimes) and
// deadlines compared as they are.
func frontDoorCompareJSON(served, local string, ignore []string) string {
	var a, b any
	ea := json.Unmarshal([]byte(strings.TrimSpace(served)), &a)
	eb := json.Unmarshal([]byte(strings.TrimSpace(local)), &b)
	if ea != nil || eb != nil {
		return fmt.Sprintf("not JSON: served err=%v, embedded err=%v\nserved:\n%s\nembedded:\n%s", ea, eb, frontDoorClip(served, 1500), frontDoorClip(local, 1500))
	}
	drop := frontDoorDrop(ignore)
	a, b = frontDoorNormalize(a, drop), frontDoorNormalize(b, drop)
	if path, x, y, same := frontDoorFirstDiff("$", a, b); !same {
		rx, _ := json.Marshal(x)
		ry, _ := json.Marshal(y)
		return fmt.Sprintf("first difference at %s: served=%s embedded=%s", path, frontDoorClip(string(rx), 600), frontDoorClip(string(ry), 600))
	}
	return ""
}

func frontDoorNormalize(v any, drop map[string]bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			switch {
			case drop[k] || frontDoorVolatileKey.MatchString(k):
			case frontDoorDeadlineKeys[k]:
				out[k] = val
			case val == nil && frontDoorStampKey.MatchString(k):
			default:
				out[k] = frontDoorNormalize(val, drop)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		keys := make([]string, len(x))
		for i, e := range x {
			out[i] = frontDoorNormalize(e, drop)
			raw, _ := json.Marshal(out[i])
			keys[i] = string(raw)
		}
		idx := make([]int, len(x))
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(i, j int) bool { return keys[idx[i]] < keys[idx[j]] })
		sorted := make([]any, len(x))
		for i, j := range idx {
			sorted[i] = out[j]
		}
		return sorted
	case string:
		return frontDoorScrubTimes(x)
	default:
		return v
	}
}

func frontDoorFirstDiff(path string, a, b any) (string, any, any, bool) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return path, a, b, false
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			xv, xok := x[k]
			yv, yok := y[k]
			if !xok || !yok {
				return path + "." + k, xv, yv, false
			}
			if p, l, r, same := frontDoorFirstDiff(path+"."+k, xv, yv); !same {
				return p, l, r, false
			}
		}
		return "", nil, nil, true
	case []any:
		y, ok := b.([]any)
		if !ok {
			return path, a, b, false
		}
		if len(x) != len(y) {
			return path + ".length", len(x), len(y), false
		}
		for i := range x {
			if p, l, r, same := frontDoorFirstDiff(fmt.Sprintf("%s[%d]", path, i), x[i], y[i]); !same {
				return p, l, r, false
			}
		}
		return "", nil, nil, true
	default:
		if reflect.DeepEqual(a, b) {
			return "", nil, nil, true
		}
		return path, a, b, false
	}
}

// reflectedValue compares the stable fields of generic results. Objects can
// also contain generated IDs, timestamps and other fields. Arrays must match
// in length and order, including empty results.
func reflectedValue(got, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		m, ok := got.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range w {
			if g, present := m[k]; !present || !reflectedValue(g, v) {
				return false
			}
		}
	case []any:
		a, ok := got.([]any)
		if !ok || len(a) != len(w) {
			return false
		}
		for i, v := range w {
			if !reflectedValue(a[i], v) {
				return false
			}
		}
	default:
		return reflect.DeepEqual(got, w)
	}
	return true
}

// TestE2E_ReflectedProposedCRUD drives the live client through discovery for
// each invocation. Use declared command and flag names, and check storage
// independently of both the renderer and the service's response.
func TestE2E_ReflectedProposedCRUD(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Setenv(e2eProtocolEnv, "bdp")
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "1")
	t.Setenv("BD_EXPERIMENTAL_ASDESIRED", "")
	bin := buildBD(t)
	addr, store, counter := startFrontDoorServer(t)
	side := newFrontDoorSide(t, "reflected")
	ctx := t.Context()
	if err := frontDoorPrepare(ctx, bin, loadConnectFrontDoor(t), side, frontDoorConnectArgs(addr), false, false); err != nil {
		t.Fatal(err)
	}
	const id = "e2e-reflected"
	const title = "Live projection"
	const prefix = "/v-bdp/sys/packages/"
	const suffix = "/-/call"
	const reflectRequest = "POST " + prefix + "stdlib/reflect" + suffix
	calls := newFrontDoorCalls()
	// Inspect the joined public command inventory. Raw reflection includes
	// unmounted declarations and doesn't expand aliases into CLI paths.
	inventory, err := frontDoorExec(ctx, bin, side, "", []string{"BD_EXPERIMENTAL_PROPOSED=1"}, "reflect", "--commands")
	if err != nil || inventory.code != 0 {
		t.Fatalf("enumerate reflected commands: %v, %s", err, inventory)
	}
	advertised := map[string]string{}
	for line := range strings.SplitSeq(inventory.stdout, "\n") {
		if !strings.HasPrefix(line, "projected ") {
			continue
		}
		path, op, ok := strings.Cut(strings.TrimPrefix(line, "projected "), " -> ")
		path = strings.TrimSpace(path)
		if !ok || op == "" || advertised[path] != "" {
			t.Fatalf("invalid or duplicate command binding: %q", line)
		}
		advertised[path] = op
	}
	executed := map[string]bool{}
	verified := map[string]bool{}
	invoke := func(op, expected, result string, exit, status int, argv ...string) string {
		t.Helper()
		counter.reset()
		counter.mu.Lock()
		counter.capturePath = prefix + op + suffix
		counter.mu.Unlock()
		r, err := frontDoorExec(ctx, bin, side, "", []string{"BD_EXPERIMENTAL_PROPOSED=1"}, append([]string{"reflected", "--json"}, argv...)...)
		if err != nil {
			t.Fatal(err)
		}
		counter.mu.Lock()
		defer counter.mu.Unlock()
		if r.code != exit || !json.Valid([]byte(r.stdout)) {
			t.Fatalf("%s: %s, requests %v", op, r, counter.wire)
		}
		if counter.callStatus != status || counter.proposedSHA256 != proposedSourceSHA256 {
			t.Fatalf("%s: expected pinned proposed call, got %d %q via %v", op, counter.callStatus, counter.proposedSHA256, counter.wire)
		}
		var observed []string
		discovered := false
		for _, req := range counter.wire {
			if req == reflectRequest && !discovered {
				discovered = true
				continue
			}
			if req == "POST "+counter.capturePath && !discovered {
				t.Fatal("data call before reflection")
			}
			observed = append(observed, req)
		}
		if err := checkAsdesiredCall(observed, op, 1); err != nil || !discovered {
			t.Fatalf("%s discovery: %v via %v", op, err, counter.wire)
		}
		key := op + " " + expected
		if err := calls.record(key, counter.callBody, counter.provenance); err != nil {
			t.Fatal(err)
		}
		// Safe reads omit provenance. Every potentially mutating call
		// carries the user in the envelope, including a rejected write.
		provenance := calls.byCase[key].envelope["provenance"]
		switch op {
		case "ops/config/get", "ops/config/list", "ops/ping", "memory/prime", "memory/recall", "memory/memories",
			"stdlib/show", "stdlib/list", "stdlib/query", "stdlib/count", "stdlib/search", "stdlib/types",
			"stdlib/comments", "stdlib/children", "stdlib/export", "stdlib/label/list", "stdlib/label/listAll",
			"issue/blocked", "issue/status", "issue/state", "issue/dep/list", "issue/dep/tree", "issue/dep/cycles",
			"issue/gate/list", "issue/mol/progress":
			if provenance != nil {
				t.Fatalf("%s: unexpected caller provenance %s", op, provenance)
			}
		default:
			var actor struct {
				Principals []struct{ ID, DisplayName string }
			}
			if json.Unmarshal(provenance, &actor) != nil || len(actor.Principals) != 1 ||
				actor.Principals[0].ID != "urn:beads:actor:worker" || actor.Principals[0].DisplayName != "worker" {
				t.Fatalf("%s: wrong caller provenance: %s", op, provenance)
			}
		}
		var want, got map[string]any
		if json.Unmarshal([]byte(expected), &want) != nil || json.Unmarshal(calls.byCase[key].envelope["arguments"], &got) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got arguments %v, want %s", op, got, expected)
		}
		var actual, fixture any
		if json.Unmarshal([]byte(r.stdout), &actual) != nil || json.Unmarshal([]byte(result), &fixture) != nil {
			t.Fatal("invalid JSON result or fixture for " + op)
		}
		matched := reflectedValue(actual, fixture)
		// Config defaults vary across stores. Require the exact seeded entry.
		if op == "ops/config/list" {
			entries, ok := actual.([]any)
			if !ok {
				t.Fatalf("expected a list of settings: %s", r.stdout)
			}
			for _, entry := range entries {
				if reflect.DeepEqual(entry, fixture) {
					matched = true
					break
				}
			}
		}
		if !matched {
			t.Fatalf("%s: wanted %s in %s", op, result, r.stdout)
		}
		if exit == 0 {
			// Match the longest command prefix so "comments add" cannot
			// accidentally qualify its independently runnable parent.
			path := ""
			for i := 1; i <= len(argv); i++ {
				if candidate := "bd " + strings.Join(argv[:i], " "); advertised[candidate] != "" {
					path = candidate
				}
			}
			if advertised[path] != op {
				t.Fatalf("argv %q called %s, advertised binding %q", argv, op, advertised[path])
			}
			executed[path] = true
			verified[op] = true
			t.Logf("live reflected verified %s %s", counter.proposedSHA256, op)
		} else {
			t.Logf("live reflected refused %s %s", counter.proposedSHA256, op)
		}
		return r.stdout
	}
	run := func(op, expected, result string, argv ...string) string {
		t.Helper()
		return invoke(op, expected, result, 0, 200, argv...)
	}
	snapshot := func() frontDoorStoreState {
		t.Helper()
		state, err := frontDoorStoreStateOf(store)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	unchanged := func(before frontDoorStoreState) {
		t.Helper()
		if diff := frontDoorStoreDiff(before, snapshot()); diff != "" {
			t.Fatal(diff)
		}
	}
	refused := func(op, expected, code string, exit, status int, argv ...string) {
		t.Helper()
		before := snapshot()
		local := frontDoorLocalSnapshot(side.dir)
		invoke(op, expected, fmt.Sprintf(`{"kind":"fault","problem":{"code":%q,"status":%d}}`, code, status), exit, status, argv...)
		unchanged(before)
		if !reflect.DeepEqual(local, frontDoorLocalSnapshot(side.dir)) {
			t.Fatalf("%s: local state changed after refusal", op)
		}
	}
	refused("ops/config/set", `{"key":"demo.key","value":"x"}`, "capability-not-supported", 3, 405, "config", "set", "demo.key", "x")
	const entry = `{"key":"fd.set","value":"x"}`
	run("ops/config/set", entry, entry, "config", "set", "fd.set", "x")
	if value, err := store.GetConfig(ctx, "fd.set"); err != nil || value != "x" {
		t.Fatalf("config set: %q %v", value, err)
	}
	run("ops/config/get", `{"key":"fd.set"}`, entry, "config", "get", "fd.set")
	run("ops/config/list", `{}`, entry, "config", "list")
	run("ops/config/unset", `{"key":"fd.set"}`, `{"key":"fd.set","removed":true}`, "config", "unset", "fd.set")
	if config, err := store.GetAllConfig(ctx); err != nil {
		t.Fatal(err)
	} else if _, ok := config["fd.set"]; ok {
		t.Fatal("config unset left a value")
	}
	run("memory/remember", `{"text":"Review guide","key":"guide"}`, `{"id":{"id":"guide"},"body":{"body":"Review guide"},"metadata":{"replaced":false}}`, "remember", "Review guide", "--key", "guide")
	run("memory/memories", `{}`, `[{"ref":{"id":"guide"}}]`, "memories")
	run("memory/memories", `{"search":"guide"}`, `[{"ref":{"id":"guide"}}]`, "memories", "guide")
	run("memory/memories", `{"search":"absent"}`, `[]`, "memories", "absent")
	const memory = `{"key":{"id":"guide"}}`
	run("memory/recall", memory, `{"body":"Review guide"}`, "recall", "guide")
	run("memory/forget", memory, `{"cascaded":[],"dryRun":false}`, "forget", "guide")
	refused("memory/recall", memory, "resource-not-found", 4, 404, "recall", "guide")
	run("memory/prime", `{"memoriesOnly":true}`, `{"context":""}`, "prime", "--memoriesOnly")

	const item = `{"id":{"id":"e2e-reflected"},"type":"issue/task","body":{"title":"Live projection","status":"open","createdBy":"worker"}}`
	run("issue/create", `{"priority":2,"waitsForGate":"all-children","scope":null,"requestedId":{"kind":"exact","value":"e2e-reflected"},"title":"Live projection"}`, item, "create-issue", title, "--id", `{"kind":"exact","value":"e2e-reflected"}`)
	row, err := store.GetIssue(ctx, id)
	if err != nil || row.Title != title || row.CreatedBy != "worker" {
		t.Fatalf("create not persisted with actor: %v %v", row, err)
	}
	before := snapshot()
	const scope = `{"scope":null}`
	const items = "[" + item + "]"
	run("stdlib/show", `{"scope":null,"refs":[{"id":"e2e-reflected"}]}`, `{"found":[{"resource":`+item+`}]}`, "show", id)
	run("stdlib/show", `{"scope":null,"refs":[{"id":"e2e-reflected"}]}`, `{"found":[{"resource":`+item+`}]}`, "view", id)
	run("stdlib/list", `{"scope":null,"limit":10}`, items, "list", "--limit", "10")
	run("stdlib/export", scope, `[{"kind":"export-begin"},`+item+`,{"kind":"export-end"}]`, "export")
	run("stdlib/types", scope, `[{"type":"issue/issue"},{"type":"issue/bug"},{"type":"issue/chore"},{"type":"issue/decision"},{"type":"issue/epic"},{"type":"issue/event"},{"type":"issue/feature"},{"type":"issue/gate"},{"type":"issue/message"},{"type":"issue/milestone"},{"type":"issue/molecule"},{"type":"issue/spike"},{"type":"issue/story"},{"type":"issue/task"}]`, "types")
	run("stdlib/count", scope, `{"total":1}`, "count")
	run("stdlib/search", `{"limit":50,"scope":null,"text":"projection"}`, items, "search", "projection")
	run("stdlib/query", `{"limit":50,"scope":null,"q":"status=open"}`, items, "query", "status=open")
	run("stdlib/children", `{"scope":null,"parent":{"id":"e2e-reflected"}}`, `[]`, "children", id)
	run("issue/orphans", `{}`, items, "orphans")
	run("issue/ready", `{"limit":100,"sort":"priority"}`, items, "ready")
	run("issue/status", `{}`, `{"byStatus":{"open":1,"closed":0},"blocked":0}`, "status")
	run("issue/status", `{}`, `{"byStatus":{"open":1,"closed":0},"blocked":0}`, "stats")
	run("issue/gate/list", `{"limit":50}`, `[]`, "gate", "list")
	run("ops/ping", `{}`, `{"status":"ok"}`, "ping")
	run("stdlib/delete", `{"refs":[{"id":"e2e-reflected"}],"dryRun":true}`, `[{"ref":{"id":"e2e-reflected"},"status":"would-delete"}]`, "delete", id, "--dryRun=true")
	unchanged(before)

	run("issue/recomputeBlocked", `{}`, `{"corrected":0}`, "recompute-blocked")
	run("issue/reclaim", `{}`, `[]`, "reclaim")
	run("issue/purge", `{}`, `{"purged":0,"dependencies":0,"events":0}`, "purge")
	// --readonly must stop after discovery, before any data operation.
	local := frontDoorLocalSnapshot(side.dir)
	counter.reset()
	readOnly, err := frontDoorExec(ctx, bin, side, "", []string{"BD_EXPERIMENTAL_PROPOSED=1"}, "reflected", "--readonly", "delete", id, "--dryRun=false")
	counter.mu.Lock()
	wire := append([]string(nil), counter.wire...)
	counter.mu.Unlock()
	if err != nil || readOnly.code != 1 || !strings.Contains(readOnly.stderr, "read-only") || checkAsdesiredCall(wire, "stdlib/reflect", 1) != nil {
		t.Fatalf("read-only delete: %s %v, requests %v", readOnly, err, wire)
	}
	unchanged(before)
	if !reflect.DeepEqual(local, frontDoorLocalSnapshot(side.dir)) {
		t.Fatal("read-only delete changed local state")
	}

	run("issue/update", `{"refs":[{"id":"e2e-reflected"}],"priority":1}`, `[{"status":"updated","resource":{"body":{"priority":1}}}]`, "update-issue", id, "--priority", "1")
	row, err = store.GetIssue(ctx, id)
	if err != nil || row.Priority != 1 {
		t.Fatalf("update not persisted: %v %v", row, err)
	}
	run("issue/assign", `{"ref":{"id":"e2e-reflected"},"assignee":"alex"}`, `{"body":{"assignee":"alex"}}`, "assign", id, "alex")
	row, err = store.GetIssue(ctx, id)
	if err != nil || row.Assignee != "alex" {
		t.Fatalf("assignment not persisted: %v %v", row, err)
	}
	run("issue/update", `{"refs":[{"id":"e2e-reflected"}],"ifAssignee":"alex","assignee":"worker","status":"in_progress","title":"Reassigned"}`, `[{"status":"updated","resource":{"body":{"assignee":"worker","status":"in_progress","title":"Reassigned"}}}]`, "update-issue", id, "--ifAssignee", "alex", "--assignee", "worker", "--status", "in_progress", "--title", "Reassigned")
	row, err = store.GetIssue(ctx, id)
	if err != nil || row.Assignee != "worker" || row.Status != types.StatusInProgress || row.Title != "Reassigned" {
		t.Fatalf("guarded update: %v %v", row, err)
	}
	const labels = `{"refs":[{"id":"e2e-reflected"}],"labels":["demo"]}`
	run("stdlib/label/add", labels, `[{"change":"added","label":"demo","target":{"id":"e2e-reflected"}}]`, "label", "add", id, "demo")
	if got, err := store.GetLabels(ctx, id); err != nil || !reflect.DeepEqual(got, []string{"demo"}) {
		t.Fatalf("add label: %v %v", got, err)
	}
	run("stdlib/label/list", `{"scope":null,"ref":{"id":"e2e-reflected"}}`, `["demo"]`, "label", "list", id)
	run("stdlib/label/listAll", scope, `[{"label":"demo","count":1}]`, "label", "list-all")
	run("stdlib/label/remove", labels, `[{"change":"removed","label":"demo","target":{"id":"e2e-reflected"}}]`, "label", "remove", id, "demo")
	if got, err := store.GetLabels(ctx, id); err != nil || len(got) != 0 {
		t.Fatalf("remove label: %v %v", got, err)
	}
	run("issue/close", `{"refs":[{"id":"e2e-reflected"}],"reason":"Complete"}`, `[{"body":{"status":"closed","closeReason":"Complete"}}]`, "close", id, "--reason", "Complete")
	row, err = store.GetIssue(ctx, id)
	if err != nil || row.Status != types.StatusClosed {
		t.Fatalf("close: %v %v", row, err)
	}
	run("issue/reopen", `{"refs":[{"id":"e2e-reflected"}],"reason":"More"}`, `[{"body":{"status":"open"}}]`, "reopen", id, "--reason", "More")
	row, err = store.GetIssue(ctx, id)
	if err != nil || row.Status != types.StatusOpen {
		t.Fatalf("reopen: %v %v", row, err)
	}
	run("stdlib/delete", `{"refs":[{"id":"e2e-reflected"}],"dryRun":false}`, `[{"ref":{"id":"e2e-reflected"},"status":"deleted"}]`, "delete", id, "--dryRun=false")
	if _, err = store.GetIssue(ctx, id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("delete not persisted: %v", err)
	}
	testReflectedDependencies(t, store, run)
	testReflectedMolecules(t, store, run)
	testReflectedGate(t, store, run)

	// A successful projection for each native route is necessary but does
	// not establish parity for every CLI spelling, variant or local command.
	native := map[string]bool{}
	for _, op := range proposedNativeCases() {
		if op != "" {
			native[op] = true
		}
	}
	for op := range native {
		if !verified[op] {
			t.Errorf("missing live reflected call to native operation %s", op)
		}
	}
	for path, op := range advertised {
		if !executed[path] {
			t.Errorf("no successful live invocation of %s (%s)", path, op)
		}
	}
	t.Logf("live reflected commands %s %d verified", proposedSourceSHA256, len(executed))
	t.Logf("live reflected coverage %s %d native operations, %d total operations", proposedSourceSHA256, len(native), len(verified))
}

type reflectedRun func(op, expected, result string, argv ...string) string

func testReflectedDependencies(t *testing.T, store *embeddeddolt.EmbeddedDoltStore, run reflectedRun) {
	t.Helper()
	ctx := t.Context()
	const id = "e2e-review"
	const other = "e2e-other"
	run("issue/create", `{"priority":2,"waitsForGate":"all-children","scope":null,"requestedId":{"kind":"exact","value":"e2e-review"},"title":"Review","ephemeral":true}`, `{"id":{"id":"e2e-review"},"storageClass":"ephemeral"}`, "create-issue", "Review", "--ephemeral", "--id", `{"kind":"exact","value":"e2e-review"}`)
	run("issue/promote", `{"ref":{"id":"e2e-review"}}`, `{"id":{"id":"e2e-review"},"storageClass":"durable"}`, "promote", id)
	if row, err := store.GetIssue(ctx, id); err != nil || row.Ephemeral {
		t.Fatalf("promote: %v %v", row, err)
	}
	run("issue/update", `{"refs":[{"id":"e2e-review"}],"claim":true}`, `[{"status":"updated","resource":{"body":{"assignee":"worker","status":"in_progress"}}}]`, "update-issue", id, "--claim")
	run("issue/heartbeat", `{"ref":{"id":"e2e-review"}}`, `{"id":{"id":"e2e-review"},"body":{"status":"in_progress","assignee":"worker"}}`, "heartbeat", id)
	run("issue/heartbeat", `{"ref":{"id":"e2e-review"}}`, `{"id":{"id":"e2e-review"},"body":{"status":"in_progress","assignee":"worker"}}`, "hb", id)
	if row, err := store.GetIssue(ctx, id); err != nil || row.HeartbeatAt == nil || row.LeaseExpiresAt == nil || !row.LeaseExpiresAt.After(*row.HeartbeatAt) {
		t.Fatalf("heartbeat: %v %v", row, err)
	}
	run("issue/setState", `{"ref":{"id":"e2e-review"},"assignment":"review=done"}`, `{"after":"done","dimension":"review","issue":{"id":"e2e-review"}}`, "set-state", id, "review=done")
	run("issue/state", `{"ref":{"id":"e2e-review"},"dimension":"review"}`, `"done"`, "state", id, "review")
	if labels, err := store.GetLabels(ctx, id); err != nil || !reflect.DeepEqual(labels, []string{"review:done"}) {
		t.Fatalf("state: %v %v", labels, err)
	}

	run("issue/create", `{"priority":2,"waitsForGate":"all-children","scope":null,"requestedId":{"kind":"exact","value":"e2e-other"},"title":"Other"}`, `{"id":{"id":"e2e-other"}}`, "create-issue", "Other", "--id", `{"kind":"exact","value":"e2e-other"}`)
	// The other issue is in progress and assigned. A filter dropped by
	// either the projection or the service would return both issues.
	const openTasks = `{"kind":"all","of":[
  {"kind":"cond","condition":{"kind":"compare","field":["storageClass"],"op":"eq","value":"durable"}},
  {"kind":"cond","condition":{"kind":"compare","field":["body","status"],"op":"eq","value":"open"}},
  {"kind":"cond","condition":{"kind":"compare","field":["type"],"op":"eq","value":"issue/task"}}]}`
	run("stdlib/count", `{"scope":null,"where":`+openTasks+`,"groupBy":["body","priority"]}`, `{"total":1,"groups":[{"key":2,"count":1}]}`,
		"count", "--where", openTasks, "--groupBy", "body", "--groupBy", "priority")
	const unassigned = `{"kind":"all","of":[
  {"kind":"cond","condition":{"kind":"compare","field":["body","status"],"op":"in","value":["open"]}},
  {"kind":"cond","condition":{"kind":"compare","field":["type"],"op":"eq","value":"issue/task"}},
  {"kind":"cond","condition":{"kind":"missing","field":["body","assignee"]}}]}`
	run("stdlib/list", `{"scope":null,"limit":3,"where":`+unassigned+`,"sort":[{"field":["id","id"],"direction":"asc"}]}`, `[{"id":{"id":"e2e-other"},"body":{"title":"Other","status":"open"}}]`,
		"list", "--limit", "3", "--sort", `{"field":["id","id"],"direction":"asc"}`, "--where", unassigned)
	const comment = `{"type":"stdlib/comment","body":{"target":{"id":"e2e-other"},"body":"Review now","author":"worker"}}`
	run("stdlib/comment", `{"target":{"id":"e2e-other"},"body":"Review now"}`, comment, "comment", other, "Review now")
	run("stdlib/comments", `{"scope":null,"ref":{"id":"e2e-other"}}`, "["+comment+"]", "comments", other)
	if comments, err := store.GetIssueComments(ctx, other); err != nil || len(comments) != 1 || comments[0].Text != "Review now" || comments[0].Author != "worker" {
		t.Fatalf("comments: %v %v", comments, err)
	}
	const typedEdge = `{"type":"blocks","source":{"id":"e2e-other"},"target":{"id":"e2e-review"}}`
	const edge = `{"source":{"id":"e2e-other"},"target":{"id":"e2e-review"}}`
	checkEdge := func(count int) {
		t.Helper()
		deps, err := store.GetDependencies(ctx, other)
		if err != nil || len(deps) != count || (count == 1 && deps[0].ID != id) {
			t.Fatalf("want %d dependencies: %v %v", count, deps, err)
		}
	}
	run("issue/dep/add", typedEdge, `{"type":"issue/Blocks","body":`+edge+`}`, "dep", "add", other, id)
	checkEdge(1)
	run("issue/dep/list", `{"direction":"down","refs":[{"id":"e2e-other"}]}`, `[{"body":{"related":{"id":{"id":"e2e-review"}}}}]`, "dep", "list", other)
	run("issue/dep/tree", `{"maxDepth":50,"ref":{"id":"e2e-other"}}`, `[{"issue":{"id":{"id":"e2e-other"}},"depth":0},{"issue":{"id":{"id":"e2e-review"}},"depth":1}]`, "dep", "tree", other)
	run("issue/dep/cycles", `{"limit":50}`, `[]`, "dep", "cycles")
	run("issue/blocked", `{}`, `[{"blockedBy":[{"id":"e2e-review"}],"issue":{"id":{"id":"e2e-other"}}}]`, "blocked")
	run("issue/dep/remove", edge, `{"cascaded":[],"dryRun":false}`, "dep", "remove", other, id)
	checkEdge(0)
	run("stdlib/link", typedEdge, edge, "link", other, id)
	checkEdge(1)
	run("issue/dep/remove", edge, `{"cascaded":[],"dryRun":false}`, "dep", "rm", other, id)
	checkEdge(0)
	run("stdlib/comment", `{"target":{"id":"e2e-other"},"body":"Follow up"}`,
		`{"type":"stdlib/comment","body":{"target":{"id":"e2e-other"},"body":"Follow up","author":"worker"}}`,
		"comments", "add", other, "Follow up")
	if comments, err := store.GetIssueComments(ctx, other); err != nil || len(comments) != 2 {
		t.Fatalf("comments add: %v %v", comments, err)
	}
}

func testReflectedMolecules(t *testing.T, store *embeddeddolt.EmbeddedDoltStore, run reflectedRun) {
	t.Helper()
	ctx := t.Context()
	const plan = `{"nodes":[{"key":"mol","type":"issue/molecule","body":{"id":"e2e-group","title":"Group"}},{"key":"task","type":"issue/task","body":{"id":"e2e-group.1","title":"Child"}}],"edges":[{"type":"issue/parent-child","source":"task","target":"mol"}]}`
	run("stdlib/createGraph", `{"plan":`+plan+`}`, `{"ids":{"mol":{"id":"e2e-group"},"task":{"id":"e2e-group.1"}}}`, "createGraph", "--plan", plan)
	if deps, err := store.GetDependencies(ctx, "e2e-group.1"); err != nil || len(deps) != 1 || deps[0].ID != "e2e-group" {
		t.Fatalf("graph: %v %v", deps, err)
	}
	run("issue/mol/progress", `{"ref":{"id":"e2e-group"}}`, `{"molecule":{"id":"e2e-group"},"total":1,"completed":0,"title":"Group"}`, "mol", "progress", "e2e-group")
	run("issue/close", `{"refs":[{"id":"e2e-group.1"}]}`, `[{"body":{"status":"closed"}}]`, "done", "e2e-group.1")
	run("issue/mol/squash", `{"ref":{"id":"e2e-group"}}`, `{"id":{"id":"e2e-group"},"body":{"status":"closed"}}`, "mol", "squash", "e2e-group")
	if row, err := store.GetIssue(ctx, "e2e-group"); err != nil || row.Status != types.StatusClosed {
		t.Fatalf("squash: %v %v", row, err)
	}
	run("issue/create", `{"priority":2,"waitsForGate":"all-children","scope":null,"title":"Mol","type":"issue/molecule","requestedId":{"kind":"exact","value":"e2e-mol"}}`, `{"type":"issue/molecule","id":{"id":"e2e-mol"}}`, "create-issue", "Mol", "--type", "issue/molecule", "--id", `{"kind":"exact","value":"e2e-mol"}`)
	run("issue/mol/burn", `{"refs":[{"id":"e2e-mol"}],"force":true}`, `[{"ref":{"id":"e2e-mol"},"status":"deleted","retired":[{"id":"e2e-mol"}]}]`, "mol", "burn", "e2e-mol", "--force")
	if _, err := store.GetIssue(ctx, "e2e-mol"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("burn: %v", err)
	}
}

func testReflectedGate(t *testing.T, store *embeddeddolt.EmbeddedDoltStore, run reflectedRun) {
	t.Helper()
	result := run("issue/gate/create", `{"blocks":{"id":"e2e-other"},"type":"human","title":"Approval"}`, `{"type":"issue/gate","body":{"awaitType":"human","title":"Approval"}}`, "gate", "create", "--blocks", "e2e-other", "--type", "human", "--title", "Approval")
	var gate struct{ ID struct{ ID string } }
	if json.Unmarshal([]byte(result), &gate) != nil || gate.ID.ID == "" {
		t.Fatal(result)
	}
	id := gate.ID.ID
	run("issue/gate/addWaiter", fmt.Sprintf(`{"gate":{"id":%q},"waiter":"alex"}`, id), fmt.Sprintf(`{"id":{"id":%q},"body":{"waiters":["alex"]}}`, id), "gate", "add-waiter", id, "alex")
	if row, err := store.GetIssue(t.Context(), id); err != nil || !reflect.DeepEqual(row.Waiters, []string{"alex"}) {
		t.Fatalf("gate waiter: %v %v", row, err)
	}
	const gateType = `{"kind":"compare","field":["type"],"op":"eq","value":"issue/gate"}`
	run("issue/update", fmt.Sprintf(`{"refs":[{"id":%q}],"status":"closed","precondition":[%s]}`, id, gateType),
		fmt.Sprintf(`[{"ref":{"id":%q},"status":"updated","resource":{"type":"issue/gate","body":{"status":"closed"}}}]`, id),
		"update-issue", id, "--precondition", gateType, "--status", "closed")
	if row, err := store.GetIssue(t.Context(), id); err != nil || row.Status != types.StatusClosed {
		t.Fatalf("gate closure: %v %v", row, err)
	}

}

// This is test input, not derived from a native call, response, server
// advertisement, or CLI implementation. Each row is one expected wire action.
// Only the parameters after "bd reflected --json" appear in the table.
// Use GIT_AUTHOR_EMAIL=matrix@example.invalid on both sides of the fixture.
const matrixOwner = "matrix@example.invalid"

type reflectedFrontDoorInput struct {
	Operation string
	Argv      []string
}

func reflectedFrontDoorInputs() map[string]reflectedFrontDoorInput {
	j := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return string(b)
	}
	type obj = map[string]any
	cond := func(c obj) obj { return obj{"kind": "cond", "condition": c} }
	cmp := func(field, op string, value any) obj {
		return cond(obj{"kind": "compare", "field": strings.Split(field, "."), "op": op, "value": value})
	}
	eq := func(field string, value any) obj { return cmp(field, "eq", value) }
	not := func(x obj) obj { return obj{"kind": "not", "expr": x} }
	missing := func(field string) obj { return cond(obj{"kind": "missing", "field": strings.Split(field, ".")}) }
	all := func(xs ...obj) string { return j(obj{"kind": "all", "of": xs}) }

	closed := eq("body.status", "closed")
	durable := eq("storageClass", "durable")
	openTask := eq("type", "issue/task")
	ephemeral := eq("storageClass", "ephemeral")
	template := eq("body.isTemplate", true)
	infra := cmp("type", "in", []string{"issue/agent", "issue/role", "issue/message"})
	ordinary := []obj{not(eq("body.pinned", true)), not(template), not(eq("type", "issue/gate")), not(infra), not(ephemeral)}
	defaultStatus := not(cmp("body.status", "in", []string{"closed", "pinned"}))
	listWhere := func(first obj, extra ...obj) string {
		terms := append([]obj{first}, ordinary...)
		return all(append(terms, extra...)...)
	}
	planNode := func(key, typ, id, title string) obj {
		return obj{"key": key, "type": typ, "body": obj{"id": id, "title": title, "owner": matrixOwner}}
	}
	graph := j(obj{
		"nodes": []obj{planNode("g", "issue/epic", "e2e-ngraph", "FD graph root"), planNode("g.1", "issue/task", "e2e-ngraph.1", "FD graph step")},
		"edges": []obj{{"type": "issue/parent-child", "source": "g.1", "target": "g"}},
	})
	owner := j(obj{"owner": matrixOwner})
	subgraph := j(obj{"include": []string{"/body/subgraph"}})
	in := func(op string, argv ...string) reflectedFrontDoorInput { return reflectedFrontDoorInput{op, argv} }
	config := func() reflectedFrontDoorInput { return in("ops/config/list", "config", "list") }
	prime := func() reflectedFrontDoorInput {
		return in("memory/prime", "prime", "--maxMemories", "0", "--maxMemoryChars", "0", "--mcp=false", "--memoriesOnly")
	}
	return map[string]reflectedFrontDoorInput{
		"ado-status":                config(),
		"assign":                    in("issue/assign", "assign", "e2e-tassign", "bob"),
		"blocked":                   in("issue/blocked", "blocked"),
		"children":                  in("stdlib/children", "children", "e2e-fdepic", "--where", all(ordinary...)),
		"close":                     in("issue/close", "close", "e2e-tclose", "--reason", "Closed"),
		"codex-hook-session-start":  prime(),
		"comment":                   in("stdlib/comment", "comment", "e2e-tcomment", "hello"),
		"comments":                  in("stdlib/comments", "comments", "e2e-fdalpha"),
		"comments-add":              in("stdlib/comment", "comment", "e2e-tcomments", "hello there"),
		"config-get":                in("ops/config/get", "config", "get", "issue_prefix"),
		"config-list":               config(),
		"config-set":                in("ops/config/set", "config", "set", "fd.set", "x"),
		"config-show":               config(),
		"config-unset":              in("ops/config/unset", "config", "unset", "fd.unset"),
		"count":                     in("stdlib/count", "count", "--where", j(durable)),
		"count-all":                 in("stdlib/count", "count"),
		"count-filtered":            in("stdlib/count", "count", "--where", all(durable, eq("body.status", "open"), openTask), "--groupBy", "body", "--groupBy", "priority"),
		"create":                    in("issue/create", "create-issue", "FD created", "--type", "issue/task", "--status", "open", "--id", j(obj{"kind": "exact", "value": "e2e-ncreate"}), "--properties", owner),
		"create-graph":              in("stdlib/createGraph", "createGraph", "--plan", graph),
		"create-parent":             in("issue/create", "create-issue", "FD child of the epic", "--type", "issue/task", "--status", "open", "--parent", "e2e-fdepic", "--properties", owner),
		"cursor-hook-session-start": prime(),
		"delete":                    in("stdlib/delete", "delete", "e2e-tdelete", "--dryRun=false"),
		"delete-dry-run":            in("stdlib/delete", "delete", "e2e-tdelprev", "--dryRun=true"),
		"dep-add":                   in("issue/dep/add", "dep", "add", "e2e-tdepadd", "e2e-fdbravo"),
		"dep-cycles":                in("issue/dep/cycles", "dep", "cycles", "--includeTracks=false", "--limit", "0"),
		"dep-list":                  in("issue/dep/list", "dep", "list", "e2e-fdblocked", "--direction", "down"),
		"dep-remove":                in("issue/dep/remove", "dep", "remove", "e2e-tdeprm", "e2e-fdbravo"),
		"dep-tree":                  in("issue/dep/tree", "dep", "tree", "e2e-fdblocked", "--direction", "down", "--maxDepth", "50"),
		"export":                    in("stdlib/export", "export", "--where", all(not(ephemeral), not(template), not(infra)), "--includeMemories=false"),
		"forget":                    in("memory/forget", "forget", "fdforget"),
		"gate-add-waiter":           in("issue/gate/addWaiter", "gate", "add-waiter", "e2e-tgate1", "fdwaiter"),
		"gate-check":                in("issue/gate/list", "gate", "list", "--limit", "100", "--where", all(not(closed), not(template))),
		"gate-create":               in("issue/gate/create", "gate", "create", "--blocks", "e2e-tgateblk", "--type", "human", "--title", "FD human gate"),
		"gate-discover":             in("issue/gate/list", "gate", "list", "--limit", "0", "--where", all(not(closed))),
		"gate-list":                 in("issue/gate/list", "gate", "list", "--limit", "50", "--where", all(not(closed))),
		"gate-resolve":              in("issue/update", "update-issue", "e2e-tgate2", "--precondition", j(eq("type", "issue/gate")["condition"]), "--status", "closed"),
		"gate-show":                 in("stdlib/show", "show", "e2e-fdgate"),
		"github-status":             config(),
		"gitlab-status":             config(),
		"heartbeat":                 in("issue/heartbeat", "heartbeat", "e2e-theartbeat"),
		"human-dismiss":             in("issue/close", "close", "e2e-thumand", "--reason", "Dismissed", "--force"),
		"label-add":                 in("stdlib/label/add", "label", "add", "e2e-tlabadd", "fd:added"),
		"label-list":                in("stdlib/label/list", "label", "list", "e2e-fdalpha"),
		"label-remove":              in("stdlib/label/remove", "label", "remove", "e2e-tlabrm", "fd:rm"),
		"link":                      in("stdlib/link", "link", "e2e-tlink1", "e2e-tlink2"),
		"list":                      in("stdlib/list", "list", "--limit", "0", "--where", listWhere(defaultStatus)),
		"list-filtered":             in("stdlib/list", "list", "--limit", "3", "--sort", j(obj{"field": []string{"id", "id"}, "direction": "asc"}), "--where", listWhere(cmp("body.status", "in", []string{"open"}), openTask, missing("body.assignee"))),
		"list-label-view":           in("stdlib/list", "list", "--limit", "0", "--where", listWhere(defaultStatus, cmp("id.id", "in", []string{"e2e-tclose"}))),
		"memories":                  in("stdlib/list", "list", "--limit", "0", "--where", j(eq("type", "memory/memory"))),
		"mol-burn":                  in("issue/mol/burn", "mol", "burn", "e2e-tburn", "--force"),
		"mol-current":               in("stdlib/show", "show", "e2e-fdmol", "--select", subgraph),
		"mol-distill":               in("stdlib/show", "show", "e2e-fdepic", "--select", subgraph),
		"mol-progress":              in("issue/mol/progress", "mol", "progress", "e2e-fdmol"),
		"mol-show":                  in("stdlib/show", "show", "e2e-fdmol", "--select", subgraph),
		"mol-squash":                in("issue/mol/squash", "mol", "squash", "e2e-tsquash"),
		"notion-status":             config(),
		"orphans":                   in("issue/orphans", "orphans", "--details=false"),
		"ping":                      in("ops/ping", "ping"),
		"prime":                     prime(),
		"promote":                   in("issue/promote", "promote", "e2e-tpromote"),
		"prune-dry-run":             in("stdlib/list", "list", "--limit", "0", "--where", all(durable, closed, missing("body.wispType"), cond(obj{"kind": "matches", "field": []string{"id", "id"}, "pattern": "*", "using": "glob"}))),
		"purge-dry-run":             in("issue/purge", "purge", "--force=false"),
		"query":                     in("stdlib/query", "query", "status=open", "--limit", "0"),
		"ready":                     in("issue/ready", "ready", "--limit", "0", "--sort", "priority"),
		"ready-mol":                 in("issue/ready", "ready", "--mol", "e2e-fdmol"),
		"recall":                    in("memory/recall", "recall", "fdmem"),
		"reclaim":                   in("issue/reclaim", "reclaim", "--olderThan", "PT600S"),
		"recompute-blocked":         in("issue/recomputeBlocked", "recompute-blocked"),
		"remember":                  in("memory/remember", "remember", "FD remembered", "--key", "fdremember"),
		"reopen":                    in("issue/reopen", "reopen", "e2e-treopen"),
		"restore":                   in("stdlib/show", "show", "e2e-trestore"),
		"search":                    in("stdlib/search", "search", "alpha", "--limit", "50"),
		"set-state":                 in("issue/setState", "set-state", "e2e-tstate", "mode=fast"),
		"set-state-reason":          in("issue/setState", "set-state", "e2e-tstate", "mode=slow", "--reason", "waiting for review"),
		"show":                      in("stdlib/show", "show", "e2e-fdalpha"),
		"show-text":                 in("stdlib/show", "show", "e2e-fdalpha"),
		"state":                     in("issue/state", "state", "e2e-fdalpha", "mode"),
		"state-list":                in("stdlib/label/list", "label", "list", "e2e-fdalpha"),
		"stats":                     in("issue/status", "status"),
		"status":                    in("issue/status", "status"),
		"statuses":                  config(),
		"todo-done":                 in("issue/close", "close", "e2e-ttodo", "--reason", "Completed", "--force"),
		"types":                     in("stdlib/types", "types"),
		"update":                    in("issue/update", "update-issue", "e2e-tupdate", "--priority", "1"),
		"update-claim":              in("issue/update", "update-issue", "e2e-tclaim", "--claim"),
		"where":                     config(),
	}
}

func checkMatrixRequests(wire []string, op string, want int, live bool) error {
	if !live {
		return checkAsdesiredCall(wire, op, want)
	}
	discovered := false
	var data []string
	for _, req := range wire {
		switch req {
		case "POST /v-bdp/sys/packages/stdlib/reflect/-/call":
			if discovered {
				return fmt.Errorf("duplicate discovery")
			}
			discovered = true
			continue
		case "POST /v-bdp/sys/packages/" + op + "/-/call":
			if !discovered {
				return fmt.Errorf("data call before discovery")
			}
		}
		data = append(data, req)
	}
	if !discovered && want != 0 {
		return fmt.Errorf("missing live discovery")
	}
	return checkAsdesiredCall(data, op, want)
}

// A generic success prints just Reply.outcome.value. The response is captured
// from the same request, without rebuilding it from the native renderer.
// Compare the full value, including nulls, nested arrays, order and numbers.
func checkReflectedOutput(sr frontDoorResult, raw []byte, removed bool) error {
	if removed {
		// Generic fault output is the complete outcome. Its problem is nested.
		var fault struct {
			Kind    string
			Problem struct {
				Code   string
				Status int
				Retry  string
			}
		}
		var response struct{ Outcome json.RawMessage }
		if sr.code != 4 || json.Unmarshal([]byte(sr.stdout), &fault) != nil || fault.Kind != "fault" ||
			fault.Problem.Code != "resource-not-found" || fault.Problem.Status != 404 || fault.Problem.Retry != "never" ||
			json.Unmarshal(raw, &response) != nil {
			return fmt.Errorf("expected resource-not-found on repeated removal")
		}
		return compareReflectedJSON(sr.stdout, response.Outcome)
	}
	var reply struct {
		Outcome struct {
			Kind  string
			Value json.RawMessage
		}
	}
	if sr.code != 0 || json.Unmarshal(raw, &reply) != nil || reply.Outcome.Kind != "success" || len(reply.Outcome.Value) == 0 || !json.Valid([]byte(sr.stdout)) {
		return fmt.Errorf("expected successful generic JSON, exit %d", sr.code)
	}
	return compareReflectedJSON(sr.stdout, reply.Outcome.Value)
}

func compareReflectedJSON(stdout string, value json.RawMessage) error {
	parse := func(s string) (any, error) {
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var v any
		err := dec.Decode(&v)
		return v, err
	}
	got, err := parse(stdout)
	if err != nil {
		return err
	}
	want, err := parse(string(value))
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("stdout differs from the complete live response value")
	}
	return nil
}

// Separate from TestE2E_ProposedFrontDoor. This test compares remote calls
// and persisted effects, not the native wrapper's formatting or local actions.
func TestE2E_ReflectedProposedFrontDoor(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "1")
	t.Setenv("BD_EXPERIMENTAL_ASDESIRED", "")
	testCatalogFrontDoorWithInputs(t, proposedNativeCases(), reflectedFrontDoorInputs())
}

// TestE2E_CoreWrites checks that all three CLI surfaces can read their writes
// against a Core-only store. A correct title alone could mask a fallback, so
// assert both the actual transport and the independently persisted state.
func TestE2E_CoreWrites(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Setenv(e2eProtocolEnv, "bdp")
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "")
	t.Setenv("BD_EXPERIMENTAL_ASDESIRED", "")
	bin := buildBD(t)
	addr, store, counter := startFrontDoorServer(t)
	const reflectPath = "/v-bdp/sys/packages/stdlib/reflect/-/call"
	capture := func(path string) {
		counter.reset()
		counter.mu.Lock()
		counter.capturePath = path
		counter.mu.Unlock()
	}
	for _, surface := range []string{"native", "reflected", "package"} {
		t.Run(surface, func(t *testing.T) {
			ctx := t.Context()
			side := newFrontDoorSide(t, surface)
			capture(reflectPath)
			if err := frontDoorPrepare(ctx, bin, loadConnectFrontDoor(t), side, e2eConnect(addr, "--json"), false, false); err != nil {
				t.Fatal(err)
			}
			counter.mu.Lock()
			catalog := counter.callReply
			counter.mu.Unlock()
			checkCoreOnlyCatalog(t, catalog)

			id := "e2e-" + surface
			run := func(name, verb string, args ...string) {
				t.Helper()
				if !t.Run(name, func(t *testing.T) {
					path := "/v-bdp/sys/packages/core/" + verb + "/-/call"
					capture(path)
					prefix := []string{verb, "--json"}
					switch surface {
					case "reflected":
						prefix = []string{"reflected", "--json", verb}
					case "package":
						prefix = []string{"package", "--json", "core", verb}
					}
					argv := append(prefix, args...)
					r, err := frontDoorExec(ctx, bin, side, "", []string{"BD_EXPERIMENTAL_CORE_WRITES=1"}, argv...)
					counter.mu.Lock()
					defer counter.mu.Unlock()
					if err != nil || r.timedOut || counter.proposedSHA256 != "" {
						t.Fatalf("%v: %s %v via %v, proposed digest %q", argv, r, err, counter.wire, counter.proposedSHA256)
					}
					want := "POST " + path
					if verb == "show" {
						want = "GET /v-bdp/" + id
					}
					var data []string
					for _, req := range counter.wire {
						switch req {
						case "POST " + reflectPath, "GET /v-bdp", "GET /v-bdp/", "GET /v-bdp/sys/capabilities",
							"GET /v-bdp/sys/packages/core/show", "GET /v-bdp/sys/packages/core/list":
							continue
						}
						data = append(data, req)
					}
					if name == "over-limit" {
						// Discovery is permitted, but a known invalid request must
						// never reach list or be silently clamped and retried.
						if r.code == 0 || !strings.Contains(r.stdout+r.stderr, "1000") || len(data) != 0 {
							t.Fatalf("expected local refusal at advertised limit 1000: %s via %v", r, counter.wire)
						}
						return
					}
					if r.code != 0 || !json.Valid([]byte(r.stdout)) || len(data) != 1 || data[0] != want {
						t.Fatalf("%v: want exactly %s, got %s via %v", argv, want, r, counter.wire)
					}
					if verb == "show" {
						checkCoreRead(t, id, []json.RawMessage{json.RawMessage(r.stdout)})
						return
					}
					var call struct{ Arguments map[string]json.RawMessage }
					if counter.callStatus != 200 || json.Unmarshal(counter.callBody, &call) != nil || call.Arguments == nil || call.Arguments["scope"] != nil {
						t.Fatalf("expected Core Call with addressed scope: HTTP %d, %s", counter.callStatus, counter.callBody)
					}
					if verb == "list" {
						var rows []json.RawMessage
						if string(call.Arguments["limit"]) != "100" || json.Unmarshal([]byte(r.stdout), &rows) != nil {
							t.Fatalf("want list array for limit 100, got %s on %s", r, counter.callBody)
						}
						checkCoreRead(t, id, rows)
					}
				}) {
					t.FailNow()
				}
			}
			check := func(title string) {
				t.Helper()
				row, err := store.GetIssue(ctx, id)
				if err != nil || row.Title != title {
					t.Fatalf("%s: want %s, got %+v, %v", id, title, row, err)
				}
			}
			if surface == "native" {
				run("create", "create", "Initial", "--id", id)
			} else {
				run("create", "create", "issue/task", "--requestedId", fmt.Sprintf(`{"kind":"exact","value":%q}`, id), "--body", `{"title":"Initial"}`)
			}
			check("Initial")
			if surface == "native" {
				run("update", "update", id, "--title", "Edited")
			} else {
				run("update", "update", id, "--body", `{"kind":"merge","value":{"title":"Edited"}}`)
			}
			check("Edited")
			run("show", "show", id)
			run("list", "list", "--limit", "100")
			run("over-limit", "list", "--limit", "1001")
			run("preview", "delete", id)
			check("Edited")
			if surface == "native" {
				run("delete", "delete", id, "--force")
			} else {
				run("delete", "delete", id, "--dryRun=false")
			}
			if _, err := store.GetIssue(ctx, id); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("delete %s: %v", id, err)
			}
		})
	}
	t.Run("stdlib", checkStdlibReads)
	t.Run("links", checkStdlibLinks)
}

func checkCoreOnlyCatalog(t *testing.T, reply []byte) {
	t.Helper()
	var catalog struct {
		Outcome struct {
			Value []struct {
				ID   struct{ ID string }
				Body struct {
					LimitsFor string
					Limits    struct{ MaxLimit int }
				}
			}
		}
	}
	if err := json.Unmarshal(reply, &catalog); err != nil {
		t.Fatalf("missing Core inventory on connect: %v", err)
	}
	var members []string
	for _, member := range catalog.Outcome.Value {
		name, ok := strings.CutPrefix(member.ID.ID, "sys/packages/core/")
		if !ok {
			t.Fatalf("unexpected installed operation %q", member.ID.ID)
		}
		if name == "list" && (member.Body.LimitsFor != "0.2.3" || member.Body.Limits.MaxLimit != 1000) {
			t.Fatalf("unexpected list limits: %+v", member.Body)
		}
		members = append(members, name)
	}
	sort.Strings(members)
	if !reflect.DeepEqual(members, []string{"create", "delete", "list", "show", "update"}) {
		t.Fatalf("expected the five Core operations, got %v", members)
	}
}

func checkCoreRead(t *testing.T, id string, rows []json.RawMessage) {
	t.Helper()
	hits := 0
	for _, raw := range rows {
		var row struct {
			ID   struct{ ID string }
			Body struct{ Title string }
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		if row.ID.ID == id {
			hits++
			if row.Body.Title != "Edited" {
				t.Fatalf("expected edited issue %s, got %s", id, raw)
			}
		}
	}
	if hits != 1 {
		t.Fatalf("expected one edited issue %s, got %d in %d rows", id, hits, len(rows))
	}
}

// Exercise the real binary, live discovery and a disposable Dolt store. A
// successful exit alone would also accept an empty or locally computed read.
func checkStdlibReads(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "1")
	bin := buildBD(t)
	addr, store, counter := startFrontDoorServer(t)
	ctx := t.Context()
	env := []string{"BD_EXPERIMENTAL_CORE_WRITES=1", "BD_EXPERIMENTAL_STDLIB_READS=1"}
	const id, title = "e2e-reads", "NeedleTest"
	setup := newFrontDoorSide(t, "seed")
	if err := frontDoorPrepare(ctx, bin, loadConnectFrontDoor(t), setup, e2eConnect(addr, "--json"), false, false); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ id, title, status string }{{id, title, "open"}, {"e2e-decoy", "Unrelated", "in_progress"}} {
		seed, err := frontDoorExec(ctx, bin, setup, "", env, "create", item.title, "--id", item.id, "--json")
		if err != nil || seed.code != 0 {
			t.Fatalf("seed %v %v", seed, err)
		}
		if item.status != "open" {
			changed, err := frontDoorExec(ctx, bin, setup, "", env, "update", item.id, "--status", item.status, "--json")
			if err != nil || changed.code != 0 {
				t.Fatalf("decoy %v %v", changed, err)
			}
		}
		if issue, err := store.GetIssue(ctx, item.id); err != nil || issue.Title != item.title || string(issue.Status) != item.status {
			t.Fatalf("missing fixture %v %v", issue, err)
		}
	}
	for _, surface := range []string{"native", "reflected", "package"} {
		t.Run(surface, func(t *testing.T) {
			side := newFrontDoorSide(t, surface)
			if err := frontDoorPrepare(ctx, bin, loadConnectFrontDoor(t), side, e2eConnect(addr, "--json"), false, false); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"query", "count", "search"} {
				t.Run(name, func(t *testing.T) {
					path := "/v-bdp/sys/packages/stdlib/" + name + "/-/call"
					counter.reset()
					counter.mu.Lock()
					counter.capturePath = path
					counter.mu.Unlock()
					args := []string{name, "--json"}
					if surface == "native" {
						switch name {
						case "query":
							args = append(args, "status=open")
						case "count":
							args = append(args, "--status", "open")
						case "search":
							args = append(args, title)
						}
					} else {
						args = []string{surface, "--json"}
						if surface == "package" {
							args = append(args, "stdlib")
						}
						args = append(args, name)
						if name == "search" {
							args = append(args, title)
						} else {
							args = append(args, "--where", `{"kind":"cond","condition":{"kind":"compare","field":["body","status"],"op":"eq","value":"open"}}`)
						}
					}
					res, err := frontDoorExec(ctx, bin, side, "", env, args...)
					counter.mu.Lock()
					defer counter.mu.Unlock()
					var call struct{ Arguments map[string]json.RawMessage }
					if err != nil || res.timedOut || res.code != 0 || !json.Valid([]byte(res.stdout)) || counter.callStatus != 200 || counter.proposedSHA256 != "" || json.Unmarshal(counter.callBody, &call) != nil || call.Arguments == nil || call.Arguments["scope"] != nil {
						t.Fatalf("%v: %s %v via %v HTTP %d body %.350s", args, res, err, counter.wire, counter.callStatus, counter.callBody)
					}
					if name == "search" {
						if string(call.Arguments["text"]) != fmt.Sprintf("%q", title) {
							t.Fatalf("missing text: %s", counter.callBody)
						}
					} else if !strings.Contains(string(call.Arguments["where"]), "status") || !strings.Contains(string(call.Arguments["where"]), "open") {
						t.Fatalf("missing status predicate: %s", counter.callBody)
					}
					calls := 0
					for _, r := range counter.wire {
						switch r {
						case "POST " + path:
							calls++
						case "POST /v-bdp/sys/packages/stdlib/reflect/-/call", "GET /v-bdp", "GET /v-bdp/", "GET /v-bdp/sys/capabilities":
						case "GET /v-bdp/" + id:
							if surface != "native" || name != "search" {
								t.Fatalf("unexpected GET %s", r)
							}
						default:
							t.Fatalf("unexpected route %s", r)
						}
					}
					if calls != 1 {
						t.Fatalf("expected one %s call, got %v", name, counter.wire)
					}
					if name == "count" {
						want := 1
						var n int
						if surface == "native" {
							var v struct{ Count int }
							if err := json.Unmarshal([]byte(res.stdout), &v); err != nil {
								t.Fatal(err)
							}
							n = v.Count
						} else if err := json.Unmarshal([]byte(res.stdout), &n); err != nil {
							t.Fatal(err)
						}
						if n != want {
							t.Fatalf("count %d want %d", n, want)
						}
					} else if !strings.Contains(res.stdout, id) || strings.Contains(res.stdout, "e2e-decoy") {
						t.Fatalf("expected %s in %.320s", id, res.stdout)
					}
				})
			}
		})
	}
}

// Use distinct sources per invocation. A duplicate insert must not be able
// to pass by observing an edge created by the other client.
func checkStdlibLinks(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "1")
	t.Setenv("BD_EXPERIMENTAL_STDLIB_LINKS", "1")
	bin := buildBD(t)
	addr, store, counter := startFrontDoorServer(t)
	ctx := t.Context()
	env := []string{"BD_EXPERIMENTAL_CORE_WRITES=1", "BD_EXPERIMENTAL_STDLIB_READS=1", "BD_EXPERIMENTAL_STDLIB_LINKS=1"}
	const path = "/v-bdp/sys/packages/stdlib/relationship/create/-/call"
	for _, surface := range []string{"native", "reflected", "package"} {
		t.Run(surface, func(t *testing.T) {
			side := newFrontDoorSide(t, surface)
			if err := frontDoorPrepare(ctx, bin, loadConnectFrontDoor(t), side, e2eConnect(addr, "--json"), false, false); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct{ kind, typ string }{
				{"blocks", "issue/Blocks"}, {"related", "issue/Related"}, {"tracks", "issue/Tracks"},
				{"parent-child", "issue/ParentChild"}, {"discovered-from", "issue/DiscoveredFrom"},
			} {
				t.Run(tc.kind, func(t *testing.T) {
					source := "e2e-" + surface + "-" + tc.kind
					target := source + "-target"
					for _, id := range []string{source, target} {
						res, err := frontDoorExec(ctx, bin, side, "", env, "create", id, "--id", id, "--json")
						if err != nil || res.code != 0 {
							t.Fatalf("seed %s: %s %v", id, res, err)
						}
					}
					var args []string
					switch surface {
					case "native":
						args = []string{"link", source, target, "--json"}
						if tc.kind != "blocks" {
							args = append(args, "--type", tc.kind)
						}
					case "package":
						args = []string{"package", "--json", "stdlib", "relationship", "create", source, target, "--type", tc.typ}
					case "reflected":
						args = []string{"reflected", "--json", "link", "create", source, target, "--type", tc.typ}
					}
					counter.reset()
					counter.mu.Lock()
					counter.capturePath = path
					counter.mu.Unlock()
					res, err := frontDoorExec(ctx, bin, side, "", env, args...)
					counter.mu.Lock()
					defer counter.mu.Unlock()
					var request struct{ Arguments map[string]any }
					want := map[string]any{"source": map[string]any{"id": source}, "target": map[string]any{"id": target}, "type": tc.typ}
					if err != nil || res.code != 0 || res.timedOut || counter.callStatus != 200 || counter.proposedSHA256 != "" || json.Unmarshal(counter.callBody, &request) != nil || !reflect.DeepEqual(request.Arguments, want) {
						t.Fatalf("%v: %s %v HTTP %d via %v %.350s", args, res, err, counter.callStatus, counter.wire, counter.callBody)
					}
					n := 0
					for _, route := range counter.wire {
						switch route {
						case "POST " + path:
							n++
						case "POST /v-bdp/sys/packages/stdlib/reflect/-/call", "GET /v-bdp", "GET /v-bdp/", "GET /v-bdp/sys/capabilities":
						default:
							t.Fatalf("unexpected route %s", route)
						}
					}
					if n != 1 {
						t.Fatalf("wanted one create, got %v", counter.wire)
					}
					var out struct {
						Status, Type string
						Issue        string `json:"issue_id"`
						Depends      string `json:"depends_on_id"`
						ID           struct{ ID string }
						Body         struct{ Source, Target struct{ ID string } }
					}
					if json.Unmarshal([]byte(res.stdout), &out) != nil {
						t.Fatalf("invalid result %s", res.stdout)
					}
					if surface == "native" {
						if out.Status != "added" || out.Issue != source || out.Depends != target || out.Type != tc.kind {
							t.Fatal(res.stdout)
						}
					} else if out.ID.ID == "" || out.Type != tc.typ || out.Body.Source.ID != source || out.Body.Target.ID != target {
						t.Fatal(res.stdout)
					}
					edges, err := store.GetDependencyRecords(ctx, source)
					if err != nil || len(edges) != 1 || edges[0].DependsOnID != target || string(edges[0].Type) != tc.kind {
						t.Fatalf("stored edges %+v %v", edges, err)
					}
				})
			}
			isolated := "e2e-" + surface + "-isolated"
			single, err := frontDoorExec(ctx, bin, side, "", env, "create", isolated, "--id", isolated, "--json")
			if err != nil || single.code != 0 {
				t.Fatalf("isolated issue %v %v", single, err)
			}
			for _, verb := range []string{"list", "graph"} {
				t.Run(verb, func(t *testing.T) {
					source := "e2e-" + surface + "-blocks"
					target := source + "-target"
					route := "/v-bdp/sys/packages/stdlib/relationship/" + verb + "/-/call"
					var argv []string
					switch surface {
					case "native":
						argv = []string{"graph", "--json"}
						if verb == "list" {
							argv = append(argv, "--all")
						} else {
							argv = append(argv, source)
						}
					case "reflected":
						argv = []string{"reflected", "--json", "link", verb}
					case "package":
						argv = []string{"package", "--json", "stdlib", "relationship", verb}
					}
					if surface != "native" && verb == "graph" {
						argv = append(argv, source)
						if surface == "package" {
							argv = append(argv, "--direction", "both", "--depth", "2")
						}
					}
					counter.reset()
					counter.mu.Lock()
					counter.capturePath = route
					counter.mu.Unlock()
					res, err := frontDoorExec(ctx, bin, side, "", env, argv...)
					counter.mu.Lock()
					defer counter.mu.Unlock()
					var envelope struct{ Arguments map[string]json.RawMessage }
					if err != nil || res.code != 0 || res.timedOut || counter.proposedSHA256 != "" || counter.callStatus != 200 || json.Unmarshal(counter.callBody, &envelope) != nil || envelope.Arguments == nil || envelope.Arguments["scope"] != nil {
						t.Fatalf("%v: %s %v via %v HTTP %d %.300s", argv, res, err, counter.wire, counter.callStatus, counter.callBody)
					}
					count := 0
					for _, r := range counter.wire {
						switch r {
						case "POST " + route:
							count++
						case "GET /v-bdp/", "GET /v-bdp", "GET /v-bdp/sys/capabilities", "POST /v-bdp/sys/packages/stdlib/reflect/-/call":
						case "POST /v-bdp/sys/packages/stdlib/query/-/call":
							if surface != "native" || verb != "list" {
								t.Fatal(r)
							}
						case "GET /v-bdp/" + source, "GET /v-bdp/" + target:
							if surface != "native" || verb != "graph" {
								t.Fatal(r)
							}
						default:
							t.Fatalf("unexpected route %s", r)
						}
					}
					if count != 1 || !json.Valid([]byte(res.stdout)) || !strings.Contains(res.stdout, source) || !strings.Contains(res.stdout, target) {
						t.Fatalf("missing link in %s via %v", res.stdout, counter.wire)
					}
					if verb == "list" {
						if strings.Contains(res.stdout, isolated) != (surface == "native") {
							t.Fatalf("wrong isolated issue membership %s", res.stdout)
						}
						if surface != "native" {
							var rows []struct {
								Type string
								Body struct{ Source, Target struct{ ID string } }
							}
							if json.Unmarshal([]byte(res.stdout), &rows) != nil {
								t.Fatal(res.stdout)
							}
							found := false
							for _, row := range rows {
								if row.Body.Source.ID == "" || row.Body.Target.ID == "" {
									t.Fatal("non-edge in list")
								}
								if row.Type == "issue/Blocks" && row.Body.Source.ID == source && row.Body.Target.ID == target {
									found = true
								}
							}
							if !found {
								t.Fatal("missing source-to-target edge")
							}
						}
					}
					if verb == "graph" {
						direction, depth := "both", "2147483647"
						if surface == "package" {
							depth = "2"
						}
						if surface == "reflected" {
							direction, depth = "out", "1"
						}
						if string(envelope.Arguments["direction"]) != fmt.Sprintf("%q", direction) || string(envelope.Arguments["depth"]) != depth || len(envelope.Arguments) != 3 {
							t.Fatalf("graph arguments %s", counter.callBody)
						}
						if surface != "native" {
							var g struct {
								Nodes []struct {
									Resource struct{ ID string }
									Depth    int
								}
								Edges []struct{ Source, Target struct{ ID string } }
							}
							if json.Unmarshal([]byte(res.stdout), &g) != nil || len(g.Nodes) != 2 || g.Nodes[0].Resource.ID != source || g.Nodes[0].Depth != 0 || g.Nodes[1].Resource.ID != target || g.Nodes[1].Depth != 1 || len(g.Edges) != 1 || g.Edges[0].Source.ID != source || g.Edges[0].Target.ID != target {
								t.Fatal(res.stdout)
							}
						}
						var roots []struct{ ID string }
						if json.Unmarshal(envelope.Arguments["roots"], &roots) != nil || len(roots) != 1 || roots[0].ID != source {
							t.Fatalf("roots %s", counter.callBody)
						}
						if strings.Contains(res.stdout, "e2e-"+surface+"-related") {
							t.Fatal("included disconnected edge")
						}
					}
				})
			}
		})
	}
}
