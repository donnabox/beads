package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// A nil snapshot selects the ordinary store. An empty, non-nil snapshot
// is authoritative: an absent key must never trigger a second store read.
type desiredSettings map[string]string

func (s desiredSettings) GetConfig(_ context.Context, key string) (string, error) {
	return s[key], nil
}

// Integration status reads workspace settings, retaining the client's
// existing local credential and environment precedence.
func (s desiredSettings) lookup(native func(context.Context, string) string, env func(string) string, yaml bool) func(context.Context, string) string {
	if s == nil {
		return native
	}
	return func(ctx context.Context, key string) string {
		if yaml && config.IsYamlOnlyKey(key) {
			return native(ctx, key)
		}
		if value := s[key]; value != "" {
			return value
		}
		return os.Getenv(env(key))
	}
}

func asdesiredSettings(ctx context.Context) (desiredSettings, error) {
	t, ok := asdesiredTarget()
	if !ok {
		return nil, nil
	}
	raw, err := desiredViewRead(ctx, t, desiredConfigList, nil)
	if err != nil {
		return nil, err
	}
	return decodeDesiredSettings(raw)
}

// The connected service can report compaction state through issue/show.
// It cannot return an archived snapshot or perform an --apply write.
func desiredRestoreIssue(ctx context.Context, t httpclient.Target, id string) (*types.Issue, error) {
	ref, err := wire.ParseRef(id)
	if err != nil || ref.Pinned() || ref.ID == "" {
		return nil, HandleErrorRespectJSON("restore requires an unversioned issue ID")
	}
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		rows, err := proposedShowRows(ctx, t, []string{id})
		if err != nil {
			return nil, err
		}
		return &rows[0].Issue, nil
	}
	raw, err := desiredViewRead(ctx, t, "issue/show", []wire.CallArgument{arg("ref", ref)})
	if err != nil {
		return nil, err
	}
	var row types.IssueDetails
	if err := json.Unmarshal(raw, &row); err != nil || row.ID != ref.ID {
		return nil, HandleErrorRespectJSON("invalid issue/show result for %s", id)
	}
	return &row.Issue, nil
}

type desiredGateReader struct{ target httpclient.Target }

func (r desiredGateReader) GetIssue(ctx context.Context, id string) (*types.Issue, error) {
	return desiredRestoreIssue(ctx, r.target, id)
}

func desiredGateList(ctx context.Context, t httpclient.Target, path string, args []wire.CallArgument) ([]*types.Issue, error) {
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		// Native selection must happen before the caller's limit, including
		// the template exclusion applied by gate check.
		var all bool
		var limit int
		for _, a := range args {
			switch a.Name {
			case "limit":
				limit, _ = a.Value.(int)
			case "all":
				all, _ = a.Value.(bool)
			default:
				return nil, fmt.Errorf("unsupported gate list parameter %q", a.Name)
			}
		}
		var terms []any
		exclude := func(member string, value any) {
			cond := map[string]any{"kind": "compare", "field": []string{"body", member}, "op": "eq", "value": value}
			terms = append(terms, map[string]any{"kind": "not", "expr": map[string]any{"kind": "cond", "condition": cond}})
		}
		if !all {
			exclude("status", "closed")
		}
		if path == "issue/gate/inspect" {
			exclude("isTemplate", true)
		}
		var params []wire.CallArgument
		if len(terms) > 0 {
			params = append(params, arg("where", map[string]any{"kind": "all", "of": terms}))
		}
		params = append(params, arg("limit", limit))
		raw, err := desiredViewRead(ctx, t, "issue/gate/list", params)
		if err != nil {
			return nil, err
		}
		var rows []proposedIssueResource
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, err
		}
		gates := make([]*types.Issue, 0, len(rows))
		for _, row := range rows {
			g := new(types.Issue)
			if err := row.decode(g); err != nil || g.IssueType != "gate" {
				return nil, fmt.Errorf("invalid gate in issue/gate/list")
			}
			if path == "issue/gate/inspect" && (strings.HasPrefix(g.AwaitType, "gh:") || g.AwaitType == "timer" || g.AwaitType == "bead") {
				return nil, fmt.Errorf("gate %s requires an external or timed check", g.ID)
			}
			if path == "issue/gate/pending" && !g.IsTemplate && needsDiscovery(g) {
				return nil, fmt.Errorf("gate %s requires GitHub run matching", g.ID)
			}
			gates = append(gates, g)
		}
		return gates, nil
	}
	raw, err := desiredViewRead(ctx, t, path, args)
	if err != nil {
		return nil, err
	}
	var gates []*types.Issue
	if err := json.Unmarshal(raw, &gates); err != nil {
		return nil, err
	}
	for _, g := range gates {
		if g == nil || g.ID == "" || g.IssueType != "gate" {
			return nil, fmt.Errorf("invalid gate in %s", path)
		}
	}
	return gates, nil
}

// Only the two effects performed by gate check and discovery use this
// path. The ordinary handlers still own the preview and per-gate reporting.
func desiredGateChange(ctx context.Context, t httpclient.Target, id, path, key, value string) error {
	CheckReadonly("gate")
	if path != "issue/gate/record" && path != "issue/gate/resolve" {
		return fmt.Errorf("unsupported gate operation %s", path)
	}
	actor := currentActor()
	if actor == "" || t.ExpectProjectID == "" {
		return fmt.Errorf("%s requires an actor and verified project", path)
	}
	ref, err := wire.ParseRef(id)
	if err != nil || ref.ID == "" || ref.Pinned() {
		return fmt.Errorf("invalid gate ID %q", id)
	}
	raw, err := desiredViewCall(ctx, t, path, []wire.CallArgument{arg("ref", ref), arg(key, value)}, actor)
	if err != nil {
		return err
	}
	var changed bool
	if err := json.Unmarshal(raw, &changed); err != nil {
		return err
	}
	if changed {
		commandDidWrite.Store(true)
	}
	return nil
}

func desiredViewRead(ctx context.Context, t httpclient.Target, path string, arguments []wire.CallArgument) (json.RawMessage, error) {
	return desiredViewCall(ctx, t, path, arguments, "")
}

func desiredViewCall(ctx context.Context, t httpclient.Target, path string, arguments []wire.CallArgument, actor string) (json.RawMessage, error) {
	return desiredViewCallWithMetadata(ctx, t, path, arguments, actor, nil)
}

func desiredViewCallWithMetadata(ctx context.Context, t httpclient.Target, path string, arguments []wire.CallArgument, actor string, metadata *map[string]json.RawMessage) (json.RawMessage, error) {
	if metadata != nil {
		*metadata = nil
	}
	catalog, err := bdpcatalog.Runtime()
	if err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	if catalog.Pack == "proposed" && path == desiredMemories && len(arguments) == 0 {
		path = "stdlib/list"
		arguments = proposedMemoryArgs()
	}
	op := catalog.Op(path)
	if op == nil || op.Safe != (actor == "") {
		return nil, HandleErrorRespectJSON("missing or mismatched catalog operation %s", path)
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	if t.ExpectProjectID != "" {
		if _, err := conn.Handshake(ctx); err != nil {
			return nil, HandleErrorRespectJSON("%v", err)
		}
	}
	ws := bdpWorkspace{caller: actor, command: path, conn: conn, serverURL: t.String()}
	var raw json.RawMessage
	if _, err := ws.callOp(ctx, path, withConnectedScope(op, arguments), &raw, rejectMissing); err != nil {
		return nil, err
	}
	if err := catalog.ValidateType(op.Returns, raw); err != nil {
		return nil, HandleErrorRespectJSON("invalid %s result: %v", path, err)
	}
	if metadata != nil {
		*metadata = ws.replyMetadata
	}
	return raw, nil
}

// Pour previews load stored templates (including attachments) through the
// same full graph operation as mol show. Keep the native label check.
func desiredProtoGraph(ctx context.Context, t httpclient.Target, id string) (*TemplateSubgraph, error) {
	ref, err := wire.ParseRef(id)
	if err != nil || ref.ID == "" || ref.Pinned() {
		return nil, HandleErrorRespectJSON("expected an unversioned proto ID")
	}
	raw, err := desiredViewRead(ctx, t, "issue/mol/show", []wire.CallArgument{arg("ref", ref)})
	if err != nil {
		return nil, err
	}
	var g issueops.MoleculeGraph
	if err := json.Unmarshal(raw, &g); err != nil || g.Root == nil || g.Root.ID != ref.ID || len(g.Issues) == 0 {
		return nil, HandleErrorRespectJSON("invalid template graph for %s", id)
	}
	if !isProto(g.Root) {
		return nil, HandleErrorRespectJSON("%s is not a proto (missing '%s' label)", id, MoleculeLabel)
	}
	index := make(map[string]*types.Issue, len(g.Issues))
	for _, row := range g.Issues {
		if row == nil || row.ID == "" || index[row.ID] != nil {
			return nil, HandleErrorRespectJSON("invalid template row for %s", id)
		}
		index[row.ID] = row
	}
	if index[ref.ID] == nil {
		return nil, HandleErrorRespectJSON("missing template root %s", id)
	}
	return &TemplateSubgraph{Root: g.Root, Issues: g.Issues, Dependencies: g.Dependencies, IssueMap: index}, nil
}

func desiredStoreTemplate(ctx context.Context, t httpclient.Target, g *TemplateSubgraph) error {
	actor := currentActor()
	if actor == "" || t.ExpectProjectID == "" {
		return fmt.Errorf("storing a template requires an actor and verified project")
	}
	for _, row := range g.Issues {
		if row.IssueType != "" && !row.IssueType.IsBuiltIn() {
			settings, err := asdesiredSettings(ctx)
			if err != nil {
				return err
			}
			if err := flattenUnregisteredIssueTypes(ctx, settings, g.Issues, g.Dependencies); err != nil {
				return err
			}
			break
		}
	}
	if g.Dependencies == nil {
		g.Dependencies = []*types.Dependency{}
	}
	raw, err := desiredViewCall(ctx, t, "issue/mol/storeTemplate", []wire.CallArgument{arg("templates", g.Issues), arg("edges", g.Dependencies)}, actor)
	if err != nil {
		return err
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil || len(ids) != len(g.Issues) {
		return fmt.Errorf("invalid stored template result")
	}
	for i, id := range ids {
		if id != g.Issues[i].ID {
			return fmt.Errorf("stored template issue ID mismatch at %d", i)
		}
	}
	commandDidWrite.Store(true)
	return nil
}
