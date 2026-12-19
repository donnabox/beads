package httpapi

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

func TestOSSWorkflowNewInstalledCalls(t *testing.T) {
	for _, flag := range []string{"BD_EXPERIMENTAL_CORE_WRITES", "BD_EXPERIMENTAL_STDLIB_READS", "BD_EXPERIMENTAL_BEADS_OSS"} {
		t.Setenv(flag, "1")
	}
	cases := []struct{ member, args, out string }{
		{"epic/closeEligible", `{"dryRun":true}`, `{"closed":[],"count":0,"reason":"All children completed"}`},
		{"gate/discover", `{"limit":10}`, `{"matched":0}`},
		{"mol/ready", `{"gated":true}`, `{"molecules":[],"count":0}`},
		{"mol/bond", `{"a":"bd-a","b":"bd-b","dryRun":true}`, `{"dry_run":true,"a":"bd-a","b":"bd-b","bond_type":"sequential"}`},
		{"mol/pour", `{"protoId":"bd-a","dryRun":true}`, `{"dry_run":true,"titles":["test"]}`},
		{"mol/wisp/create", `{"protoId":"bd-a","dryRun":true}`, `{"dry_run":true,"titles":["test"]}`},
		{"mol/wisp/gc", `{"dryRun":true}`, `{"dry_run":true,"cleaned_ids":[],"cleaned_count":0}`},
		{"rename", `{"oldId":"bd-a","newId":"bd-c"}`, `"renamed"`},
		{"renamePrefix", `{"newPrefix":"w","dryRun":true}`, `{"old_prefix":"bd","new_prefix":"w","dry_run":true}`},
		{"orphans", `{"label":["one"]}`, `[]`},
		{"recomputeBlocked", `{}`, `{"rows_corrected":0,"rows_abstained":0}`},
	}
	ops := map[string]OSSWorkflowOp{}
	for _, tc := range cases {
		ops[tc.member] = func(_ context.Context, actor string, raw json.RawMessage) (any, error) {
			if !reflect.DeepEqual(bdpJSON(t, raw), bdpJSON(t, []byte(tc.args))) {
				t.Errorf("%s arguments %s", tc.member, raw)
			}
			if tc.member != "mol/ready" && tc.member != "orphans" && actor != "pilot" {
				t.Errorf("%s missing actor", tc.member)
			}
			return json.RawMessage(tc.out), nil
		}
	}
	m := newBDPMemStore(bdpSampleIssues()...)
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBDP, Reader: m, BatchGetter: m, Lifecycle: m, Deleter: m, Importer: m, OSSWorkflowOps: ops, ProvenanceByRef: func(context.Context, string) ([]types.ProvenanceEvent, error) {
		t.Error("unexpected provenance call")
		return nil, nil
	}}))
	for _, tc := range cases {
		op := bdpCatalog().Op("beads-oss/" + tc.member)
		if op == nil || op.InstalledID == "" {
			t.Fatalf("missing %s", tc.member)
		}
		if err := op.ValidateResult([]byte(tc.out)); err != nil {
			t.Fatalf("%s output: %v", tc.member, err)
		}
		code, _, body := ts.bdpSend(t, "POST", "/"+op.InstalledID+"/-/call", `{"provenance":{"principals":[{"id":"urn:beads:actor:pilot"}]},"arguments":`+tc.args+"}", nil)
		if code != 200 {
			t.Fatalf("%s %d %s", tc.member, code, body)
		}
		want := bdpJSON(t, []byte(`{"kind":"success","value":`+tc.out+"}"))
		if !reflect.DeepEqual(bdpJSON(t, body)["outcome"], want) {
			t.Fatalf("%s %s", tc.member, body)
		}
	}
}
