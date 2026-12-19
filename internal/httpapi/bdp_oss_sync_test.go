package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/types"
	"net/http"
	"strings"
	"testing"
)

func TestOSSTrackerWritesOverHTTP(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	catalog, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	writes := map[string]func(context.Context, map[string]json.RawMessage, string) (any, error){}
	paths := map[string]string{}
	cases := map[string]string{}
	count := 0
	for _, name := range []string{"ado", "github", "gitlab", "jira", "linear", "notion"} {
		for verb, arg := range map[string]string{"pull": `{"refs":["Z-2","Z-1"],"dryRun":true}`, "push": `{"beadIds":["bd-b","bd-a"],"dryRun":false}`, "sync": `{"dryRun":true}`, "init": `{"parent":"page-1"}`, "connect": `{"url":"https://www.notion.so/page"}`} {
			if (verb == "init" || verb == "connect") && name != "notion" {
				continue
			}
			key := name + "/" + verb
			op := catalog.Op("beads-oss/synchronization/" + key)
			if op == nil || op.Safe || op.InstalledID == "" {
				t.Fatalf("%s missing write operation", key)
			}
			paths[key] = "/" + op.InstalledID + "/-/call"
			cases[key] = arg
			writes[key] = func(_ context.Context, actual map[string]json.RawMessage, actor string) (any, error) {
				count++
				if actor == "" {
					t.Fatal("missing actor")
				}
				if actual["issues"] != nil {
					return nil, errors.New("sentinel secret")
				}
				var want map[string]json.RawMessage
				if err := json.Unmarshal([]byte(arg), &want); err != nil {
					t.Fatal(err)
				}
				gotJSON, _ := json.Marshal(actual)
				wantJSON, _ := json.Marshal(want)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("%s received %s, expected %s", key, gotJSON, wantJSON)
				}
				stats := map[string]any{"created": 0, "updated": 0, "pulled": 0, "pushed": 0, "skipped": 0, "conflicts": 0, "errors": 0}
				switch key {
				case "notion/init", "notion/connect":
					return map[string]string{"action": verb}, nil
				case "ado/sync", "gitlab/sync", "gitlab/push":
					stats["dry_run"] = verb == "sync"
					stats["links_pushed"] = 0
					return stats, nil
				default:
					return map[string]any{"success": true, "stats": stats}, nil
				}
			}
		}
	}
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m,
		ProvenanceByRef:  func(context.Context, string) ([]types.ProvenanceEvent, error) { return nil, nil },
		OSSTrackerWrites: writes,
	}))
	send := func(t *testing.T, key, arg string, expected int) {
		t.Helper()
		code, _, body := ts.bdpSend(t, http.MethodPost, paths[key], `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+arg+"}", nil)
		if code != expected || strings.Contains(string(body), "sentinel") {
			t.Errorf("%s %s: %d %s", key, arg, code, body)
		}
	}
	for key, args := range cases {
		t.Run(key, func(t *testing.T) { send(t, key, args, 200) })
	}
	if count != 20 {
		t.Fatalf("%d writes, expected 20", count)
	}
	send(t, "github/sync", `{"preferLocal":true,"preferGithub":true}`, 400)
	send(t, "gitlab/sync", `{"pullOnly":true,"pushOnly":true}`, 400)
	send(t, "jira/pull", `{"refs":[]}`, 400)
	send(t, "github/push", `{"beadIds":["bd-a","bd-a"]}`, 400)
	send(t, "notion/init", `{"parent":"page","token":"sentinel"}`, 400)
	if count != 20 {
		t.Fatalf("invalid inputs reached service %d times", count-20)
	}
	send(t, "github/sync", `{"issues":"failed"}`, 503)
}
