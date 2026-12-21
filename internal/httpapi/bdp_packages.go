package httpapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/primememory"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/memoryops"
)

// The catalog-driven call layer (OPS-1506, slice 1). [EXPERIMENTAL]
//
// bd serve serves the stdlib and issue operations of the Lumen package at
// their own member addresses, POST /v-bdp/sys/packages/<package>/<name>/-/call
// (gastownhall/bdp#727's member address), beside the asbuilt tunnel
// (bdp_call.go). Everything that is the same for every operation is driven by
// the catalog (internal/httpapi/bdpcatalog), never by code per operation:
//
//   - Routing. One mount per catalog operation this build implements
//     (bdpServedOps); an operation the catalog declares but bd does not
//     implement is not mounted, so it answers Core's unrouted
//     resource-not-found, as any absent operation does.
//   - Binding. The call's `arguments` are bound to the operation's declared
//     parameters: an argument the operation does not declare, a repeat, a
//     missing required parameter, or a value outside its parameter's type
//     (the catalog's Lumen type, lowered to JSON Schema over the catalog's
//     bundles) is refused invalid-parameter (core.lumen Appendix D.8,
//     d8-400) as a bare Problem: the operation never ran.
//   - Type-owned writes (bdp_dispatch.go): stdlib/create, stdlib/update and
//     stdlib/delete run the type's registered operation, and a registered
//     operation hands each ref to the operation its type registers.
//   - Answers. An implementation returns a value, which is the Reply's
//     `success`, or an error, which is the Reply's `fault`: a Core Problem at
//     the Core code bdpClassify maps it to.
//
// The catalog is asdesired's, vendored experimentally at a pinned commit of
// gastownhall/bdp#871 (bdpcatalog/experimental/asdesired/PIN). The RC5 repin
// (OPS-1491) replaces it with the checkpoint's catalog; nothing here names an
// operation, so a re-pin changes this layer's input, not its code.

// bdpPackagePrefix is the member address prefix of a package operation.
const bdpPackagePrefix = "sys/packages/"

// bdpPackageOp implements one catalog operation. It returns the Reply's
// success value, marshaled to JSON, or an error that faults the call.
type bdpPackageOp func(s *Server, r *http.Request, c *bdpPkgCall) (any, error)

// bdpServedOps are the catalog operations this build implements, by catalog
// path. The slices that implement them register here.
var bdpServedOps = map[string]bdpPackageOp{
	"issue/gate/createHuman":   (*Server).bdpCreateGate,
	"issue/gate/show":          (*Server).bdpGateAction,
	"issue/gate/wait":          (*Server).bdpGateAction,
	"issue/gate/resolve":       (*Server).bdpGateAction,
	"issue/gate/record":        (*Server).bdpGateAction,
	"issue/gate/open":          (*Server).bdpGateRows,
	"issue/gate/inspect":       (*Server).bdpGateRows,
	"issue/gate/pending":       (*Server).bdpGateRows,
	"ops/ping":                 (*Server).bdpPing,
	"ops/config/unset":         (*Server).bdpConfigUnset,
	"ops/config/set":           (*Server).bdpConfigSet,
	"ops/config/get":           (*Server).bdpConfigGet,
	"ops/config/list":          (*Server).bdpConfigList,
	"stdlib/types":             (*Server).bdpTypes,
	"issue/countFiltered":      (*Server).bdpCountFiltered,
	"issue/summary":            (*Server).bdpSummary,
	"issue/label/removePrefix": (*Server).bdpRemovePrefix,
	"stdlib/count":             (*Server).bdpCount,
	"stdlib/comment":           (*Server).bdpComment,
	"stdlib/label/add":         (*Server).bdpLabelEdit,
	"stdlib/label/remove":      (*Server).bdpLabelEdit,
	"stdlib/comments":          (*Server).bdpComments,
	"stdlib/show":              (*Server).bdpShowMany,
	"stdlib/label/list":        (*Server).bdpLabelList,
	"stdlib/label/listAll":     (*Server).bdpLabelListAll,
	"issue/status":             (*Server).bdpStatus,
	"issue/dep/add":            (*Server).bdpDepAdd,
	"stdlib/link":              (*Server).bdpDepAdd,
	"issue/dep/remove":         (*Server).bdpDepRemove,
	"issue/heartbeat":          (*Server).bdpHeartbeat,
	"issue/setState":           (*Server).bdpSetState,
	"issue/state":              (*Server).bdpIssueState,
	"issue/mol/progress":       (*Server).bdpMolProgress,
	"memory/forget":            (*Server).bdpForget,
	"memory/recall":            (*Server).bdpRecall,
	"issue/statuses":           (*Server).bdpStatuses,
	"issue/stateList":          (*Server).bdpLabelList,
	"memory/listValues":        (*Server).bdpMemoryValues,
	"memory/store":             (*Server).bdpStoreMemory,
	"memory/memories":          (*Server).bdpMemories,
}

// Probe the database even when the workspace is empty. Reaching the HTTP
// listener alone says nothing about the availability of the store.
func (s *Server) bdpPing(r *http.Request, _ *bdpPkgCall) (any, error) {
	rd, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	limit := 1
	start := time.Now()
	if _, err := rd.List(r.Context(), issueops.ListRequest{
		AllFlag: true, IncludeAllTypes: true, SkipCounts: true, Limit: &limit,
	}); err != nil {
		return nil, err
	}
	return map[string]any{"status": "ok", "timings": map[string]int64{"query": time.Since(start).Milliseconds()}}, nil
}

// ConfigEntry requires a string value and has no redacted arm. Fail the
// entire request if the HTTP disclosure policy withholds a value.
type bdpConfigEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (s *Server) bdpConfigGet(r *http.Request, c *bdpPkgCall) (any, error) {
	var key string
	if err := c.decode("key", &key); err != nil {
		return nil, err
	}
	if strings.TrimSpace(key) == "" || strings.ContainsFunc(key, isControlChar) {
		return nil, bdpInvalid("key", "supply a nonblank key without control characters")
	}
	if wireSetting(key, "").Redacted {
		return nil, bdpFail("capability-not-supported", "ConfigEntry cannot represent a withheld value")
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	result, err := settings.GetSetting(r.Context(), issueops.GetSettingRequest{Key: key})
	if err != nil {
		return nil, err
	}
	entry := wireSetting(result.Key, result.Value)
	if entry.Key != key || entry.Value == nil {
		return nil, bdpFail("capability-not-supported", "ConfigEntry requires an available value")
	}
	return bdpConfigEntry{Key: key, Value: *entry.Value}, nil
}

func (s *Server) bdpConfigSet(r *http.Request, c *bdpPkgCall) (any, error) {
	var key, value string
	if err := c.decode("key", &key); err != nil {
		return nil, err
	}
	if err := c.decode("value", &value); err != nil {
		return nil, err
	}
	if c.has("forceGitTracked") || !config.CatalogSettingWritable(key, value) {
		return nil, bdpFail("capability-not-supported", "config set requires a non-secret database setting with a nonempty value")
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	result, err := settings.SetSetting(r.Context(), issueops.SetSettingRequest{Key: key, Value: value})
	if err != nil {
		return nil, err
	}
	entry := wireSetting(result.Key, result.Value)
	if result.Key != key || entry.Value == nil {
		return nil, bdpFail("internal-error", "cannot represent the stored setting")
	}
	return bdpConfigEntry{Key: result.Key, Value: *entry.Value}, nil
}

func (s *Server) bdpConfigUnset(r *http.Request, c *bdpPkgCall) (any, error) {
	var key string
	if err := c.decode("key", &key); err != nil {
		return nil, err
	}
	if !config.CatalogSettingRemovable(key) || strings.ContainsFunc(key, isControlChar) {
		return nil, bdpFail("capability-not-supported", "config unset requires a non-secret database setting")
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	if !issueops.ReportsSettingRemoval(settings) {
		return nil, bdpFail("capability-not-supported", "config unset requires a storage removal count")
	}
	result, err := settings.UnsetSetting(r.Context(), issueops.UnsetSettingRequest{Key: key})
	if err != nil {
		return nil, err
	}
	if result.Key != key || result.Removed == nil {
		return nil, bdpFail("internal-error", "invalid setting removal result")
	}
	return map[string]any{"key": key, "removed": *result.Removed}, nil
}

func (s *Server) bdpConfigList(r *http.Request, _ *bdpPkgCall) (any, error) {
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	result, err := settings.ListSettings(r.Context(), issueops.ListSettingsRequest{})
	if err != nil {
		return nil, err
	}
	entries := make([]bdpConfigEntry, 0, len(result.Settings))
	for key, value := range result.Settings {
		entry := wireSetting(key, value)
		if entry.Value == nil {
			return nil, bdpFail("capability-not-supported", "ConfigEntry requires an available value for every setting")
		}
		entries = append(entries, bdpConfigEntry{Key: key, Value: *entry.Value})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	if bdpCatalog().Pack == "proposed" {
		// status.custom is the stored text. The normalized table or server
		// configuration can supply a different effective set. Keep that
		// distinction and still allow settings-only servers to list entries.
		if statuses, err := s.bdpStatuses(r, nil); err == nil {
			return bdpAnnotatedResult{Value: entries, Metadata: map[string]any{"beads.customStatuses": statuses}}, nil
		}
	}
	return entries, nil
}

// Without a predicate stdlib/count includes both planes. Push the native
// CLI's durable-only predicate down to Counter. Never widen an unsupported
// predicate into an unfiltered count.
func (s *Server) bdpCount(r *http.Request, c *bdpPkgCall) (any, error) {
	if bdpCatalog().Pack == "proposed" {
		return s.proposedCount(r, c)
	}
	if c.has("groupBy") {
		return nil, bdpInvalid("groupBy", "grouped counts are not supported")
	}
	req := issueops.CountRequest{IncludeEphemeral: true}
	if c.has("where") {
		var expr struct {
			Kind      string
			Condition struct {
				Kind  string
				Field []string
				Op    string
				Value string
			}
		}
		dec := json.NewDecoder(bytes.NewReader(c.args["where"]))
		dec.DisallowUnknownFields()
		err := dec.Decode(&expr)
		test := expr.Condition
		if err != nil || expr.Kind != "cond" || test.Kind != "compare" || len(test.Field) != 1 ||
			test.Field[0] != "storageClass" || test.Op != "eq" || test.Value != "durable" {
			return nil, bdpInvalid("where", "only storageClass = durable is supported")
		}
		req.IncludeEphemeral = false
	}
	counter, err := s.counter(r)
	if err != nil {
		return nil, err
	}
	result, err := counter.Count(r.Context(), req)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"total": result.Total}, nil
}

// Lower only conjunctions the native counter can answer exactly.
// Never drop a condition or fall back to an unfiltered count.
func proposedCountFilter(raw json.RawMessage) (issueops.CountRequest, error) {
	req := issueops.CountRequest{IncludeEphemeral: true}
	if raw == nil {
		return req, nil
	}
	var expr struct {
		Kind string
		Of   []json.RawMessage
	}
	if err := json.Unmarshal(raw, &expr); err != nil {
		return req, bdpInvalid("where", "invalid count expression")
	}
	terms := expr.Of
	if expr.Kind == "cond" {
		terms = []json.RawMessage{raw}
	} else if expr.Kind != "all" || terms == nil {
		return req, bdpInvalid("where", "expected a condition or conjunction")
	}
	seen := map[string]bool{}
	for _, term := range terms {
		var node struct {
			Kind      string
			Condition json.RawMessage
		}
		if err := json.Unmarshal(term, &node); err != nil || node.Kind != "cond" {
			return req, bdpInvalid("where", "expected a comparison")
		}
		cond, err := bdpParseCondition(node.Condition)
		if err != nil || cond.kind != "compare" || cond.op != "eq" {
			return req, bdpInvalid("where", "only equality comparisons are supported")
		}
		field := strings.Join(cond.field, ".")
		if seen[field] {
			return req, bdpInvalid("where", "repeated field %q", field)
		}
		seen[field] = true
		value, _ := cond.value.(string)
		switch field {
		case "storageClass":
			if value != "durable" {
				return req, bdpInvalid("where", "expected durable storage class")
			}
			req.IncludeEphemeral = false
		case "type":
			typ, err := bdpIssueTypeFromPath(value)
			if err != nil || typ == "" {
				return req, bdpInvalid("where", "expected an issue type path")
			}
			req.IssueType = string(typ)
		case "body.status":
			if value == "" || value == "all" {
				return req, bdpInvalid("where", "expected a literal status")
			}
			req.Status = value
		case "body.assignee":
			if value == "" {
				return req, bdpInvalid("where", "expected a nonempty assignee")
			}
			req.Assignee = value
		case "body.priority":
			n, ok := cond.value.(json.Number)
			priority, err := strconv.Atoi(n.String())
			if !ok || err != nil {
				return req, bdpInvalid("where", "expected an integer priority")
			}
			req.Priority = &priority
		default:
			return req, bdpInvalid("where", "unsupported count field %q", field)
		}
	}
	return req, nil
}

func (s *Server) proposedCount(r *http.Request, c *bdpPkgCall) (any, error) {
	req, err := proposedCountFilter(c.raw("where"))
	if err != nil {
		return nil, err
	}
	counter, err := s.counter(r)
	if err != nil {
		return nil, err
	}
	if !c.has("groupBy") {
		res, err := counter.Count(r.Context(), req)
		if err != nil {
			return nil, err
		}
		return map[string]int64{"total": res.Total}, nil
	}
	var path []string
	if err := c.decode("groupBy", &path); err != nil {
		return nil, err
	}
	var by issueops.CountGroup
	switch {
	case len(path) == 1 && path[0] == "type":
		by = issueops.CountGroupType
	case len(path) == 2 && path[0] == "body" && (path[1] == "priority" || path[1] == "status" || path[1] == "assignee"):
		by = issueops.CountGroup(path[1])
	default:
		return nil, bdpInvalid("groupBy", "unsupported count field %v", path)
	}
	res, err := counter.CountByGroup(r.Context(), issueops.CountByGroupRequest{Filter: req, GroupBy: by})
	if err != nil {
		return nil, err
	}
	type bucket struct {
		Key     any `json:"key,omitempty"`
		Count   int `json:"count"`
		sortKey string
	}
	groups := make([]bucket, 0, len(res.Groups))
	var total int64
	for name, count := range res.Groups {
		var key any = name
		switch by {
		case issueops.CountGroupPriority:
			key, err = strconv.Atoi(strings.TrimPrefix(name, "P"))
			if err != nil {
				return nil, err
			}
		case issueops.CountGroupType:
			key = bdpIssueTypePath(name)
		case issueops.CountGroupAssignee:
			if name == "(unassigned)" {
				key = nil
			}
		}
		order, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		groups = append(groups, bucket{Key: key, Count: count, sortKey: string(order)})
		total += int64(count)
	}
	// CountByGroup can perform its scalar count against a later snapshot.
	// These groups partition the result, so derive total from the same rows.
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Count != groups[j].Count {
			return groups[i].Count > groups[j].Count
		}
		return groups[i].sortKey < groups[j].sortKey
	})
	return map[string]any{"total": total, "groups": groups}, nil
}

func (c *bdpPkgCall) localID() (string, error) {
	var ref bdpRef
	if err := c.decode("ref", &ref); err != nil {
		return "", err
	}
	if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" {
		return "", bdpInvalid("ref", "supply a local id without a revision")
	}
	return ref.ID, nil
}

func (s *Server) bdpMolProgress(r *http.Request, c *bdpPkgCall) (any, error) {
	id, err := c.localID()
	if err != nil {
		return nil, err
	}
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	relations, err := s.relations(r)
	if err != nil {
		return nil, err
	}
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	reader := issueops.MoleculeReader{BatchGetter: getter, Relations: relations, EdgeReader: edges}
	stats, err := issueops.ReadMoleculeProgress(r.Context(), reader, id)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"molecule": bdpRepID{ID: stats.MoleculeID}, "title": stats.MoleculeTitle,
		"total": stats.Total, "completed": stats.Completed, "inProgress": stats.InProgress,
	}
	if stats.CurrentStepID != "" {
		out["current"] = bdpRepID{ID: stats.CurrentStepID}
	}
	if stats.FirstClosed != nil {
		out["firstClosedAt"] = stats.FirstClosed.UTC()
	}
	if stats.LastClosed != nil {
		out["lastClosedAt"] = stats.LastClosed.UTC()
	}
	return out, nil
}

// A detail read finds both durable issues and wisps, including their sorted
// labels and, when requested, full comments. A batch read omits these.
func (s *Server) bdpReadDetails(r *http.Request, c *bdpPkgCall, includeComments bool) (*issueops.IssueDetails, error) {
	id, err := c.localID()
	if err != nil {
		return nil, err
	}
	rd, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	return rd.Get(r.Context(), issueops.GetRequest{ID: id, IncludeComments: includeComments})
}

type bdpCommentBody struct {
	Target bdpRepID `json:"target"`
	Body   string   `json:"body"`
	Author string   `json:"author"`
}
type bdpCommentRep struct {
	ID        bdpRepID       `json:"id"`
	Type      string         `json:"type"`
	Body      bdpCommentBody `json:"body"`
	CreatedAt time.Time      `json:"createdAt"`
}

// bdpPrime supplies the memory section. Workspace instructions and hook
// envelopes belong to the client that runs in the invoking workspace.
func (s *Server) bdpPrime(r *http.Request, c *bdpPkgCall) (any, error) {
	var only, compact bool
	var maxCount, maxChars int
	if err := c.decode("memoriesOnly", &only); err != nil {
		return nil, err
	}
	if !only {
		return nil, bdpFail("capability-not-supported", "memory/prime requires memoriesOnly")
	}
	for _, name := range []string{"export", "full", "hookJson", "noMemories", "stealth"} {
		var enabled bool
		if err := c.decode(name, &enabled); err != nil {
			return nil, err
		}
		if enabled {
			return nil, bdpInvalid(name, "unsupported with memoriesOnly")
		}
	}
	if err := c.decode("mcp", &compact); err != nil {
		return nil, err
	}
	if err := c.decode("maxMemories", &maxCount); err != nil {
		return nil, err
	}
	if err := c.decode("maxMemoryChars", &maxChars); err != nil {
		return nil, err
	}
	if maxCount < 0 || maxChars < 0 {
		return nil, bdpInvalid("memoriesOnly", "memory limits must be nonnegative")
	}
	m, err := s.memories(r)
	if err != nil {
		return nil, err
	}
	result, err := m.List(r.Context(), memoryops.ListRequest{})
	if err != nil {
		return nil, err
	}
	return struct {
		Context string `json:"context"`
	}{primememory.Render(result.Memories, compact, maxCount, maxChars)}, nil
}

func (s *Server) bdpComment(r *http.Request, c *bdpPkgCall) (any, error) {
	var target bdpRef
	var body string
	if err := c.decode("target", &target); err != nil {
		return nil, err
	}
	if err := c.decode("body", &body); err != nil {
		return nil, err
	}
	if !target.local(c.base) || target.Rev != "" || target.ID == "" {
		return nil, bdpInvalid("target", "supply a local id without a revision")
	}
	if strings.TrimSpace(body) == "" {
		return nil, bdpInvalid("body", "comment text cannot be blank")
	}
	author, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	if c.has("author") {
		if err := c.decode("author", &author); err != nil {
			return nil, err
		}
		if strings.TrimSpace(author) == "" {
			return nil, bdpInvalid("author", "empty author")
		}
	}
	commenter, err := s.commenter(r)
	if err != nil {
		return nil, err
	}
	result, err := commenter.AddComment(r.Context(), issueops.AddCommentRequest{IssueID: target.ID, Author: author, Text: body})
	if err != nil {
		return nil, err
	}
	comment := result.Comment
	return bdpCommentRep{
		ID:        bdpRepID{ID: comment.ID},
		Type:      "stdlib/comment",
		Body:      bdpCommentBody{Target: bdpRepID{ID: comment.IssueID}, Body: comment.Text, Author: comment.Author},
		CreatedAt: comment.CreatedAt.UTC(),
	}, nil
}

// bdpComments preserves the issue reader's order and the identity, author
// and original timestamp of each comment.
func (s *Server) bdpComments(r *http.Request, c *bdpPkgCall) (any, error) {
	details, err := s.bdpReadDetails(r, c, true)
	if err != nil {
		return nil, err
	}
	result := make([]bdpCommentRep, 0, len(details.Comments))
	for _, comment := range details.Comments {
		result = append(result, bdpCommentRep{
			ID:        bdpRepID{ID: comment.ID},
			Type:      "stdlib/comment",
			Body:      bdpCommentBody{Target: bdpRepID{ID: details.ID}, Body: comment.Text, Author: comment.Author},
			CreatedAt: comment.CreatedAt.UTC(),
		})
	}
	return result, nil
}

// Update reports one changed bit for the entire patch. It can attribute
// that change to exactly one label without a racy pre-read.
func (s *Server) bdpLabelEdit(r *http.Request, c *bdpPkgCall) (any, error) {
	var refs []bdpRef
	var labels []string
	if err := c.decode("refs", &refs); err != nil {
		return nil, err
	}
	if err := c.decode("labels", &labels); err != nil {
		return nil, err
	}
	if len(refs) != 1 || len(labels) != 1 {
		return nil, bdpFail("capability-not-supported", "supply exactly one issue and one label")
	}
	ref, label := refs[0], labels[0]
	if !ref.local(c.base) || ref.Rev != "" || ref.ID == "" {
		return nil, bdpInvalid("refs", "supply a local id without a revision")
	}
	if label == "" || strings.TrimSpace(label) != label || strings.Contains(label, ",") {
		return nil, bdpInvalid("labels", "supply one nonempty label")
	}
	actor, err := bdpActor(r)
	if err != nil {
		return nil, err
	}
	var patch issueops.IssuePatch
	change := "removed"
	if c.op.Path == "stdlib/label/add" {
		if strings.HasPrefix(label, "provides:") {
			return nil, bdpInvalid("labels", "provides: labels are reserved")
		}
		patch.Labels.Add = labels
		change = "added"
	} else {
		patch.Labels.Remove = labels
	}
	lifecycle, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	result, err := lifecycle.Update(r.Context(), issueops.UpdateRequest{Actor: actor, IssueID: ref.ID, Patch: patch})
	if err != nil {
		return nil, err
	}
	if !result.Changed {
		change = "unchanged"
	}
	return []map[string]any{{"target": bdpRepID{ID: result.Issue.ID}, "label": label, "change": change}}, nil
}

func (s *Server) bdpReadLabels(r *http.Request, c *bdpPkgCall) ([]string, error) {
	details, err := s.bdpReadDetails(r, c, false)
	if err != nil {
		return nil, err
	}
	if details.Labels == nil {
		return []string{}, nil
	}
	return details.Labels, nil
}

func (s *Server) bdpLabelList(r *http.Request, c *bdpPkgCall) (any, error) {
	return s.bdpReadLabels(r, c)
}

// Count labels over the same live resources as enumerate, in bounded pages
// with bulk label hydration instead of a separate Get per issue.
func (s *Server) bdpLabelListAll(r *http.Request, _ *bdpPkgCall) (any, error) {
	rd, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	limit := bdpMaxLimit
	req := issueops.ListRequest{
		AllFlag: true, IncludeAllTypes: true, SkipCounts: true,
		SortBy: string(orderCreated), Limit: &limit,
	}
	counts := make(map[string]int)
	for {
		page, err := rd.List(r.Context(), req)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			for _, label := range item.Labels {
				counts[label]++
			}
		}
		if !page.HasMore {
			break
		}
		if len(page.Items) == 0 {
			return nil, fmt.Errorf("label list: empty nonterminal page")
		}
		last := page.Items[len(page.Items)-1]
		req.AfterCreatedAt, req.AfterID = &last.CreatedAt, last.ID
	}
	type labelCount struct {
		Label string `json:"label"`
		Count int    `json:"count"`
	}
	result := make([]labelCount, 0, len(counts))
	for label, count := range counts {
		result = append(result, labelCount{Label: label, Count: count})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Label < result[j].Label })
	return result, nil
}

func (s *Server) bdpStatus(r *http.Request, c *bdpPkgCall) (any, error) {
	if len(c.args) != 0 {
		return nil, bdpFail("capability-not-supported", "only unfiltered workspace statistics are supported")
	}
	reporter, err := s.statsReporter(r)
	if err != nil {
		return nil, err
	}
	result, err := reporter.Stats(r.Context(), issueops.StatsRequest{})
	if err != nil {
		return nil, err
	}
	stats := result.Summary
	// Stats counts exact status labels on the durable plane. The pinned
	// flag and the graph's blocked count overlap those labels. Neither
	// can fill gaps left by custom or other unreported statuses.
	if stats.OpenIssues+stats.InProgressIssues+stats.ClosedIssues+stats.DeferredIssues != stats.TotalIssues {
		return nil, bdpFail("capability-not-supported", "status breakdown is incomplete for this workspace")
	}
	if stats.ReadyIssues == nil || stats.BlockedIssues == nil {
		return nil, bdpFail("internal-error", "workspace statistics omitted the blocking counts")
	}
	return map[string]any{
		"total":    stats.TotalIssues,
		"byStatus": map[string]int{"open": stats.OpenIssues, "in_progress": stats.InProgressIssues, "closed": stats.ClosedIssues, "deferred": stats.DeferredIssues},
		"ready":    *stats.ReadyIssues, "blocked": *stats.BlockedIssues, "pinned": stats.PinnedIssues,
		"epicsCloseable": stats.EpicsEligibleForClosure, "gates": stats.GateIssues, "templates": stats.TemplateIssues,
		"averageLeadTimeHours": stats.AverageLeadTime,
	}, nil
}

func bdpDependencyRequest(r *http.Request, c *bdpPkgCall) (issueops.DependencyEdge, string, error) {
	var req issueops.DependencyEdge
	for _, name := range []string{"source", "target"} {
		var ref bdpRef
		if err := c.decode(name, &ref); err != nil {
			return req, "", err
		}
		if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" || strings.HasPrefix(ref.ID, "external:") {
			return req, "", bdpInvalid(name, "supply a local issue id without a revision")
		}
		if name == "source" {
			req.IssueID = ref.ID
		} else {
			req.DependsOnID = ref.ID
		}
	}
	actor, err := bdpActorOr(r, "")
	return req, actor, err
}

func (s *Server) bdpDepAdd(r *http.Request, c *bdpPkgCall) (any, error) {
	if c.has("file") || c.has("noCycleCheck") {
		return nil, bdpFail("capability-not-supported", "only single edges with cycle checks are supported")
	}
	if c.has("type") {
		var kind string
		if err := c.decode("type", &kind); err != nil {
			return nil, err
		}
		if kind != string(issueops.DepBlocks) {
			return nil, bdpFail("capability-not-supported", "only blocks dependencies are supported")
		}
	}
	edge, actor, err := bdpDependencyRequest(r, c)
	if err != nil {
		return nil, err
	}
	edge.Type = issueops.DepBlocks
	editor, err := s.dependencyEditor(r)
	if err != nil {
		return nil, err
	}
	result, err := editor.AddDependencies(r.Context(), issueops.AddDependenciesRequest{Actor: actor, Edges: []issueops.DependencyEdge{edge}})
	if err != nil {
		return nil, err
	}
	if len(result.Added) != 1 || result.Added[0] != edge {
		return nil, fmt.Errorf("dependency editor returned a mismatched edge")
	}
	// Use the same natural key as the dependencies table, including on
	// idempotent adds. The actor of this call need not be the creator.
	id := bdpRepID{ID: depid.New(edge.IssueID, edge.DependsOnID)}
	endpoints := map[string]any{"source": bdpRepID{ID: edge.IssueID}, "target": bdpRepID{ID: edge.DependsOnID}}
	if c.op.Path == "stdlib/link" {
		endpoints["edge"], endpoints["type"] = id, "issue/Blocks"
		return endpoints, nil
	}
	return map[string]any{"id": id, "type": "issue/Blocks", "body": endpoints}, nil
}

func (s *Server) bdpDepRemove(r *http.Request, c *bdpPkgCall) (any, error) {
	edge, actor, err := bdpDependencyRequest(r, c)
	if err != nil {
		return nil, err
	}
	req := issueops.RemoveDependencyRequest{Actor: actor, IssueID: edge.IssueID, DependsOnID: edge.DependsOnID}
	editor, err := s.dependencyEditor(r)
	if err != nil {
		return nil, err
	}
	result, err := editor.RemoveDependency(r.Context(), req)
	if err != nil {
		return nil, err
	}
	// Like memory/forget, distinguish an absent resource from an
	// actual deletion. DeleteResult has no "removed" field.
	if !result.Removed {
		return nil, bdpFail("resource-not-found", "dependency not found")
	}
	return map[string]any{"cascaded": []bdpRepID{}, "dryRun": false}, nil
}

func (s *Server) bdpHeartbeat(r *http.Request, c *bdpPkgCall) (any, error) {
	if c.has("ttl") {
		return nil, bdpFail("capability-not-supported", "heartbeat does not accept a custom lease length on this route")
	}
	id, err := c.localID()
	if err != nil {
		return nil, err
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	// Resolve both roles before changing the lease. The catalog returns
	// the issue, not just the lease timestamps in HeartbeatResult.
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	h, err := s.heartbeater(r)
	if err != nil {
		return nil, err
	}
	result, err := h.Heartbeat(r.Context(), issueops.HeartbeatRequest{Actor: actor, IssueID: id})
	if err != nil {
		return nil, err
	}
	d, err := reader.Get(r.Context(), issueops.GetRequest{ID: id})
	if err != nil {
		return nil, err
	}
	if d.ID != result.IssueID || d.HeartbeatAt == nil || !d.HeartbeatAt.Equal(result.HeartbeatAt) ||
		d.LeaseExpiresAt == nil || !d.LeaseExpiresAt.Equal(result.LeaseExpiresAt) {
		return nil, errors.New("heartbeat succeeded but the lease changed before it could be read")
	}
	return bdpRepOf(&d.Issue), nil
}

func (s *Server) bdpSetState(r *http.Request, c *bdpPkgCall) (any, error) {
	var assignment, reason string
	if err := c.decode("assignment", &assignment); err != nil {
		return nil, err
	}
	dimension, value, ok := strings.Cut(assignment, "=")
	if !ok || dimension == "" || value == "" {
		return nil, bdpInvalid("assignment", "expected <dimension>=<value>")
	}
	if c.has("reason") {
		if err := c.decode("reason", &reason); err != nil {
			return nil, err
		}
	}
	actor, err := bdpActor(r)
	if err != nil {
		return nil, err
	}
	details, err := s.bdpReadDetails(r, c, false)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"issue": bdpRepID{ID: details.ID}, "dimension": dimension, "after": value}
	old, event := details.StateEvent(dimension, value, reason)
	if old != "" {
		result["before"] = old
	}
	if event == nil {
		return result, nil
	}
	lifecycle, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	// Match bd set-state's ordering and transaction boundaries. A failed
	// event must never change labels. The swap removes all competing values.
	created, err := lifecycle.Create(r.Context(), issueops.CreateRequest{
		Actor: actor, Issue: event, ParentID: details.ID,
	})
	if err != nil {
		return nil, err
	}
	_, err = lifecycle.Update(r.Context(), issueops.UpdateRequest{
		Actor: actor, IssueID: details.ID, AllowTemplate: true,
		Patch: issueops.IssuePatch{Labels: issueops.LabelPatch{
			RemovePrefixes: []string{dimension + ":"}, Add: []string{dimension + ":" + value},
		}},
	})
	if err != nil {
		return nil, err
	}
	result["event"] = bdpRepID{ID: created.Issue.ID}
	return result, nil
}

func (s *Server) bdpIssueState(r *http.Request, c *bdpPkgCall) (any, error) {
	var dimension string
	if err := c.decode("dimension", &dimension); err != nil {
		return nil, err
	}
	labels, err := s.bdpReadLabels(r, c)
	if err != nil {
		return nil, err
	}
	for _, label := range labels {
		if value, ok := strings.CutPrefix(label, dimension+":"); ok {
			return value, nil
		}
	}
	// The catalog returns non-null text. Match bd's empty lookup value.
	return "", nil
}

// bdpPackageOps is the operation table this server serves: Config's
// override when a test sets one, else bdpServedOps.
func (s *Server) bdpPackageOps() map[string]bdpPackageOp {
	if s.cfg.bdpOps != nil {
		return s.cfg.bdpOps
	}
	if cat := bdpCatalog(); cat.Pack == "core" {
		ops := map[string]bdpPackageOp{
			"core/create": (*Server).bdpCoreWrite,
			"core/update": (*Server).bdpCoreWrite,
			"core/delete": (*Server).bdpCoreWrite,
			"core/list":   (*Server).bdpCoreList,
		}
		for _, path := range []string{"beads-oss/human/list", "beads-oss/human/stats", "beads-oss/todo/list"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSQueues
			}
		}
		for _, path := range []string{"beads-oss/swarm/list", "beads-oss/swarm/status", "beads-oss/swarm/validate", "beads-oss/mergeSlot/check", "beads-oss/gate/show", "beads-oss/mol/lastActivity", "beads-oss/mol/stale", "beads-oss/mol/wisp/list"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSWorkflow
			}
		}
		for _, path := range []string{"beads-oss/conflicts/list", "beads-oss/conflicts/show"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSConflicts
			}
		}
		for _, path := range []string{"beads-oss/config/show", "beads-oss/backup/status", "beads-oss/repo/list", "beads-oss/info", "beads-oss/vc/status", "beads-oss/diff", "beads-oss/graph/check", "beads-oss/state/list", "beads-oss/statuses"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSDetails
			}
		}
		s.installOSSAdministration(ops)
		for member := range s.cfg.OSSWorkflowOps {
			if path := "beads-oss/" + member; cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSWorkflowOp
			}
		}
		for member, write := range s.cfg.OSSTrackerWrites {
			path := "beads-oss/synchronization/" + member
			if op := cat.Op(path); op != nil && !op.Safe && write != nil {
				ops[path] = (*Server).bdpOSSTrackerWrite
			}
		}
		for member, run := range s.cfg.OSSMaintenance {
			path := "beads-oss/" + member
			if op := cat.Op(path); op != nil && maintenanceMember(path) && run != nil {
				ops[path] = (*Server).bdpOSSMaintenance
			}
		}
		for member, read := range s.cfg.OSSTrackerReads {
			path := "beads-oss/synchronization/" + member
			if op := cat.Op(path); op != nil && op.Safe && read != nil {
				ops[path] = func(_ *Server, r *http.Request, _ *bdpPkgCall) (any, error) {
					result, err := read(r.Context())
					if err != nil {
						return nil, bdpFail("temporarily-unavailable", "tracker read unavailable")
					}
					return result, nil
				}
			}
		}
		if cat.Op("beads-oss/federation/listPeers") != nil {
			ops["beads-oss/federation/listPeers"] = (*Server).bdpDoltRemoteList
		}
		if cat.Op("beads-oss/dolt/remote/list") != nil {
			ops["beads-oss/dolt/remote/list"] = (*Server).bdpDoltRemoteList
		}
		if cat.Op("beads-oss/gate/resolve") != nil {
			ops["beads-oss/gate/resolve"] = (*Server).bdpOSSGateResolve
		}
		if cat.Op("beads-oss/mol/show") != nil {
			ops["beads-oss/mol/show"] = (*Server).bdpOSSMolShow
		}
		for _, path := range []string{"beads-oss/label/propagate", "beads-oss/label/rename"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSLabel
			}
		}
		for _, path := range []string{"beads-oss/human/respond", "beads-oss/human/dismiss"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSAnswerHuman
			}
		}
		if cat.Op("beads-oss/branch") != nil {
			ops["beads-oss/branch"] = (*Server).bdpOSSBranch
		}
		if cat.Op("beads-oss/config/setMany") != nil {
			ops["beads-oss/config/setMany"] = (*Server).bdpOSSSetMany
		}
		for _, path := range []string{"beads-oss/todo/add", "beads-oss/todo/done"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSTodoWrite
			}
		}
		for _, path := range []string{"beads-oss/duplicate", "beads-oss/supersede"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSReplaceIssue
			}
		}
		for _, path := range []string{"beads-oss/mergeSlot/create", "beads-oss/mergeSlot/acquire", "beads-oss/mergeSlot/release"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpOSSMergeSlot
			}
		}
		if cat.Op("beads-oss/ship") != nil {
			ops["beads-oss/ship"] = (*Server).bdpOSSShip
		}
		if cat.Op("beads-oss/swarm/create") != nil {
			ops["beads-oss/swarm/create"] = (*Server).bdpOSSSwarmCreate
		}
		if cat.Op("beads-oss/provenance/record") != nil {
			ops["beads-oss/provenance/record"] = (*Server).bdpProvenanceRecord
		}
		if cat.Op("beads-oss/provenance/log") != nil {
			ops["beads-oss/provenance/log"] = (*Server).bdpProvenanceLog
		}
		if cat.Op("beads-oss/provenance/byRef") != nil {
			ops["beads-oss/provenance/byRef"] = (*Server).bdpProvenanceByRef
		}
		if cat.Op("stdlib/graph") != nil {
			ops["stdlib/graph"] = (*Server).bdpStdlibGraph
		}
		for _, path := range []string{"stdlib/query", "stdlib/count", "stdlib/search"} {
			if cat.Op(path) != nil {
				ops[path] = (*Server).bdpStdlibRead
			}
		}
		return ops
	}
	if cat := bdpCatalog(); cat.Pack == "proposed" {
		ops := map[string]bdpPackageOp{
			"stdlib/createGraph":     (*Server).bdpCreateGraph,
			"issue/purge":            (*Server).bdpLifecycleSweep,
			"issue/recomputeBlocked": (*Server).bdpBlockedMaintenance,
			"stdlib/delete":          (*Server).bdpLifecycleDelete,
			"memory/remember":        (*Server).bdpStoreMemory,
			"issue/gate/list":        (*Server).bdpGateRows,
			"issue/gate/addWaiter":   (*Server).bdpGateAction,
			"issue/gate/create":      (*Server).bdpCreateGate,
			"memory/prime":           (*Server).bdpPrime,
			"issue/ready":            (*Server).bdpDesiredRead,
			"issue/orphans":          (*Server).bdpDesiredRead,
			"issue/create":           (*Server).bdpCreateOne,
			"issue/update":           (*Server).bdpProposedUpdate,
		}
		for path, fn := range bdpServedOps {
			// These legacy implementations have different parameters or
			// result types. In particular, reclaim must never ignore a filter.
			switch path {
			case "issue/mol/current":
				continue
			}
			if cat.Op(path) != nil {
				ops[path] = fn
			}
		}
		ops["stdlib/list"] = (*Server).bdpProposedList
		return ops
	}
	return bdpServedOps
}

// bdpCatalog is the catalog the call layer serves. A vendored catalog that
// does not load is a build defect, caught by bdpcatalog's own tests.
func bdpCatalog() *bdpcatalog.Catalog {
	c, err := bdpcatalog.Runtime()
	if err != nil {
		panic("httpapi: the vendored package catalog does not load: " + err.Error())
	}
	return c
}

// reflectedBindings is shared by the router and discovery. Use only mounted
// Go implementations. Multiple forms retain their own typed package paths.
// Never infer a write operation from an ambiguous binding or catalog order.
func (s *Server) reflectedBindings() []ReflectedCommand {
	if len(s.cfg.ReflectedCommands) == 0 || bdpCatalog().Pack == "core" {
		return nil
	}
	bindings := map[string][]string{}
	ops := s.bdpPackageOps()
	catalog := bdpCatalog()
	for _, op := range catalog.Ops() {
		if ops[op.Path] != nil && op.CLI != "" {
			bindings["bd "+op.CLI] = append(bindings["bd "+op.CLI], op.Path)
			if catalog.Pack == "proposed" {
				for _, alias := range op.CLIAliases {
					path := "bd " + strings.ReplaceAll(strings.Trim(alias, "/"), "/", " ")
					bindings[path] = append(bindings[path], op.Path)
				}
			}
		}
	}
	primary := map[string]string{"bd create": "issue/createOne", "bd dep add": "issue/dep/add", "bd show": "issue/show", "bd memories": "memory/listValues", "bd prune": "issue/prunePreview", "bd purge": "issue/purgePreview"}
	rows := append([]ReflectedCommand(nil), s.cfg.ReflectedCommands...)
	for i := range rows {
		c := &rows[i]
		c.Binding = ""
		c.Operations = nil
		if catalog.Pack == "proposed" {
			// The old projection's primary routes don't describe this catalog.
			// A native command alone does not make a remote operation available.
			c.Operations = bindings[c.Path]
			if len(c.Operations) == 1 {
				c.Binding = c.Operations[0]
				c.Status, c.Runnable, c.Implemented = "projected", true, true
			} else if c.Runnable {
				c.Status, c.Implemented = "unavailable", false
			}
			continue
		}
		if !c.Implemented || c.Status != "projected" || !c.Runnable {
			continue
		}
		c.Operations = bindings[c.Path]
		for _, op := range c.Operations {
			if want := primary[c.Path]; op == want || (want == "" && len(c.Operations) == 1) {
				c.Binding = op
				break
			}
		}
	}
	return rows
}

func (s *Server) operationCatalog() *bdpcatalog.Catalog {
	if s.cfg.genericCore != nil {
		return s.cfg.genericCore
	}
	return bdpCatalog()
}

// bdpPackageMounts are one mount per served catalog operation, in the
// catalog's order. An implementation the catalog does not declare is a
// build defect.
func (s *Server) bdpPackageMounts() []mount {
	cat := s.operationCatalog()
	ops := s.bdpPackageOps()
	var out []mount
	if s.offersWorkspaceImport() {
		name := "bdpCall:" + importMemberID
		out = append(out, mount{pattern: "POST " + BDPMountPath + "/" + importMemberID + "/-/call", bdpOp: name, handler: s.bdpRoute(name, s.bdpNotOffered("core/import requires POST /-/import"))})
	}
	if s.offersWorkspaceExport() {
		name := "bdpCall:" + exportMemberID
		out = append(out, mount{pattern: "POST " + BDPMountPath + "/" + exportMemberID + "/-/call", bdpOp: name, handler: s.bdpRoute(name, s.bdpNotOffered("core/export requires GET"))})
	}
	for _, m := range s.installedResources() {
		name := "bdpShow:" + m.id
		out = append(out, mount{pattern: "GET " + BDPMountPath + "/" + m.id, bdpOp: name, handler: s.bdpRoute(name, func(w http.ResponseWriter, r *http.Request) {
			s.bdpCoreShow(w, r, m.member)
		})})
	}
	for _, m := range s.cfg.domainOps {
		get, call := "bdpShow:"+m.id, "bdpCall:"+m.id
		out = append(out, mount{pattern: "GET " + BDPMountPath + "/" + m.id, bdpOp: get, handler: s.bdpRoute(get, func(w http.ResponseWriter, r *http.Request) { s.bdpCoreShow(w, r, m.member) })}, mount{pattern: "POST " + BDPMountPath + "/" + m.id + "/-/call", bdpOp: call, handler: s.bdpRoute(call, s.domainCall(m))})
	}
	for _, op := range cat.Ops() {
		if !s.ossTrackerInstalled(op.Path) {
			continue
		}
		address := bdpPackagePrefix + op.Path
		if cat.Pack == "core" {
			address = op.InstalledID
			name := "bdpShow:" + address
			out = append(out, mount{pattern: "GET " + BDPMountPath + "/" + address, bdpOp: name, handler: s.bdpRoute(name, func(w http.ResponseWriter, r *http.Request) {
				s.bdpCoreShow(w, r, op.Member)
			})})
			// Core show is reflected, but its sole binding is the target GET.
			if op.Path == "core/show" {
				name := "bdpCall:" + address
				out = append(out, mount{pattern: "POST " + BDPMountPath + "/" + address + "/-/call", bdpOp: name, handler: s.bdpRoute(name, s.bdpNotOffered("core/show requires GET"))})
				continue
			}
		}
		if ops[op.Path] == nil {
			continue
		}
		name := "bdpCall:" + address
		out = append(out, mount{
			pattern: "POST " + BDPMountPath + "/" + address + "/-/call",
			handler: s.bdpRoute(name, s.bdpPackageCall(op)),
			bdpOp:   name,
		})
	}
	// Reflected member names are first-class BDP call addresses. Bind the
	// original operation so validation, dispatch, attribution and write policy
	// are identical to the canonical route. No command-line execution.
	for _, cmd := range s.reflectedBindings() {
		if cmd.Binding == "" {
			continue
		}
		path := bdpPackagePrefix + strings.ReplaceAll(cmd.Path, " ", "/")
		name := "bdpCall:" + path
		out = append(out, mount{pattern: "POST " + BDPMountPath + "/" + path + "/-/call", handler: s.bdpRoute(name, s.bdpPackageCall(cat.Op(cmd.Binding))), bdpOp: name})
	}
	var stray []string
	for path := range ops {
		if cat.Op(path) == nil {
			stray = append(stray, path)
		}
	}
	if len(stray) > 0 {
		sort.Strings(stray)
		panic("httpapi: BDP operations the catalog does not declare: " + strings.Join(stray, ", "))
	}
	return out
}

// bdpPkgCall is one bound call: the operation and its arguments by name, each
// valid for its parameter's type.
type bdpPkgCall struct {
	op   *bdpcatalog.Operation
	args map[string]json.RawMessage
	// order is the argument names as the caller gave them.
	order []string
	// base is the scope's base URL as this request reached it.
	base string
}

// has reports whether the caller gave the argument.
func (c *bdpPkgCall) has(name string) bool {
	_, ok := c.args[name]
	return ok
}

// raw is the argument's JSON, or nil.
func (c *bdpPkgCall) raw(name string) json.RawMessage { return c.args[name] }

// decode unmarshals the argument into v; an absent argument leaves v alone.
func (c *bdpPkgCall) decode(name string, v any) error {
	raw, ok := c.args[name]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return bdpInvalid(name, "%v", err)
	}
	return nil
}

// with is a copy of the call on op, with the arguments replaced.
func (c *bdpPkgCall) with(op *bdpcatalog.Operation, args map[string]json.RawMessage, order []string) *bdpPkgCall {
	return &bdpPkgCall{op: op, args: args, order: order, base: c.base}
}

// bdpPackageCall answers POST /v-bdp/sys/packages/<path>/-/call for op.
func (s *Server) bdpPackageCall(op *bdpcatalog.Operation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.GenericReads != nil && op.Path != "core/list" && !(s.cfg.GenericWrites && (op.Path == "core/create" || op.Path == "core/update" || op.Path == "core/delete")) {
			s.failBDPUnsupported(w, r, "operation unavailable in isolated generic workspace")
			return
		}
		if !s.validCallMedia(w, r) {
			return
		}
		req, ok := s.bdpReadCallRequest(w, r, maxBDPCallBodyBytes)
		if !ok {
			return
		}
		if op.Path == "stdlib/batch" {
			if err := bdpBatchArgumentNames(req.Arguments["items"]); err != nil {
				s.failBDP(w, r, "malformed-request", err.Error())
				return
			}
		}
		call, problem := bdpBind(op, req, bdpBase(r))
		if problem != "" {
			s.failBDP(w, r, "invalid-parameter", problem)
			return
		}
		if !op.Safe && strings.HasPrefix(op.Path, "beads-oss/") && s.cfg.OSSWriteFrozen != nil && s.cfg.OSSWriteFrozen() {
			s.failBDP(w, r, "forbidden", "workspace migration freeze")
			return
		}
		// Bind before checking replay support so an invalid argument is
		// always a bare 400. No split-profile member offers durable keys.
		if req.IdempotencyKey != "" && bdpCatalog().Pack == "core" {
			s.failBDPUnsupported(w, r, "idempotencyKey is not supported by this operation")
			return
		}
		format := "application/json"
		if bdpCatalog().Pack == "core" {
			w.Header().Add("Vary", "Accept")
			var offers []string
			for _, f := range op.ResponseFormat {
				offers = append(offers, "application/"+f)
			}
			if s.usesSnapshotCore() && op.Path == "core/list" {
				format = rc7ReadFormat(r, true)
			} else {
				format = bdpCollectionFormat(r.Header.Values("Accept"), offers...)
			}
			if format == "" {
				s.failBDP(w, r, "not-acceptable", "no acceptable response format for "+op.Path)
				return
			}
		}
		// Validate the request first. Unsupported guards must not allocate
		// a call ID, enter keyed replay or reach any type-specific handler.
		if (op.Path == "core/update" || op.Path == "core/delete") && call.has("ifRevision") {
			s.failBDPUnsupported(w, r, "ifRevision is unavailable on this unversioned scope")
			return
		}
		if op.Authority == "urn:beads:proposed:"+op.Package {
			w.Header().Set("X-Beads-Proposed-SHA256", op.Revision)
		}
		if !op.Safe && req.IdempotencyKey != "" {
			s.bdpPackageWrite(w, r, req, call)
			return
		}
		value, err := s.bdpInvoke(req.attach(r), call)
		s.bdpAnswerFormat(w, r, req, value, err, format)
	}
}

// BatchItem embeds another arguments object. Check its keys before the
// schema validator converts the items to maps. Leave item types to bdpBind.
func bdpBatchArgumentNames(raw json.RawMessage) error {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	for i, item := range items {
		if len(item) == 0 || item[0] != '{' {
			continue
		}
		fields, _, err := bdpObjectFields(item)
		if err != nil {
			return fmt.Errorf("items[%d]: %w", i, err)
		}
		if _, _, err := bdpObjectFields(fields["arguments"]); err != nil {
			return fmt.Errorf("items[%d].arguments: %w", i, err)
		}
	}
	return nil
}

// bdpBind binds a Request's arguments to op's parameters. A non-empty problem
// is why the call cannot run.
func bdpBind(op *bdpcatalog.Operation, req bdpCallRequest, base string) (*bdpPkgCall, string) {
	call := &bdpPkgCall{op: op, args: req.Arguments, order: req.order, base: base}
	for _, name := range req.order {
		p := op.Param(name)
		if p == nil {
			return nil, fmt.Sprintf("%s declares no parameter %q", op.Path, name)
		}
		value := req.Arguments[name]
		if err := op.Validate(p, value); err != nil {
			return nil, fmt.Sprintf("argument %q is not a %s: %v", name, p.Type, err)
		}
		// Reject an out-of-range request before assigning a call ID.
		// Only execution can detect overflow of an unbounded result.
		if name == "limit" && op.Authority == "https://pkg.gastownhall.dev/stdlib" {
			var limit int
			if json.Unmarshal(value, &limit) != nil || limit < 1 {
				return nil, "limit must be positive"
			}
		}
		if op.Path == "stdlib/graph" && name == "depth" {
			var depth int
			if json.Unmarshal(value, &depth) != nil || depth < 0 {
				return nil, "depth: expected a nonnegative integer"
			}
		}
		if op.Path == "core/list" && name == "limit" {
			var limit int
			if json.Unmarshal(value, &limit) != nil || limit < 0 || limit > bdpcatalog.CoreListMaxLimit {
				return nil, fmt.Sprintf("limit: want 0 through %d", bdpcatalog.CoreListMaxLimit)
			}
		}
		if p.Type == "Scope" {
			if problem := bdpLocalScope(name, value, base); problem != "" {
				return nil, problem
			}
		}
	}
	for _, p := range op.Params {
		if p.Required && !call.has(p.Name) {
			return nil, fmt.Sprintf("%s requires argument %q", op.Path, p.Name)
		}
	}
	if op.Path == "core/update" && op.Authority == bdpcatalog.SnapshotCoreURI {
		var absent, upsert bool
		if call.decode("ifAbsent", &absent) != nil || call.decode("upsert", &upsert) != nil {
			return nil, "invalid update guard"
		}
		if absent && (!upsert || call.has("precondition") || call.has("ifRevision")) {
			return nil, "ifAbsent requires upsert and excludes ifRevision and precondition"
		}
	}
	return call, ""
}

// bdpLocalScope accepts a Scope that names this scope: Scope's `null` arm,
// or this scope's own base URL. bd serve hosts one scope and forwards to
// none, so any other scope is a value it cannot honor (invalid-parameter).
func bdpLocalScope(name string, value json.RawMessage, base string) string {
	if string(value) == "null" {
		return ""
	}
	var url string
	if json.Unmarshal(value, &url) == nil && strings.TrimSuffix(url, "/") == base {
		return ""
	}
	return fmt.Sprintf("argument %q: this scope answers only for itself (null, or %s), not %s", name, base, value)
}

// bdpRef is a ref<T> on the wire: core.lumen#ResourceId.
type bdpRef struct {
	Scope json.RawMessage `json:"scope,omitempty"`
	ID    string          `json:"id"`
	Rev   string          `json:"rev,omitempty"`
}

// local reports whether the ref names a resource in this scope.
func (ref bdpRef) local(base string) bool {
	return len(ref.Scope) == 0 || bdpLocalScope("ref", ref.Scope, base) == ""
}

// bdpFaultError is an error an implementation raises with its Core code.
type bdpFaultError struct {
	code   string
	detail string
	// v0 is the v0 problem the fault stands for, when there is one.
	v0 json.RawMessage
}

func (e *bdpFaultError) Error() string { return e.code + ": " + e.detail }

// bdpFail is an implementation's fault at a Core code.
func bdpFail(code, format string, args ...any) error {
	if _, ok := bdpCodes[code]; !ok {
		panic("httpapi: undeclared BDP problem code " + code)
	}
	return &bdpFaultError{code: code, detail: fmt.Sprintf(format, args...)}
}

// bdpInvalid is invalid-parameter naming the argument.
func bdpInvalid(name, format string, args ...any) error {
	return bdpFail("invalid-parameter", "argument %q: %s", name, fmt.Sprintf(format, args...))
}

// bdpClassify maps an implementation's error to a Core Problem.
//
// A *bdpFaultError carries its own code. A domain error is mapped by what it
// means in Core's register (core.lumen#ProblemCode, Appendix D.8):
//
//   - a miss is resource-not-found (404);
//   - an occupied or retired id on create is identity-taken (409);
//   - a request the domain finds invalid is invalid-parameter (400);
//   - a stale revision guard is revision-mismatch (412), a stale status or
//     assignee guard precondition-failed (412);
//   - a dependency that would close a cycle, or depend on itself, breaks the
//     type's `acyclic` constraint: validation-failed (400);
//   - a second edge between one pair is identity-taken: a Dependency is
//     unique per (source, target) (issue.lumen §1.2).
//
// A refusal because of the issue's state, not a guard the caller sent (a
// blocked or open-child close, a claim of a claimed issue, a template, a
// pinned issue, another actor's claim), is not a Problem at all: it is the
// operation's own failure (bdpStateRefusal), answered by the caller of this
// function in its own shape.
//
// Anything else is the off-surface 5xx band, as bdpFaultCode maps it.
func bdpClassify(err error) (status int, problem bdpV0Upstream) {
	var fe *bdpFaultError
	if errors.As(err, &fe) {
		return bdpProblemFor(fe.code, fe.detail, fe.v0)
	}
	v0 := ClassifyError(err)
	var v0raw json.RawMessage
	if v0.Problem.Code != string(CodeInternal) {
		v0raw, _ = json.Marshal(v0.Problem)
	}
	code := ""
	switch {
	case errors.Is(err, storage.ErrNotFound), errors.Is(err, sql.ErrNoRows),
		errors.Is(err, issueops.ErrDependencySourceNotFound), errors.Is(err, issueops.ErrDependencyTargetNotFound):
		code = "resource-not-found"
	case errors.Is(err, issueops.ErrAlreadyExists), errors.Is(err, issueops.ErrIdempotencyExpired):
		code = "identity-taken"
	case errors.Is(err, issueops.ErrVersionMismatch):
		code = "revision-mismatch"
	case errors.Is(err, issueops.ErrStatusMismatch), errors.Is(err, issueops.ErrAssigneeMismatch):
		code = "precondition-failed"
	case errors.Is(err, issueops.ErrDependencyCycle), errors.Is(err, issueops.ErrSelfDependency):
		code = "validation-failed"
	case errors.Is(err, issueops.ErrDependentsOutsideRequest):
		// OPEN(core): bd refuses to delete an issue other issues depend on,
		// unless forced. Core's nearest is a delete restricted by a
		// dependent, referential-integrity (409); bd's dependencies are not
		// Core relationships yet (asdesired, the dependency pass).
		return bdpProblemFor("referential-integrity", err.Error(), nil)
	case errors.Is(err, issueops.ErrValidation), errors.Is(err, issueops.ErrPrefixMismatch):
		// A validation error's text is the domain's account of the caller's
		// own input, the detail v0 also surfaces for it.
		return bdpProblemFor("invalid-parameter", err.Error(), v0raw)
	}
	detail := ""
	if v0.Problem.Detail != nil {
		detail = *v0.Problem.Detail
	}
	if code != "" {
		return bdpProblemFor(code, detail, v0raw)
	}
	st, c := bdpFaultCode(v0.Problem.Status)
	return st, bdpV0Upstream{
		bdpProblem: bdpProblem{
			Type: bdpProblemTypePrefix + c, Title: bdpCodes[c].title, Status: st,
			Code: c, Retry: bdpRetry(st), Detail: detail,
		},
		V0: v0raw,
	}
}

// bdpFailureError is an operation's own failure: bd refused the write
// because of the issue's state, not because a guard the caller sent failed
// (asdesired, "A refusal because of the issue's state is the operation's own
// failure, not 412"). Code is the failure code; V0 is bd's own problem.
//
// OPEN(core): failure codes pending #638. Where each operation declares its
// failure codes is gastownhall/bdp#638's ruling (with #672). Until then the
// code is bd's v0 code kebab-cased (`not_closable` is `not-closable`,
// `template_read_only` is `template-read-only`).
type bdpFailureError struct {
	Code   string          `json:"code"`
	Detail string          `json:"detail,omitempty"`
	V0     json.RawMessage `json:"v0,omitempty"`
}

// bdpStateRefusal reads err as a state refusal: a domain error bd answers
// on /v0 with a 409 that no Core code above claims (bdpClassify). It is nil
// for any other error.
func bdpStateRefusal(err error) *bdpFailureError {
	var fe *bdpFaultError
	if err == nil || errors.As(err, &fe) {
		return nil
	}
	switch {
	case errors.Is(err, issueops.ErrAlreadyExists), errors.Is(err, issueops.ErrIdempotencyExpired),
		errors.Is(err, issueops.ErrVersionMismatch), errors.Is(err, issueops.ErrStatusMismatch),
		errors.Is(err, issueops.ErrAssigneeMismatch), errors.Is(err, issueops.ErrDependentsOutsideRequest):
		return nil
	}
	v0 := ClassifyError(err)
	if v0.Problem.Status != http.StatusConflict || v0.Problem.Code == "" {
		return nil
	}
	raw, _ := json.Marshal(v0.Problem)
	out := &bdpFailureError{Code: strings.ReplaceAll(v0.Problem.Code, "_", "-"), V0: raw}
	if v0.Problem.Detail != nil {
		out.Detail = *v0.Problem.Detail
	}
	return out
}

// bdpProblemFor is the Problem at a declared Core code.
func bdpProblemFor(code, detail string, v0 json.RawMessage) (int, bdpV0Upstream) {
	c, ok := bdpCodes[code]
	if !ok {
		panic("httpapi: undeclared BDP problem code " + code)
	}
	return c.status, bdpV0Upstream{
		bdpProblem: bdpProblem{
			Type: bdpProblemTypePrefix + code, Title: c.title, Status: c.status,
			Code: code, Retry: bdpRetry(c.status), Detail: detail,
		},
		V0: v0,
	}
}

// bdpAnswer writes the Reply for an implementation's result.
func (s *Server) bdpAnswer(w http.ResponseWriter, r *http.Request, req bdpCallRequest, value any, err error) {
	s.bdpAnswerFormat(w, r, req, value, err, "application/json")
}

func (s *Server) bdpAnswerFormat(w http.ResponseWriter, r *http.Request, req bdpCallRequest, value any, err error, format string) {
	rec := requestInfo(r.Context())
	callID := bdpNewCallID()
	reply := bdpReply{Cause: req.CausedBy, CallID: callID}
	if reply.Cause == "" {
		reply.Cause = callID
	}
	status := http.StatusOK
	if err == nil {
		if annotated, ok := value.(bdpAnnotatedResult); ok {
			reply.Metadata = annotated.Metadata
			value = annotated.Value
		}
		raw, merr := json.Marshal(value)
		if merr != nil {
			reply.Metadata = nil
			err = fmt.Errorf("marshaling the answer: %w", merr)
		} else {
			reply.Outcome = bdpSuccess{Kind: "success", Value: raw}
		}
	}
	if failure := bdpStateRefusal(err); failure != nil {
		// The operation's own "no": call's 409, its Reply a failure.
		status = http.StatusConflict
		rec.code = Code(failure.Code)
		reply.Outcome = bdpPkgFailure{Kind: "failure", Error: *failure}
	} else if err != nil {
		var problem bdpV0Upstream
		status, problem = bdpClassify(err)
		rec.code = Code(problem.Code)
		reply.Outcome = bdpPkgFault{Kind: "fault", Problem: problem}
	}
	if s.usesSnapshotCore() && format != "application/json" {
		if success, ok := reply.Outcome.(bdpSuccess); ok {
			s.writeReadTransfer(w, r, format, reply, success.Value)
			return
		}
		// Failed invocations retain the ordinary JSON Reply and status.
		format = "application/json"
	}
	if format == "application/jsonl" {
		// Only LF-terminated records are items. The final Reply is the
		// unterminated tail, including for empty arrays and late faults.
		var buf bytes.Buffer
		if success, ok := reply.Outcome.(bdpSuccess); ok {
			var rows []json.RawMessage
			if json.Unmarshal(success.Value, &rows) != nil || rows == nil {
				rec.code = "temporarily-unavailable"
				_, problem := bdpClassify(bdpFail("temporarily-unavailable", "expected an array for a streamed operation"))
				reply.Outcome = bdpPkgFault{Kind: "fault", Problem: problem}
			} else {
				for _, row := range rows {
					buf.Write(row)
					buf.WriteByte('\n')
				}
				reply.Outcome = bdpSuccess{Kind: "success", Value: json.RawMessage("null")}
			}
		}
		tail, marshalErr := json.Marshal(reply)
		if marshalErr != nil {
			s.failBDP(w, r, "temporarily-unavailable", "cannot encode terminal Reply")
			return
		}
		buf.Write(tail)
		w.Header().Set("Content-Type", format)
		w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(reply)
}

// bdpAnnotatedResult carries Core Reply.metadata separately from the declared
// success value. Per-call effects do not belong to a resource's body or metadata.
type bdpAnnotatedResult struct {
	Value    any
	Metadata map[string]any
}

// bdpPkgFault is a fault outcome whose Problem carries a v0 problem only when
// there is one.
type bdpPkgFault struct {
	Kind    string        `json:"kind"`
	Problem bdpV0Upstream `json:"problem"`
}

// bdpPkgFailure is a failure outcome: the operation's own declared "no".
type bdpPkgFailure struct {
	Kind  string          `json:"kind"`
	Error bdpFailureError `json:"error"`
}

// bdpRefProblem is the Problem a per-ref outcome carries (UpdateOutcome's,
// DeleteOutcome's `problem`) for an error.
func bdpRefProblem(err error) bdpV0Upstream {
	_, p := bdpClassify(err)
	return p
}

// stdlib/types lists the resource types this scope hosts. Keep the custom
// refinements in configuration order, as bd types displays them.
func (s *Server) bdpTypes(r *http.Request, c *bdpPkgCall) (any, error) {
	var sections bool
	if err := c.decode("sections", &sections); err != nil {
		return nil, err
	}
	if sections {
		return nil, bdpInvalid("sections", "TypeSummary cannot represent required sections")
	}
	custom, err := s.bdpCustomTypes(r)
	if err != nil {
		return nil, err
	}
	type summary struct {
		Type       string   `json:"type"`
		Supertypes []string `json:"supertypes,omitempty"`
	}
	rows := []summary{{Type: bdpIssueRootType}}
	var names []string
	for name := range bdpIssueSubtypes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range custom {
		path := bdpIssueTypePath(name)
		word, err := bdpIssueTypeFromPath(path)
		if err != nil || name == "" || string(word) != name || word.IsBuiltIn() || strings.ContainsAny(name, "\t\r\n") {
			return nil, bdpFail("capability-not-supported", "custom type %q has no distinct lossless issue path", name)
		}
		names = append(names, name)
	}
	for _, name := range names {
		path := bdpIssueTypePath(name)
		rows = append(rows, summary{Type: path, Supertypes: bdpSupertypes(path)})
	}
	return rows, nil
}

func (s *Server) bdpCustomTypes(r *http.Request) ([]string, error) {
	ctx := r.Context()
	if s.provider == nil {
		if s.cfg.CustomTypes == nil {
			return nil, bdpFail("capability-not-supported", "custom type lookup unavailable")
		}
		return s.cfg.CustomTypes(ctx)
	}
	var names []string
	err := s.WithUOW(ctx, requestInfo(ctx), func(uw uow.UnitOfWork) error {
		cfg := uw.ConfigUseCase()
		if cfg == nil {
			return bdpFail("capability-not-supported", "custom type lookup unavailable")
		}
		var err error
		names, err = cfg.GetCustomTypes(ctx)
		return err
	})
	return names, err
}

func (s *Server) bdpStatuses(r *http.Request, _ *bdpPkgCall) (any, error) {
	ctx := r.Context()
	var statuses []types.CustomStatus
	var err error
	if s.provider == nil {
		if s.cfg.CustomStatuses == nil {
			return nil, bdpFail("capability-not-supported", "custom status lookup unavailable")
		}
		statuses, err = s.cfg.CustomStatuses(ctx)
	} else {
		err = s.WithUOW(ctx, requestInfo(ctx), func(uw uow.UnitOfWork) error {
			cfg := uw.ConfigUseCase()
			if cfg == nil {
				return bdpFail("capability-not-supported", "custom status lookup unavailable")
			}
			var e error
			statuses, e = cfg.GetCustomStatuses(ctx)
			return e
		})
	}
	if statuses == nil {
		statuses = []types.CustomStatus{}
	}
	return statuses, err
}

func (s *Server) bdpGateRows(r *http.Request, c *bdpPkgCall) (any, error) {
	q, err := s.querier(r)
	if err != nil {
		return nil, err
	}
	if c.op.Path == "issue/gate/list" {
		if c.has("ref") {
			return nil, bdpInvalid("ref", "scoped gate listing is unavailable")
		}
		limit := 50
		if err := c.decode("limit", &limit); err != nil || limit < 0 {
			return nil, bdpInvalid("limit", "expected a nonnegative integer")
		}
		var predicate bdpResourcePredicate
		if c.has("where") {
			predicate, err = parseResourcePredicate(c.raw("where"))
			if err != nil {
				return nil, err
			}
		}
		// Filtering must precede the limit. A template or closed gate cannot
		// displace a live gate from an inspection page.
		gates, err := issueops.ListGates(r.Context(), q, issueops.GateListRequest{All: true})
		if err != nil {
			return nil, err
		}
		out := make([]bdpIssueRep, 0, len(gates))
		for _, gate := range gates {
			rep := proposedIssueRep(gate)
			if predicate != nil {
				fields, err := bdpGeneric(rep)
				if err != nil {
					return nil, err
				}
				if !predicate(fields) {
					continue
				}
			}
			out = append(out, rep)
			if len(out) == limit {
				break
			}
		}
		return out, nil
	}
	req := issueops.GateListRequest{}
	switch c.op.Path {
	case "issue/gate/open":
		req.Limit = 50
	case "issue/gate/inspect":
		req.Limit = 100
		req.ExcludeTemplates = true
	}
	if err := c.decode("limit", &req.Limit); err != nil {
		return nil, err
	}
	if err := c.decode("all", &req.All); err != nil {
		return nil, err
	}
	rows, err := issueops.ListGates(r.Context(), q, req)
	if rows == nil {
		rows = []*types.Issue{}
	}
	return rows, err
}

func (s *Server) bdpGateResource(r *http.Request, c *bdpPkgCall, name string) (*issueops.IssueDetails, error) {
	id, err := c.desiredReadID(name)
	if err != nil {
		return nil, err
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	return reader.Get(r.Context(), issueops.GetRequest{ID: id})
}

// Resolve is a guarded status update. Never send an arbitrary issue through
// the gate path, even if it changed between the predicate read and the close.
func (s *Server) bdpResolveGate(r *http.Request, c *bdpPkgCall) (any, error) {
	for k := range c.args {
		switch k {
		case "refs", "status", "precondition":
		default:
			return nil, bdpInvalid(k, "unsupported guarded update parameter")
		}
	}
	var status string
	if err := c.decode("status", &status); err != nil || status != "closed" {
		return nil, bdpInvalid("status", "guarded update only supports closing a gate")
	}
	filter, err := bdpParseFilter("precondition", c.raw("precondition"))
	if err != nil {
		return nil, err
	}
	if len(filter) != 1 || filter[0].kind != "compare" || filter[0].op != "eq" || len(filter[0].field) != 1 || filter[0].field[0] != "type" || filter[0].value != "issue/gate" {
		return nil, bdpInvalid("precondition", "expected type equal to issue/gate")
	}
	id, err := c.writeID()
	if err != nil {
		return nil, err
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	row, err := reader.Get(r.Context(), issueops.GetRequest{ID: id})
	if err != nil {
		return nil, err
	}
	if row.ID != id || row.IssueType != "gate" {
		return nil, bdpFail("precondition-failed", "expected a gate")
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	version := row.RowVersion
	res, err := lc.Close(r.Context(), issueops.CloseRequest{IssueID: id, Actor: actor, ExpectedVersion: &version})
	if err != nil {
		return nil, err
	}
	return []any{map[string]any{"ref": bdpRepID{ID: id}, "status": "updated", "resource": proposedIssueRep(res.Issue)}}, nil
}

func (s *Server) bdpGateAction(r *http.Request, c *bdpPkgCall) (any, error) {
	name := "ref"
	if c.op.Path == "issue/gate/addWaiter" {
		name = "gate"
	}
	d, err := s.bdpGateResource(r, c, name)
	if err != nil {
		return nil, err
	}
	if d.IssueType != "gate" {
		return nil, bdpInvalid(name, "expected a gate")
	}
	if c.op.Path == "issue/gate/show" {
		return &d.Issue, nil
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	if c.op.Path == "issue/gate/resolve" {
		var reason string
		if err := c.decode("reason", &reason); err != nil {
			return nil, err
		}
		res, err := lc.Close(r.Context(), issueops.CloseRequest{IssueID: d.ID, Actor: actor, Reason: reason})
		return res.Changed, err
	}
	if c.op.Path == "issue/gate/record" {
		var patch issueops.IssuePatch
		var runID, seen string
		if err := c.decode("awaitID", &runID); err != nil {
			return nil, err
		}
		if err := c.decode("seen", &seen); err != nil {
			return nil, err
		}
		switch {
		case runID != "" && seen == "" && strings.HasPrefix(d.AwaitType, "gh:run"):
			patch.AwaitID = issueops.Field[string]{Set: true, Value: runID}
		case seen != "" && seen == d.AwaitID && d.AwaitType == "bead" && runID == "":
			value, err := json.Marshal(seen)
			if err != nil {
				return nil, err
			}
			patch.Metadata.Set = map[string]json.RawMessage{"await_seen": value}
		default:
			return nil, bdpInvalid("ref", "gate observation does not match the gate condition")
		}
		version := d.RowVersion
		_, err = lc.Update(r.Context(), issueops.UpdateRequest{Actor: actor, IssueID: d.ID, ExpectedVersion: &version, Patch: patch})
		return err == nil, err
	}
	var waiter string
	if err := c.decode("waiter", &waiter); err != nil {
		return nil, err
	}
	if strings.TrimSpace(waiter) == "" {
		return nil, bdpInvalid("waiter", "empty waiter")
	}
	for _, w := range d.Waiters {
		if w == waiter {
			if c.op.Path == "issue/gate/addWaiter" {
				return bdpAnnotatedResult{Value: proposedIssueRep(&d.Issue), Metadata: map[string]any{"beads.waiterAdded": false}}, nil
			}
			return false, nil
		}
	}
	version := d.RowVersion
	result, err := lc.Update(r.Context(), issueops.UpdateRequest{Actor: actor, IssueID: d.ID, ExpectedVersion: &version, Patch: issueops.IssuePatch{Waiters: issueops.Field[[]string]{Set: true, Value: append(d.Waiters, waiter)}}})
	if err == nil && c.op.Path == "issue/gate/addWaiter" {
		return bdpAnnotatedResult{Value: proposedIssueRep(result.Issue), Metadata: map[string]any{"beads.waiterAdded": true}}, nil
	}
	return err == nil, err
}

func (s *Server) bdpCreateGate(r *http.Request, c *bdpPkgCall) (any, error) {
	name := "ref"
	if c.op.Path == "issue/gate/create" {
		name = "blocks"
	}
	target, err := s.bdpGateResource(r, c, name)
	if err != nil {
		return nil, err
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	gate := &types.Issue{IssueType: "gate", AwaitType: "human", Status: types.StatusOpen, Priority: 2}
	var reason, repo string
	if c.op.Path == "issue/gate/create" {
		gate.CreatedBy = actor
		if err := c.decode("type", &gate.AwaitType); err != nil {
			return nil, err
		}
		if gate.AwaitType != "human" || c.has("awaitId") || c.has("repo") || c.has("timeout") {
			return nil, bdpFail("capability-not-supported", "only human gates without external conditions are supported")
		}
		gate.Title = "Gate: human"
	}
	for k, v := range map[string]*string{"title": &gate.Title, "creator": &gate.CreatedBy, "owner": &gate.Owner, "reason": &reason, "gateType": &gate.AwaitType, "repo": &repo, "awaitID": &gate.AwaitID} {
		if err := c.decode(k, v); err != nil {
			return nil, err
		}
	}
	gate.Description = types.GateDescription(target.ID, reason)
	if err := c.decode("timeout", &gate.Timeout); err != nil {
		return nil, err
	}
	if repo != "" {
		if !strings.HasPrefix(gate.AwaitType, "gh:") {
			return nil, bdpInvalid("repo", "expected a GitHub gate")
		}
		gate.Metadata, err = json.Marshal(map[string]string{"repo": repo})
		if err != nil {
			return nil, err
		}
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	res, err := lc.Create(r.Context(), issueops.CreateRequest{Actor: actor, Issue: gate, Dependencies: []issueops.CreateDependency{{TargetID: target.ID, Type: types.DepBlocks, Reverse: true}}})
	if err != nil {
		return nil, err
	}
	created := res.Issue
	created.Dependencies = nil
	created.Comments = nil
	if c.op.Path == "issue/gate/create" {
		return proposedIssueRep(created), nil
	}
	return created, nil
}

func (s *Server) bdpCountFiltered(r *http.Request, c *bdpPkgCall) (any, error) {
	var req issueops.CountRequest
	dec := json.NewDecoder(bytes.NewReader(c.args["filter"]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, bdpInvalid("filter", "%v", err)
	}
	counter, err := s.counter(r)
	if err != nil {
		return nil, err
	}
	if c.has("bucket") {
		var group issueops.CountGroup
		if err := c.decode("bucket", &group); err != nil {
			return nil, err
		}
		res, err := counter.CountByGroup(r.Context(), issueops.CountByGroupRequest{Filter: req, GroupBy: group})
		if err != nil {
			return nil, err
		}
		return map[string]any{"groups": res.Groups, "total": res.Total}, nil
	}
	res, err := counter.Count(r.Context(), req)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"total": res.Total}, nil
}
func (s *Server) bdpSummary(r *http.Request, c *bdpPkgCall) (any, error) {
	reporter, err := s.statsReporter(r)
	if err != nil {
		return nil, err
	}
	var result issueops.StatsResult
	if c.has("assignee") {
		var who string
		if err := c.decode("assignee", &who); err != nil {
			return nil, err
		}
		result, err = reporter.AssigneeStats(r.Context(), issueops.AssigneeStatsRequest{Assignee: who})
	} else {
		var skip bool
		if err := c.decode("skipBlocked", &skip); err != nil {
			return nil, err
		}
		result, err = reporter.Stats(r.Context(), issueops.StatsRequest{SkipBlocked: skip})
	}
	if err != nil {
		return nil, err
	}
	return result.Summary, nil
}

func init() { bdpServedOps["issue/mol/storeTemplate"] = (*Server).bdpStoreTemplate }

// Store the already resolved template in one typed batch. No edges can
// refer outside the submitted graph, and every explicit ID is create-only.
func (s *Server) bdpStoreTemplate(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var templates []*types.Issue
	var edges []*types.Dependency
	if err := c.decode("templates", &templates); err != nil {
		return nil, err
	}
	if err := c.decode("edges", &edges); err != nil {
		return nil, err
	}
	if len(templates) == 0 || templates[0] == nil || templates[0].IssueType != types.TypeMolecule {
		return nil, bdpInvalid("templates", "expected a molecule root")
	}
	root := templates[0].ID
	req := issueops.ApplyBatchRequest{Actor: actor, Provenance: fmt.Sprintf("bd: cook formula %s", root)}
	ids := make([]string, len(templates))
	keys := make(map[string]string, len(ids))
	for i, row := range templates {
		if row == nil || row.ID == "" || keys[row.ID] != "" || !row.IsTemplate || row.Status != types.StatusOpen || (i > 0 && !strings.HasPrefix(row.ID, root+".")) {
			return nil, bdpInvalid("templates", "expected unique open template rows under the same root")
		}
		ids[i] = row.ID
		keys[row.ID] = fmt.Sprintf("t%d", i)
		req.Items = append(req.Items, issueops.ApplyItem{Kind: issueops.ItemCreate, Create: &issueops.CreateItem{Key: keys[row.ID], Issue: row}})
	}
	for _, edge := range edges {
		if edge == nil || keys[edge.IssueID] == "" || keys[edge.DependsOnID] == "" {
			return nil, bdpInvalid("edges", "edge outside template")
		}
		item := &issueops.DepAddItem{Source: issueops.Ref{Key: keys[edge.IssueID]}, Target: issueops.Ref{Key: keys[edge.DependsOnID]}, Type: edge.Type, Metadata: edge.Metadata}
		req.Items = append(req.Items, issueops.ApplyItem{Kind: issueops.ItemDepAdd, DepAdd: item})
	}
	applier, err := s.batchApplier(r)
	if err != nil {
		return nil, err
	}
	result, err := applier.ApplyBatch(r.Context(), req)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		ids[i] = result.Keys[keys[id]]
	}
	return ids, nil
}

func init() { bdpServedOps["issue/dep/assertEdges"] = (*Server).bdpAssertEdges }

// bdpAssertEdges sends the complete request to the editor. The editor always
// runs its whole-graph check. The post-write advisory report is optional.
func (s *Server) bdpAssertEdges(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var in []struct {
		Source, Target bdpRef
		Type           types.DependencyType
	}
	var skip, report bool
	if err := c.decode("edges", &in); err != nil {
		return nil, err
	}
	if err := c.decode("skipPerEdgeCheck", &skip); err != nil {
		return nil, err
	}
	if err := c.decode("reportCycles", &report); err != nil {
		return nil, err
	}
	if len(in) == 0 {
		return nil, bdpInvalid("edges", "empty edge list")
	}
	req := issueops.AddDependenciesRequest{Actor: actor, SkipPerEdgeCycleCheck: skip}
	for _, e := range in {
		for _, ref := range []bdpRef{e.Source, e.Target} {
			if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" || strings.Contains(ref.ID, ":") {
				return nil, bdpInvalid("edges", "expected local unversioned IDs")
			}
		}
		if !e.Type.IsValid() {
			return nil, bdpInvalid("edges", "invalid dependency type")
		}
		req.Edges = append(req.Edges, issueops.DependencyEdge{IssueID: e.Source.ID, DependsOnID: e.Target.ID, Type: e.Type})
	}
	editor, err := s.dependencyEditor(r)
	if err != nil {
		return nil, err
	}
	result, err := editor.AddDependencies(r.Context(), req)
	if err != nil {
		return nil, err
	}
	if len(result.Added) != len(req.Edges) {
		return nil, fmt.Errorf("dependency editor returned wrong count")
	}
	added := make([]map[string]any, len(in))
	for i, e := range result.Added {
		if req.Edges[i] != e {
			return nil, fmt.Errorf("dependency editor returned a mismatched edge")
		}
		added[i] = map[string]any{"source": bdpRepID{ID: e.IssueID}, "target": bdpRepID{ID: e.DependsOnID}, "type": string(e.Type), "edge": bdpRepID{ID: depid.New(e.IssueID, e.DependsOnID)}}
	}
	out := map[string]any{"added": added}
	if report {
		detector, err := s.cycleDetector(r)
		if err == nil {
			var cycles issueops.CycleReport
			cycles, err = detector.DetectCycles(r.Context(), issueops.DetectCyclesRequest{})
			if err == nil && len(cycles.Cycles) > 0 {
				out["cycles"] = cycles.Cycles
			}
		}
		if err != nil {
			out["warning"] = "cycle report unavailable"
		}
	}
	return out, nil
}

func (s *Server) bdpRemovePrefix(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActor(r)
	if err != nil {
		return nil, err
	}
	var prefix string
	if err := c.decode("prefix", &prefix); err != nil {
		return nil, err
	}
	if prefix == "" {
		return nil, bdpInvalid("prefix", "empty prefix")
	}
	details, err := s.bdpReadDetails(r, c, false)
	if err != nil {
		return nil, err
	}
	labels := []string{}
	for _, label := range details.Labels {
		if strings.HasPrefix(label, prefix) {
			labels = append(labels, label)
		}
	}
	changed := false
	if len(labels) > 0 {
		lifecycle, err := s.lifecycle(r)
		if err != nil {
			return nil, err
		}
		res, err := lifecycle.Update(r.Context(), issueops.UpdateRequest{IssueID: details.ID, Actor: actor, AllowTemplate: true, Patch: issueops.IssuePatch{Labels: issueops.LabelPatch{Remove: labels}}})
		if err != nil {
			return nil, err
		}
		changed = res.Changed
	}
	return map[string]any{"id": details.ID, "labels": labels, "changed": changed}, nil
}

// A relationship is identified by the same endpoint key as a native link.
// Read raw stored edges so a missing opposite issue cannot hide an edge.
type bdpLinkEdge struct {
	Edge   bdpRepID `json:"edge"`
	Type   string   `json:"type"`
	Source bdpRepID `json:"source"`
	Target bdpRepID `json:"target"`
}

func (s *Server) bdpLinkIndex(r *http.Request) (map[string]bool, []bdpLinkEdge, error) {
	var ids []string
	known := map[string]bool{}
	if err := s.bdpVisitResources(r, func(id string, value any) error {
		if _, ok := value.(bdpIssueRep); ok {
			ids = append(ids, id)
			known[id] = true
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	reader, err := s.edgeReader(r)
	if err != nil {
		return nil, nil, err
	}
	rows, err := reader.ReadEdges(r.Context(), issueops.EdgeReadRequest{IDs: ids})
	if err != nil {
		return nil, nil, err
	}
	if len(rows.Anchors) != len(ids) {
		return nil, nil, bdpFail("temporarily-unavailable", "incomplete edge inventory")
	}
	edges := []bdpLinkEdge{}
	for i, row := range rows.Anchors {
		if row.Missing || row.ID != ids[i] {
			return nil, nil, bdpFail("temporarily-unavailable", "relationship inventory changed")
		}
		for _, edge := range row.Edges {
			if edge == nil || edge.IssueID != row.ID {
				return nil, nil, bdpFail("temporarily-unavailable", "invalid edge inventory")
			}
			typ, ok := bdpcatalog.DependencyType(string(edge.Type))
			if !ok || !known[edge.DependsOnID] {
				return nil, nil, bdpFail("capability-not-supported", "cannot represent a foreign or untyped relationship")
			}
			edges = append(edges, bdpLinkEdge{Edge: bdpRepID{ID: depid.New(row.ID, edge.DependsOnID)}, Type: typ, Source: bdpRepID{ID: row.ID}, Target: bdpRepID{ID: edge.DependsOnID}})
		}
	}
	return known, edges, nil
}

func (s *Server) bdpStdlibGraph(r *http.Request, c *bdpPkgCall) (any, error) {
	direction, depth := "out", 1
	var roots []bdpRef
	var prefixes []string
	if err := c.decode("roots", &roots); err != nil {
		return nil, err
	}
	if err := c.decode("edgeTypes", &prefixes); err != nil {
		return nil, err
	}
	if err := c.decode("direction", &direction); err != nil {
		return nil, err
	}
	if err := c.decode("depth", &depth); err != nil {
		return nil, err
	}
	if len(roots) == 0 {
		return nil, bdpInvalid("roots", "supply at least one root")
	}
	if depth < 0 {
		return nil, bdpInvalid("depth", "expected nonnegative depth")
	}
	if c.has("select") {
		return nil, bdpFail("capability-not-supported", "inline graph expansion is unavailable")
	}
	for _, root := range roots {
		if !root.local(c.base) || root.Rev != "" || root.ID == "" {
			return nil, bdpInvalid("roots", "expected local unpinned roots")
		}
	}
	known, edges, err := s.bdpLinkIndex(r)
	if err != nil {
		return nil, err
	}
	starts := make([]string, len(roots))
	for i, root := range roots {
		if !known[root.ID] {
			return nil, bdpFail("resource-not-found", "graph root not found")
		}
		starts[i] = root.ID
	}
	return bdpTraverseLinks(starts, edges, direction, depth, prefixes), nil
}

// Multi-source BFS fixes each node's minimum distance. Edge identity is
// tracked independently so back edges and edges joining two roots survive.
func bdpTraverseLinks(starts []string, edges []bdpLinkEdge, direction string, depth int, prefixes []string) any {
	type hop struct {
		next string
		edge bdpLinkEdge
	}
	adj := map[string][]hop{}
	for _, edge := range edges {
		include := prefixes == nil
		for _, prefix := range prefixes {
			if edge.Type == prefix || strings.HasPrefix(edge.Type, prefix+"/") {
				include = true
				break
			}
		}
		if !include {
			continue
		}
		a, b := edge.Source.ID, edge.Target.ID
		if direction != "in" {
			adj[a] = append(adj[a], hop{b, edge})
		}
		if direction != "out" {
			adj[b] = append(adj[b], hop{a, edge})
		}
	}
	type node struct {
		Resource bdpRepID `json:"resource"`
		Depth    int      `json:"depth"`
	}
	nodes := []node{}
	result := []bdpLinkEdge{}
	seen, used := map[string]bool{}, map[string]bool{}
	enqueue := func(id string, d int) {
		if !seen[id] {
			seen[id] = true
			nodes = append(nodes, node{bdpRepID{ID: id}, d})
		}
	}
	for _, start := range starts {
		enqueue(start, 0)
	}
	for i := 0; i < len(nodes); i++ {
		here := nodes[i]
		if here.Depth >= depth {
			continue
		}
		for _, h := range adj[here.Resource.ID] {
			if !used[h.edge.Edge.ID] {
				used[h.edge.Edge.ID] = true
				result = append(result, h.edge)
			}
			enqueue(h.next, here.Depth+1)
		}
	}
	return map[string]any{"nodes": nodes, "edges": result}
}

func (s *Server) bdpProvenanceByRef(r *http.Request, c *bdpPkgCall) (any, error) {
	var ref string
	if err := c.decode("ref", &ref); err != nil {
		return nil, err
	}
	events, err := s.cfg.ProvenanceByRef(r.Context(), ref)
	if err != nil {
		return nil, err
	}
	if events == nil {
		events = []types.ProvenanceEvent{}
	}
	return events, nil
}

// The pilot never contacts a remote or returns unapproved connection details.
func (s *Server) bdpDoltRemoteList(r *http.Request, c *bdpPkgCall) (any, error) {
	if s.cfg.OSSRemoteList == nil {
		return nil, bdpFail("capability-not-supported", "no remote reader")
	}
	rows, err := s.cfg.OSSRemoteList(r.Context())
	if err != nil {
		return nil, fmt.Errorf("cannot list Dolt remotes")
	}
	out := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		if row.URL != s.cfg.OSSAllowedRemote || !strings.HasPrefix(row.URL, "file:///") || strings.ContainsAny(row.URL, "?#") {
			return nil, bdpFail("forbidden", "remote URL not approved for disclosure")
		}
		if c.op.Path == "beads-oss/federation/listPeers" {
			out = append(out, map[string]string{"Name": row.Name, "URL": row.URL})
			continue
		}
		out = append(out, map[string]string{"name": row.Name, "url": row.URL, "sql_url": row.URL, "status": "ok"})
	}
	return out, nil
}

func (s *Server) bdpProvenanceLog(r *http.Request, c *bdpPkgCall) (any, error) {
	if s.cfg.ProvenanceLog == nil {
		return nil, bdpFail("capability-not-supported", "no provenance log reader")
	}
	var issue, kind string
	if err := c.decode("issue", &issue); err != nil {
		return nil, err
	}
	if strings.TrimSpace(issue) == "" {
		return nil, bdpInvalid("issue", "nonempty issue ID required")
	}
	if err := c.decode("kind", &kind); err != nil {
		return nil, err
	}
	events, err := s.cfg.ProvenanceLog(r.Context(), issue, kind)
	if err != nil {
		return nil, err
	}
	if events == nil {
		events = []types.ProvenanceEvent{}
	}
	return events, nil
}

// bdpOSSQueues preserves the native status and type defaults for each queue.
func (s *Server) bdpOSSQueues(r *http.Request, c *bdpPkgCall) (any, error) {
	if c.op.Path == "beads-oss/todo/list" {
		if s.cfg.OSSTodos == nil {
			return nil, bdpFail("capability-not-supported", "no TODO reader")
		}
		var all bool
		if err := c.decode("all", &all); err != nil {
			return nil, err
		}
		items, err := s.cfg.OSSTodos(r.Context(), all)
		if err != nil {
			return nil, err
		}
		if items == nil {
			items = []*types.Issue{}
		}
		return items, nil
	}
	var status string
	stats := c.op.Path == "beads-oss/human/stats"
	if stats {
		status = "all"
	} else if err := c.decode("status", &status); err != nil {
		return nil, err
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	unlimited := 0
	page, err := reader.List(r.Context(), issueops.ListRequest{
		Status: status, Labels: []string{"human"}, Limit: &unlimited, IncludeAllTypes: true, SkipCounts: true,
	})
	if err != nil {
		return nil, err
	}
	if page.HasMore {
		return nil, bdpFail("limit-exceeded", "incomplete human queue")
	}
	items := make([]*types.Issue, 0, len(page.Items))
	for _, row := range page.Items {
		if row == nil || row.Issue == nil {
			return nil, fmt.Errorf("missing human issue")
		}
		items = append(items, row.Issue)
	}
	if !stats {
		return items, nil
	}
	result := map[string]int{"total": len(items), "pending": 0, "responded": 0, "dismissed": 0}
	for _, item := range items {
		switch {
		case item.Status != types.StatusClosed:
			result["pending"]++
		case strings.HasPrefix(item.CloseReason, "Dismissed"):
			result["dismissed"]++
		default:
			result["responded"]++
		}
	}
	return result, nil
}

func (s *Server) bdpOSSDetails(r *http.Request, c *bdpPkgCall) (any, error) {
	switch c.op.Path {
	case "beads-oss/config/show":
		if !s.cfg.OSSConfigShow {
			return nil, bdpFail("capability-not-supported", "public settings disabled")
		}
		var source string
		if err := c.decode("source", &source); err != nil {
			return nil, err
		}
		entries := []map[string]string{}
		if !strings.HasPrefix("database", source) {
			return entries, nil
		}
		settings, err := s.workspaceConfig(r)
		if err != nil || settings == nil {
			return nil, bdpFail("capability-not-supported", "no settings reader")
		}
		result, err := settings.ListSettings(r.Context(), issueops.ListSettingsRequest{})
		if err != nil {
			return nil, bdpFail("temporarily-unavailable", "cannot read settings")
		}
		for key, value := range result.Settings {
			if config.PublicDatabaseSetting(key, value) {
				entries = append(entries, map[string]string{"source": "database", "key": key, "value": value})
			}
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i]["key"] < entries[j]["key"] })
		return entries, nil
	case "beads-oss/backup/status":
		if s.cfg.OSSBackupStatus == nil {
			return nil, bdpFail("capability-not-supported", "backup status disabled")
		}
		report, err := s.cfg.OSSBackupStatus(r.Context())
		if err != nil {
			return nil, bdpFail("temporarily-unavailable", "backup status unavailable")
		}
		return report, nil
	case "beads-oss/repo/list":
		if s.cfg.OSSRepoList == nil {
			return nil, bdpFail("capability-not-supported", "repository listing disabled")
		}
		primary, additional, err := s.cfg.OSSRepoList()
		if err != nil || primary == "" {
			return nil, bdpFail("forbidden", "repository list unavailable")
		}
		return map[string]any{"primary": primary, "additional": additional}, nil
	case "beads-oss/info":
		if s.cfg.OSSInfo == nil {
			return nil, bdpFail("capability-not-supported", "no information reader")
		}
		var schema bool
		if err := c.decode("schema", &schema); err != nil {
			return nil, err
		}
		return s.cfg.OSSInfo(r.Context(), schema)
	case "beads-oss/vc/status":
		if s.cfg.OSSVersionStatus == nil {
			return nil, bdpFail("capability-not-supported", "no version reader")
		}
		return s.cfg.OSSVersionStatus(r.Context())
	case "beads-oss/diff":
		if s.cfg.OSSDiff == nil {
			return nil, bdpFail("capability-not-supported", "no diff reader")
		}
		var from, to string
		if err := c.decode("fromRef", &from); err != nil {
			return nil, err
		}
		if err := c.decode("toRef", &to); err != nil {
			return nil, err
		}
		if uow.ValidateDiffRef(from) != nil {
			return nil, bdpInvalid("fromRef", "invalid revision")
		}
		if uow.ValidateDiffRef(to) != nil {
			return nil, bdpInvalid("toRef", "invalid revision")
		}
		entries, err := s.cfg.OSSDiff(uow.WithRestrictedIssueDiff(r.Context()), from, to)
		if err != nil {
			return nil, err
		}
		if entries == nil {
			entries = []*storage.DiffEntry{}
		}
		return entries, nil
	case "beads-oss/graph/check":
		detector, err := s.cycleDetector(r)
		if err != nil {
			return nil, err
		}
		report, err := detector.DetectCycles(r.Context(), issueops.DetectCyclesRequest{})
		if err != nil {
			return nil, err
		}
		var cycles [][]string
		for _, cycle := range report.Cycles {
			ids := make([]string, len(cycle.Members))
			if len(ids) == 0 {
				return nil, fmt.Errorf("empty cycle in detector report")
			}
			for i, m := range cycle.Members {
				ids[i] = m.ID
			}
			cycles = append(cycles, ids)
		}
		return map[string]any{"clean": len(cycles) == 0, "cycles": cycles, "summary": map[string]int{"cycle_count": len(cycles)}}, nil
	case "beads-oss/state/list":
		if s.cfg.OSSResolveIssue == nil {
			return nil, bdpFail("capability-not-supported", "no issue resolver")
		}
		var input string
		if err := c.decode("issueId", &input); err != nil {
			return nil, err
		}
		if strings.TrimSpace(input) == "" {
			return nil, bdpInvalid("issueId", "empty issue ID")
		}
		id, err := s.cfg.OSSResolveIssue(r.Context(), input)
		if err != nil {
			return nil, err
		}
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		details, err := reader.Get(r.Context(), issueops.GetRequest{ID: id})
		if err != nil {
			return nil, err
		}
		states := map[string]string{}
		for _, label := range details.Labels {
			if dim, value, ok := strings.Cut(label, ":"); ok && dim != "" {
				states[dim] = value
			}
		}
		return map[string]any{"issue_id": details.ID, "states": states}, nil
	case "beads-oss/statuses":
		if len(s.cfg.OSSBuiltinStatuses) == 0 {
			return nil, bdpFail("capability-not-supported", "no built-in status inventory")
		}
		custom, err := s.bdpStatuses(r, c)
		if err != nil {
			return nil, err
		}
		rows, ok := custom.([]types.CustomStatus)
		if !ok {
			return nil, fmt.Errorf("unexpected custom status result")
		}
		out := map[string]any{"built_in_statuses": s.cfg.OSSBuiltinStatuses}
		if len(rows) > 0 {
			out["custom_statuses"] = rows
		}
		return out, nil
	default:
		return nil, bdpFail("capability-not-supported", "unknown detail operation")
	}
}

func (s *Server) bdpOSSWorkflow(r *http.Request, c *bdpPkgCall) (any, error) {
	reads := s.cfg.OSSWorkflow
	if reads == nil {
		return nil, bdpFail("capability-not-supported", "workflow reader unavailable")
	}
	ctx := r.Context()
	switch c.op.Path {
	case "beads-oss/swarm/list":
		if reads.SwarmList != nil {
			return reads.SwarmList(ctx)
		}
	case "beads-oss/swarm/status":
		var id string
		if err := c.decode("epicOrSwarmId", &id); err != nil {
			return nil, err
		}
		if strings.TrimSpace(id) == "" {
			return nil, bdpInvalid("epicOrSwarmId", "empty ID")
		}
		if reads.SwarmStatus != nil {
			return reads.SwarmStatus(ctx, id)
		}
	case "beads-oss/swarm/validate":
		var id string
		var verbose bool
		if err := c.decode("epicId", &id); err != nil {
			return nil, err
		}
		if strings.TrimSpace(id) == "" {
			return nil, bdpInvalid("epicId", "empty ID")
		}
		if err := c.decode("verbose", &verbose); err != nil {
			return nil, err
		}
		if reads.SwarmValidate != nil {
			return reads.SwarmValidate(ctx, id, verbose)
		}
	case "beads-oss/mergeSlot/check":
		if reads.Slot != nil {
			return reads.Slot(ctx)
		}
	case "beads-oss/gate/show", "beads-oss/mol/lastActivity":
		key, fn := "gateId", reads.Gate
		if c.op.Path == "beads-oss/mol/lastActivity" {
			key, fn = "moleculeId", reads.Activity
		}
		var input string
		if err := c.decode(key, &input); err != nil {
			return nil, err
		}
		if strings.TrimSpace(input) == "" {
			return nil, bdpInvalid(key, "empty ID")
		}
		if fn != nil {
			return fn(ctx, input)
		}
	case "beads-oss/mol/stale":
		var all, blocking, unassigned bool
		if err := c.decode("all", &all); err != nil {
			return nil, err
		}
		if err := c.decode("blocking", &blocking); err != nil {
			return nil, err
		}
		if err := c.decode("unassigned", &unassigned); err != nil {
			return nil, err
		}
		if reads.Stale != nil {
			return reads.Stale(ctx, blocking, unassigned, all)
		}
	case "beads-oss/mol/wisp/list":
		var all bool
		var kind string
		if err := c.decode("all", &all); err != nil {
			return nil, err
		}
		if err := c.decode("type", &kind); err != nil {
			return nil, err
		}
		if reads.Wisps != nil {
			return reads.Wisps(ctx, all, kind)
		}
	}
	return nil, bdpFail("capability-not-supported", "no reader for %s", c.op.Path)
}

// ProvenanceReceipt describes an event, distinct from the Call ID.
type ProvenanceReceipt struct {
	ID       string         `json:"id"`
	Inserted bool           `json:"inserted"`
	IssueID  string         `json:"issue_id"`
	Kind     types.ProvKind `json:"kind"`
}

func (s *Server) bdpProvenanceRecord(r *http.Request, c *bdpPkgCall) (any, error) {
	if s.cfg.ProvenanceRecord == nil || s.cfg.ValidateProvenance == nil {
		return nil, bdpFail("capability-not-supported", "no provenance writer")
	}
	var ev types.ProvenanceEvent
	if err := c.decode("issue", &ev.IssueID); err != nil {
		return nil, err
	}
	if err := c.decode("kind", &ev.Kind); err != nil {
		return nil, err
	}
	if err := c.decode("source", &ev.Source); err != nil {
		return nil, err
	}
	for _, field := range []struct {
		name string
		dst  **string
	}{{"actor", &ev.Actor}, {"ref", &ev.Ref}, {"refKind", &ev.RefKind}, {"payload", &ev.Payload}} {
		var v string
		if err := c.decode(field.name, &v); err != nil {
			return nil, err
		}
		if v != "" {
			*field.dst = &v
		}
	}
	if c.has("at") {
		var stamp string
		if err := c.decode("at", &stamp); err != nil {
			return nil, err
		}
		at, err := time.Parse(time.RFC3339, stamp)
		if err != nil {
			return nil, bdpInvalid("at", "expected an RFC3339 timestamp")
		}
		utc := at.UTC()
		ev.OccurredAt = &utc
	}
	if err := s.cfg.ValidateProvenance(ev); err != nil {
		return nil, bdpFail("invalid-parameter", "%v", err)
	}
	return s.cfg.ProvenanceRecord(r.Context(), ev)
}

func (s *Server) bdpOSSGateResolve(r *http.Request, c *bdpPkgCall) (any, error) {
	var id, reason string
	if err := c.decode("gateId", &id); err != nil {
		return nil, err
	}
	if err := c.decode("reason", &reason); err != nil {
		return nil, err
	}
	if strings.TrimSpace(id) == "" {
		return nil, bdpInvalid("gateId", "empty gate ID")
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	row, err := reader.Get(r.Context(), issueops.GetRequest{ID: id})
	if err != nil {
		return nil, err
	}
	if row == nil || row.ID != id || row.IssueType != types.TypeGate {
		return nil, bdpInvalid("gateId", "expected an exact gate ID")
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	_, err = lc.Close(r.Context(), issueops.CloseRequest{IssueID: id, Actor: actor, Reason: reason, ExpectedVersion: &row.RowVersion})
	return nil, err
}

func (s *Server) bdpOSSMolShow(r *http.Request, c *bdpPkgCall) (any, error) {
	if s.cfg.OSSResolveIssue == nil || s.cfg.OSSMoleculeVariables == nil {
		return nil, bdpFail("capability-not-supported", "no molecule resolver")
	}
	var input string
	var parallel bool
	if err := c.decode("moleculeId", &input); err != nil {
		return nil, err
	}
	if strings.TrimSpace(input) == "" {
		return nil, bdpInvalid("moleculeId", "empty ID")
	}
	if err := c.decode("parallel", &parallel); err != nil {
		return nil, err
	}
	id, err := s.cfg.OSSResolveIssue(r.Context(), input)
	if err != nil {
		return nil, err
	}
	graph, err := s.bdpDesiredGraph(r, id)
	if err != nil {
		return nil, err
	}
	value := map[string]any{"root": graph.Root, "issues": graph.Issues, "dependencies": graph.Dependencies, "variables": s.cfg.OSSMoleculeVariables(graph), "is_compound": graph.Root.IsCompound(), "bonded_from": graph.Root.BondedFrom}
	if parallel {
		value["parallel"] = issueops.AnalyzeMolecule(graph)
	}
	return value, nil
}

// Only issue conflicts can be inspected. Never enumerate arbitrary table keys
// or silently report an unresolved merge as clean.
func (s *Server) bdpOSSConflicts(r *http.Request, c *bdpPkgCall) (any, error) {
	if s.cfg.OSSConflicts == nil {
		return nil, bdpFail("capability-not-supported", "no conflict reader")
	}
	summary := c.op.Path == "beads-oss/conflicts/list"
	var id, table string
	var all bool
	if err := c.decode("table", &table); err != nil {
		return nil, err
	}
	if err := c.decode("issueId", &id); err != nil {
		return nil, err
	}
	if err := c.decode("allFields", &all); err != nil {
		return nil, err
	}
	refuse := bdpFail("forbidden", "conflicts outside the public issue view")
	if table != "" && table != "issues" {
		return nil, refuse
	}
	snap, err := s.cfg.OSSConflicts(r.Context(), summary)
	if err != nil {
		return nil, err
	}
	count := 0
	for _, t := range snap.Tables {
		if t.Field != "issues" {
			if table == "" {
				return nil, refuse
			}
			continue
		}
		count += t.Count
	}
	if count != len(snap.Rows) {
		return nil, bdpFail("capability-not-supported", "incomplete conflict snapshot")
	}
	keys := make([]string, 0, count)
	var rows []storage.ConflictRow
	if !all {
		rows = []storage.ConflictRow{}
	}
	for _, row := range snap.Rows {
		if row.Table != "issues" || row.Key == "" {
			return nil, refuse
		}
		known := false
		for _, f := range row.Fields {
			if f.Name != "issue_type" {
				continue
			}
			for _, value := range []*string{f.Base, f.Ours, f.Theirs} {
				if value != nil {
					if *value == "bdp" {
						return nil, refuse
					}
					known = true
				}
			}
		}
		if !known {
			return nil, refuse
		}
		keys = append(keys, row.Key)
		if summary || id != "" && row.Key != id {
			continue
		}
		fields := []storage.ConflictFieldValue{}
		for _, f := range row.Fields {
			if !all && !f.Differs() {
				continue
			}
			switch f.Name {
			case "id", "title", "description", "status", "issue_type", "priority":
				fields = append(fields, f)
			default:
				return nil, refuse
			}
		}
		row.Fields = fields
		rows = append(rows, row)
	}
	if !summary {
		return map[string]any{"conflicts": len(rows), "rows": rows}, nil
	}
	tables := []map[string]any{}
	if count > 0 {
		tables = append(tables, map[string]any{"table": "issues", "count": count, "keys": keys})
	}
	return map[string]any{"conflicts": count, "tables": tables, "blockers": snap.Blockers}, nil
}

func (s *Server) bdpOSSLabel(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	label := func(name string) (string, error) {
		var v string
		if err := c.decode(name, &v); err != nil {
			return "", err
		}
		v = strings.TrimSpace(v)
		if v == "" || strings.HasPrefix(v, "provides:") {
			return "", bdpInvalid(name, "empty or reserved label")
		}
		return v, nil
	}
	if c.op.Path == "beads-oss/label/propagate" {
		if s.cfg.OSSLabelPropagate == nil {
			return nil, bdpFail("capability-not-supported", "label propagation unavailable")
		}
		var parent string
		if err := c.decode("parentId", &parent); err != nil {
			return nil, err
		}
		if strings.TrimSpace(parent) == "" {
			return nil, bdpInvalid("parentId", "empty parent")
		}
		v, err := label("label")
		if err != nil {
			return nil, err
		}
		ids, err := s.cfg.OSSLabelPropagate(r.Context(), parent, v, actor)
		if err != nil {
			return nil, err
		}
		result := make([]map[string]string, len(ids))
		for i, id := range ids {
			result[i] = map[string]string{"status": "propagated", "label": v, "issue_id": id}
		}
		return result, nil
	}
	if s.cfg.OSSLabelRename == nil {
		return nil, bdpFail("capability-not-supported", "label rename unavailable")
	}
	oldLabel, err := label("oldLabel")
	if err != nil {
		return nil, err
	}
	newLabel, err := label("newLabel")
	if err != nil {
		return nil, err
	}
	if oldLabel == newLabel {
		return nil, bdpInvalid("newLabel", "labels must differ")
	}
	var dry bool
	if err := c.decode("dryRun", &dry); err != nil {
		return nil, err
	}
	return s.cfg.OSSLabelRename(r.Context(), oldLabel, newLabel, actor, dry)
}

func (s *Server) bdpOSSAnswerHuman(r *http.Request, c *bdpPkgCall) (any, error) {
	if s.cfg.OSSAnswerHuman == nil {
		return nil, bdpFail("capability-not-supported", "human response unavailable")
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var id, comment, reason string
	if err := c.decode("issueId", &id); err != nil {
		return nil, err
	}
	if strings.TrimSpace(id) == "" {
		return nil, bdpInvalid("issueId", "empty ID")
	}
	if c.op.Path == "beads-oss/human/respond" {
		var response string
		if err := c.decode("response", &response); err != nil {
			return nil, err
		}
		if strings.TrimSpace(response) == "" {
			return nil, bdpInvalid("response", "empty response")
		}
		comment = "Response: " + response
		reason = "Responded"
	} else {
		var note string
		if err := c.decode("reason", &note); err != nil {
			return nil, err
		}
		reason = "Dismissed"
		if text := strings.TrimSpace(note); text != "" {
			reason += ": " + text
		}
	}
	return nil, s.cfg.OSSAnswerHuman(r.Context(), id, comment, reason, actor)
}

func (s *Server) bdpOSSTodoWrite(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if c.op.Path == "beads-oss/todo/add" {
		row := &types.Issue{IssueType: types.TypeTask, Status: types.StatusOpen, CreatedBy: actor, Assignee: actor}
		if err := c.decode("title", &row.Title); err != nil {
			return nil, err
		}
		if strings.TrimSpace(row.Title) == "" {
			return nil, bdpInvalid("title", "empty title")
		}
		if err := c.decode("description", &row.Description); err != nil {
			return nil, err
		}
		if err := c.decode("priority", &row.Priority); err != nil {
			return nil, err
		}
		if row.Priority < 0 || row.Priority > 4 {
			return nil, bdpInvalid("priority", "expected 0 through 4")
		}
		// Never infer the caller's human owner from the server's Git configuration.
		if req, ok := ctx.Value(bdpCallContextKey{}).(*bdpCallRequest); ok {
			if raw, ok := req.Metadata["beads-oss.owner"]; ok {
				if string(raw) == "null" || json.Unmarshal(raw, &row.Owner) != nil {
					return nil, bdpInvalid("metadata", "beads-oss.owner must be a string")
				}
			}
		}
		res, err := lc.Create(ctx, issueops.CreateRequest{Actor: actor, Issue: row, DefaultPriority: !c.has("priority")})
		if err != nil {
			return nil, err
		}
		return res.Issue, nil
	}
	var ids []string
	var reason string
	if err := c.decode("ids", &ids); err != nil {
		return nil, err
	}
	if err := c.decode("reason", &reason); err != nil {
		return nil, err
	}
	if reason == "" {
		reason = "Completed"
	}
	if len(ids) == 0 {
		return nil, bdpInvalid("ids", "expected at least one ID")
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return nil, bdpInvalid("ids", "empty ID")
		}
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	// Native todo done is best effort. Preserve successful IDs, including
	// repeats, in order. An unexpected store error still faults the Call.
	closed := make([]string, 0, len(ids))
	for _, id := range ids {
		row, err := reader.Get(ctx, issueops.GetRequest{ID: id})
		if errors.Is(err, issueops.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if row == nil || row.ID != id || row.IssueType == "bdp" {
			continue
		}
		_, err = lc.Close(ctx, issueops.CloseRequest{Actor: actor, IssueID: id, Reason: reason, ExpectedVersion: &row.RowVersion})
		if err != nil {
			if errors.Is(err, issueops.ErrNotFound) || errors.Is(err, issueops.ErrVersionMismatch) || bdpStateRefusal(err) != nil {
				continue
			}
			return nil, err
		}
		closed = append(closed, id)
	}
	return map[string]any{"closed": closed, "reason": reason}, nil
}

// Both commands store an outgoing edge on the issue that closes. Resolve
// abbreviations on the service and reject two names for the same row.
func (s *Server) bdpOSSReplaceIssue(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	if s.cfg.OSSResolveIssue == nil {
		return nil, bdpFail("capability-not-supported", "issue resolution unavailable")
	}
	other, sourceKey, targetKey, kind := "of", "duplicate", "canonical", types.DepDuplicates
	if c.op.Path == "beads-oss/supersede" {
		other, sourceKey, targetKey, kind = "replacement", "superseded", "replacement", types.DepSupersedes
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	resolve := func(param string) (*issueops.IssueDetails, error) {
		var input string
		if err := c.decode(param, &input); err != nil {
			return nil, err
		}
		if strings.TrimSpace(input) == "" {
			return nil, bdpInvalid(param, "empty issue ID")
		}
		id, err := s.cfg.OSSResolveIssue(ctx, input)
		if err != nil {
			return nil, err
		}
		row, err := reader.Get(ctx, issueops.GetRequest{ID: id})
		if err != nil {
			return nil, err
		}
		if row == nil || row.ID != id || row.IssueType == "bdp" {
			return nil, bdpInvalid(param, "expected a local issue")
		}
		return row, nil
	}
	src, err := resolve("id")
	if err != nil {
		return nil, err
	}
	dst, err := resolve(other)
	if err != nil {
		return nil, err
	}
	if src.ID == dst.ID {
		return nil, bdpInvalid(other, "cannot replace an issue with itself")
	}
	applier, err := s.batchApplier(r)
	if err != nil {
		return nil, err
	}
	// Check the observed version before the first mutation. A failed edge
	// insertion rolls back the close, including its journal records.
	source := issueops.Ref{ID: src.ID}
	_, err = applier.ApplyBatch(ctx, issueops.ApplyBatchRequest{Actor: actor, Items: []issueops.ApplyItem{
		{Kind: issueops.ItemClose, Close: &issueops.CloseItem{Target: source, ExpectedVersion: &src.RowVersion}},
		{Kind: issueops.ItemDepAdd, DepAdd: &issueops.DepAddItem{Source: source, Target: issueops.Ref{ID: dst.ID}, Type: kind}},
	}})
	if err != nil {
		return nil, err
	}
	return map[string]string{sourceKey: src.ID, targetKey: dst.ID, "status": "closed"}, nil
}

// All status, holder and queue changes go through one guarded Update.
// A stale observer must fail rather than overwrite a concurrent acquisition.
func (s *Server) bdpOSSMergeSlot(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	prefix, err := settings.GetSetting(ctx, issueops.GetSettingRequest{Key: "issue_prefix"})
	if err != nil {
		return nil, err
	}
	name := prefix.Value
	if name == "" {
		name = "bd"
	}
	id := strings.TrimSuffix(name, "-") + "-merge-slot"
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	row, err := reader.Get(ctx, issueops.GetRequest{ID: id})
	create := c.op.Path == "beads-oss/mergeSlot/create"
	if create && errors.Is(err, issueops.ErrNotFound) {
		slot := &types.Issue{ID: id, Title: "Merge Slot", Description: "Exclusive access slot for serialized conflict resolution in the merge queue.", IssueType: types.TypeTask, Status: types.StatusOpen, Labels: []string{"gt:slot"}}
		res, e := lc.Create(ctx, issueops.CreateRequest{Actor: actor, Issue: slot})
		if e != nil {
			return nil, e
		}
		return map[string]string{"id": res.Issue.ID, "status": string(res.Issue.Status)}, nil
	}
	if err != nil {
		return nil, err
	}
	if row.ID != id || row.IssueType != types.TypeTask || row.Title != "Merge Slot" || row.Status != types.StatusOpen && row.Status != types.StatusInProgress {
		return nil, bdpFail("precondition-failed", "reserved merge slot is not an active slot")
	}
	if create {
		return map[string]string{"id": id, "status": string(row.Status)}, nil
	}
	var holder string
	var wait bool
	if err := c.decode("holder", &holder); err != nil {
		return nil, err
	}
	if holder != "" && strings.TrimSpace(holder) == "" {
		return nil, bdpInvalid("holder", "blank holder")
	}
	if err := c.decode("wait", &wait); err != nil {
		return nil, err
	}
	state := map[string]json.RawMessage{}
	if len(row.Metadata) > 0 {
		if err := json.Unmarshal(row.Metadata, &state); err != nil || state == nil || state["$bdp"] != nil {
			return nil, bdpFail("precondition-failed", "invalid slot metadata")
		}
	}
	var owner string
	var queue []string
	if val := state["holder"]; val != nil && json.Unmarshal(val, &owner) != nil {
		return nil, bdpFail("precondition-failed", "invalid slot holder")
	}
	if val := state["waiters"]; val != nil && json.Unmarshal(val, &queue) != nil {
		return nil, bdpFail("precondition-failed", "invalid slot queue")
	}
	open := row.Status == types.StatusOpen
	if open != (owner == "") {
		return nil, bdpFail("precondition-failed", "inconsistent slot state")
	}
	out := map[string]any{"id": id}
	status := row.Status
	if c.op.Path == "beads-oss/mergeSlot/release" {
		if holder != "" && holder != owner {
			return nil, bdpFail("precondition-failed", "slot holder does not match")
		}
		out["released"] = true
		if open {
			return out, nil
		}
		status = types.StatusOpen
		delete(state, "holder")
	} else {
		if holder == "" {
			holder = actor
		}
		out["acquired"] = open
		if open {
			status = types.StatusInProgress
			out["holder"] = holder
			state["holder"], err = json.Marshal(holder)
			if err != nil {
				return nil, err
			}
		} else {
			out["holder"] = owner
			if !wait {
				return out, nil
			}
			out["waiting"] = true
			for i, item := range queue {
				if item == holder {
					out["position"] = i + 1
					return out, nil
				}
			}
			queue = append(queue, holder)
			out["position"] = len(queue)
			state["waiters"], err = json.Marshal(queue)
			if err != nil {
				return nil, err
			}
		}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	patch := issueops.IssuePatch{}
	patch.Metadata.Replace = issueops.Field[json.RawMessage]{Set: true, Value: raw}
	if status != row.Status {
		patch.Status = issueops.Field[types.Status]{Set: true, Value: status}
	}
	_, err = lc.Update(ctx, issueops.UpdateRequest{Actor: actor, IssueID: id, ExpectedStatus: &row.Status, ExpectedVersion: &row.RowVersion, Patch: patch})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// The provides: namespace is reserved for this command. The caller may
// supply a capability but never a destination ID or an arbitrary label.
func (s *Server) bdpOSSShip(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var capability string
	var dry, force bool
	if err := c.decode("capability", &capability); err != nil {
		return nil, err
	}
	if capability == "" || strings.TrimSpace(capability) != capability || strings.ContainsAny(capability, ",\r\n\x00") {
		return nil, bdpInvalid("capability", "expected one nonempty capability")
	}
	if err := c.decode("dryRun", &dry); err != nil {
		return nil, err
	}
	if err := c.decode("force", &force); err != nil {
		return nil, err
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	export, provides := "export:"+capability, "provides:"+capability
	ctx := r.Context()
	limit := 2
	page, err := reader.List(ctx, issueops.ListRequest{Status: "all", Labels: []string{export}, IncludeAllTypes: true, SkipCounts: true, Limit: &limit})
	if err != nil {
		return nil, err
	}
	if page.HasMore || len(page.Items) != 1 {
		return nil, bdpFail("precondition-failed", "expected exactly one exporter")
	}
	candidate := page.Items[0]
	if candidate == nil || candidate.Issue == nil || candidate.ID == "" {
		return nil, fmt.Errorf("missing exporter record")
	}
	row, err := reader.Get(ctx, issueops.GetRequest{ID: candidate.ID})
	if err != nil {
		return nil, err
	}
	if row.ID != candidate.ID || row.IssueType == "bdp" || row.RowVersion != candidate.RowVersion {
		return nil, bdpFail("precondition-failed", "exporter changed")
	}
	if !force && row.Status != types.StatusClosed {
		return nil, bdpFail("precondition-failed", "close the exporter first or use --force")
	}
	exported, shipped := false, false
	for _, label := range row.Labels {
		if label == export {
			exported = true
		}
		if label == provides {
			shipped = true
		}
	}
	if !exported {
		return nil, bdpFail("precondition-failed", "export label absent")
	}
	out := map[string]string{"capability": capability, "issue_id": row.ID}
	if shipped {
		out["status"] = "already_shipped"
		return out, nil
	}
	if dry {
		out["status"] = "dry_run"
		out["would_add"] = provides
		return out, nil
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	_, err = lc.Update(ctx, issueops.UpdateRequest{Actor: actor, IssueID: row.ID, ExpectedVersion: &row.RowVersion, ExpectedStatus: &row.Status, Patch: issueops.IssuePatch{Labels: issueops.LabelPatch{Add: []string{provides}}}})
	if err != nil {
		return nil, err
	}
	out["status"] = "shipped"
	out["label"] = provides
	return out, nil
}

func (s *Server) bdpOSSSwarmCreate(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	if s.cfg.OSSResolveIssue == nil || s.cfg.OSSWorkflow == nil || s.cfg.OSSWorkflow.SwarmPlan == nil {
		return nil, bdpFail("capability-not-supported", "swarm planning unavailable")
	}
	var input, coordinator string
	var force bool
	if err := c.decode("epicId", &input); err != nil {
		return nil, err
	}
	if strings.TrimSpace(input) == "" {
		return nil, bdpInvalid("epicId", "empty ID")
	}
	if err := c.decode("coordinator", &coordinator); err != nil {
		return nil, err
	}
	if err := c.decode("force", &force); err != nil {
		return nil, err
	}
	ctx := r.Context()
	id, err := s.cfg.OSSResolveIssue(ctx, input)
	if err != nil {
		return nil, err
	}
	plan, err := s.cfg.OSSWorkflow.SwarmPlan(ctx, id, force)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, fmt.Errorf("missing swarm plan")
	}
	if plan.Refusal != "" {
		return nil, bdpFail("precondition-failed", "%s", plan.Refusal)
	}
	if plan.Source == nil || plan.Source.ID != id || plan.Epic == nil || plan.Epic.ID == "" || plan.Analysis == nil {
		return nil, fmt.Errorf("invalid swarm plan")
	}
	epic := plan.Epic
	swarm := &types.Issue{ID: plan.SwarmID, Title: "Swarm: " + epic.Title,
		Description: fmt.Sprintf("Swarm molecule orchestrating epic %s.\n\nEpic: %s\nCoordinator: %s", epic.ID, epic.ID, coordinator),
		Status:      types.StatusOpen, Priority: epic.Priority, IssueType: types.TypeMolecule, MolType: types.MolTypeSwarm, Assignee: coordinator, CreatedBy: actor}
	source := issueops.Ref{ID: id}
	// Check the original input in the same transaction, without patching it.
	items := []issueops.ApplyItem{{Kind: issueops.ItemUpdate, Update: &issueops.UpdateItem{Target: source, ExpectedVersion: &plan.Source.RowVersion}}}
	create := func(key string, row *types.Issue) issueops.Ref {
		items = append(items, issueops.ApplyItem{Kind: issueops.ItemCreate, Create: &issueops.CreateItem{Key: key, Issue: row}})
		return issueops.Ref{Key: key}
	}
	edge := func(from, to issueops.Ref, kind types.DependencyType) {
		items = append(items, issueops.ApplyItem{Kind: issueops.ItemDepAdd, DepAdd: &issueops.DepAddItem{Source: from, Target: to, Type: kind}})
	}
	target := source
	if epic.ID != id {
		target = create("wrapper", epic)
		edge(source, target, types.DepParentChild)
	}
	edge(create("swarm", swarm), target, types.DepRelatesTo)
	apply, err := s.batchApplier(r)
	if err != nil {
		return nil, err
	}
	result, err := apply.ApplyBatch(ctx, issueops.ApplyBatchRequest{Actor: actor, Items: items})
	if err != nil {
		return nil, err
	}
	swarmID := result.Keys["swarm"]
	if swarmID == "" || epic.ID != id && result.Keys["wrapper"] != epic.ID {
		return nil, fmt.Errorf("missing committed swarm IDs")
	}
	return map[string]any{"swarm_id": swarmID, "epic_id": epic.ID, "coordinator": coordinator, "analysis": plan.Analysis}, nil
}

func (s *Server) bdpOSSSetMany(r *http.Request, c *bdpPkgCall) (any, error) {
	if s.cfg.OSSSetPublicConfig == nil {
		return nil, bdpFail("capability-not-supported", "public configuration writes disabled")
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var pairs []string
	if err := c.decode("pairs", &pairs); err != nil {
		return nil, bdpInvalid("pairs", "expected setting pairs")
	}
	rows, ok := config.PublicSettingBatch(pairs)
	if !ok {
		return nil, bdpInvalid("pairs", "expected unique public database settings")
	}
	for _, row := range rows {
		if row.Key == "status.custom" {
			if _, err := types.ParseCustomStatusConfig(row.Value); err != nil {
				return nil, bdpInvalid("pairs", "expected valid custom statuses")
			}
		}
	}
	if err := s.cfg.OSSSetPublicConfig(r.Context(), actor, rows); err != nil {
		return nil, bdpFail("temporarily-unavailable", "public settings transaction failed")
	}
	return rows, nil
}

func (s *Server) bdpOSSBranch(r *http.Request, c *bdpPkgCall) (any, error) {
	if !s.ossTrackerInstalled("beads-oss/branch") {
		return nil, bdpFail("capability-not-supported", "branch unavailable")
	}
	if _, err := bdpActorOr(r, ""); err != nil {
		return nil, err
	}
	allowed := make(map[string]bool)
	for _, name := range s.cfg.OSSBranchPolicy {
		allowed[name] = true
	}
	var requested string
	if c.has("name") {
		if err := c.decode("name", &requested); err != nil || requested == "" {
			return nil, bdpInvalid("name", "expected a branch name")
		}
		if !allowed[requested] || requested == s.cfg.OSSBranchPolicy[0] {
			return nil, bdpFail("forbidden", "branch name not authorized")
		}
	}
	current, branches, err := s.cfg.OSSBranchState(r.Context())
	if err != nil {
		return nil, bdpFail("temporarily-unavailable", "cannot read branch inventory")
	}
	deny := bdpFail("forbidden", "branch inventory outside approved scope")
	if current != s.cfg.OSSBranchPolicy[0] {
		return nil, deny
	}
	seen := map[string]bool{}
	for _, name := range branches {
		if !allowed[name] || seen[name] {
			return nil, deny
		}
		seen[name] = true
	}
	if !seen[current] {
		return nil, deny
	}
	if requested == "" {
		return map[string]any{"current": current, "branches": branches}, nil
	}
	if seen[requested] {
		return nil, bdpFail("precondition-failed", "branch already exists")
	}
	if err := s.cfg.OSSBranchCreate(r.Context(), requested); err != nil {
		return nil, bdpFail("temporarily-unavailable", "branch creation could not be confirmed")
	}
	return map[string]string{"created": requested}, nil
}
