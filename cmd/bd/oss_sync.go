package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/ado"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/github"
	"github.com/steveyegge/beads/internal/gitlab"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/jira"
	"github.com/steveyegge/beads/internal/linear"
	"github.com/steveyegge/beads/internal/notion"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/tracker"
	"github.com/steveyegge/beads/internal/types"
)

func ossTrackerWriteMember(path string) string {
	p, verb, ok := strings.Cut(path, " ")
	if !ok || !slices.Contains([]string{"ado", "github", "gitlab", "jira", "linear", "notion"}, p) {
		return ""
	}
	switch verb {
	case "sync", "pull", "push":
		return p + "/" + verb
	case "init", "connect":
		if p == "notion" {
			return p + "/" + verb
		}
	}
	return ""
}

// Bind only explicit command flags. Inherited options (including credentials
// or local paths) never become tracker arguments. Preserve false and order.
func ossTrackerArguments(cmd *cobra.Command, member string, args []string) ([]wire.CallArgument, error) {
	var params []wire.CallArgument
	if len(args) > 0 {
		switch {
		case strings.HasSuffix(member, "/pull"):
			params = append(params, ossArg("refs", args))
		case strings.HasSuffix(member, "/push"):
			params = append(params, ossArg("beadIds", args))
		default:
			return nil, errors.New("unexpected positional tracker arguments")
		}
	}
	var err error
	cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if !f.Changed || err != nil {
			return
		}
		parts := strings.Split(f.Name, "-")
		key := parts[0]
		for _, part := range parts[1:] {
			if part != "" {
				key += strings.ToUpper(part[:1]) + part[1:]
			}
		}
		switch key {
		case "dryRun", "areaPath", "bootstrapMatch", "issues", "iterationPath", "noCreate", "parent", "preferAdo", "preferLocal", "preferNewer", "project", "pullOnly", "pushOnly", "reconcile", "states", "types", "preferGithub", "assignee", "excludeType", "label", "milestone", "noEphemeral", "preferGitlab", "type", "createOnly", "preferJira", "pull", "push", "state", "relations", "includeEphemeral", "milestones", "noWait", "preferLinear", "pullIfStale", "team", "threshold", "updateRefs", "preferNotion", "title", "url":
		default:
			err = errors.New("unsupported tracker flag")
			return
		}
		var value any
		switch f.Value.Type() {
		case "bool":
			value, err = cmd.Flags().GetBool(f.Name)
		case "stringSlice":
			value, err = cmd.Flags().GetStringSlice(f.Name)
		case "stringArray":
			value, err = cmd.Flags().GetStringArray(f.Name)
		case "string", "duration":
			value = f.Value.String()
		default:
			err = errors.New("unsupported tracker argument type")
		}
		if err == nil {
			params = append(params, ossArg(key, value))
		}
	})
	return params, err
}

func ossTrackerRoute(local func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		target, ok := ossDetailTarget()
		if !ok {
			return local(cmd, args)
		}
		if readonlyMode {
			return HandleErrorRespectJSON("tracker writes are unavailable in read-only mode")
		}
		member := ossTrackerWriteMember(commandRegistryPath(cmd))
		if member == "" {
			return HandleErrorRespectJSON("unknown tracker operation")
		}
		params, err := ossTrackerArguments(cmd, member, args)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		path := "synchronization/" + member
		raw, err := ossWriteWorkflow[json.RawMessage](target, path, params...)
		if err != nil {
			return ossCallFailure(err)
		}
		cat, err := bdpcatalog.OSSPilot()
		if err != nil {
			return HandleErrorRespectJSON("tracker catalog unavailable")
		}
		op := cat.Op("beads-oss/" + path)
		var result struct {
			Success *bool             `json:"success"`
			Errors  int               `json:"errors"`
			Stats   tracker.SyncStats `json:"stats"`
		}
		if op == nil || op.ValidateResult(raw) != nil || json.Unmarshal(raw, &result) != nil {
			return HandleErrorRespectJSON("invalid tracker result")
		}
		if jsonOutput {
			err = outputJSON(raw)
		} else {
			err = bdpPrint(cmd.OutOrStdout(), "text", raw, false)
		}
		if err != nil {
			return err
		}
		if (result.Success != nil && !*result.Success) || result.Errors > 0 || result.Stats.Errors > 0 {
			return &exitError{Code: 1}
		}
		return nil
	}
}

type ossTrackerArgs map[string]json.RawMessage

// Wire types and unknown keys are checked by the installed operation schema.
func (a ossTrackerArgs) flag(key string) bool { return string(a[key]) == "true" }
func (a ossTrackerArgs) str(key string) string {
	var s string
	if json.Unmarshal(a[key], &s) != nil {
		return ""
	}
	return s
}
func (a ossTrackerArgs) list(key string) []string {
	var s []string
	if json.Unmarshal(a[key], &s) != nil {
		return nil
	}
	return s
}

var ossTrackerID = regexp.MustCompile(`^[[:alnum:]][[:alnum:]_.-]*$`)

var errOSSSelection = errors.New("tracker selection is not supported by the configured service")

func (a ossTrackerArgs) options(provider, verb string) (tracker.SyncOptions, error) {
	o := tracker.SyncOptions{DryRun: a.flag("dryRun"), CreateOnly: a.flag("createOnly"), ConflictResolution: tracker.ConflictTimestamp}
	switch verb {
	case "push":
		o.Push = true
		o.IssueIDs = a.list("beadIds")
	case "pull":
		o.Pull = true
		o.IssueIDs = a.list("refs")
	case "sync":
		o.Pull = !(a.flag("pushOnly") || a.flag("push"))
		o.Push = !(a.flag("pullOnly") || a.flag("pull") || a.flag("pullIfStale"))
		if !o.Pull && !o.Push {
			return o, errOSSSelection
		}
		o.ParentID = a.str("parent")
		if a["parent"] != nil && (!o.Push || strings.TrimSpace(o.ParentID) == "" || a["issues"] != nil) {
			return o, errOSSSelection
		}
		if o.ParentID != "" {
			o.Pull = false
		}
		if !o.Pull && (a["areaPath"] != nil || a["iterationPath"] != nil || a["label"] != nil || a["milestone"] != nil || a["assignee"] != nil || a.flag("relations") || a.flag("milestones") || (provider == "gitlab" && a["project"] != nil)) {
			return o, errOSSSelection
		}
		if a["issues"] != nil {
			o.IssueIDs = splitCSV(a.str("issues"))
			if len(o.IssueIDs) == 0 {
				return o, errOSSSelection
			}
		}
		if a.flag("preferLocal") {
			o.ConflictResolution = tracker.ConflictLocal
		}
		if a.flag("prefer" + strings.ToUpper(provider[:1]) + provider[1:]) {
			o.ConflictResolution = tracker.ConflictExternal
		}
		if provider == "jira" || provider == "linear" || provider == "notion" {
			o.State = a.str("state")
			if a["state"] == nil {
				o.State = "all"
			}
			if !slices.Contains([]string{"all", "open", "closed"}, o.State) {
				return o, errOSSSelection
			}
		}
	default:
		return o, errOSSSelection
	}
	seen := map[string]bool{}
	for _, id := range o.IssueIDs {
		if !ossTrackerID.MatchString(id) || seen[id] {
			return o, errOSSSelection
		}
		seen[id] = true
	}
	if o.ParentID != "" && !ossTrackerID.MatchString(o.ParentID) {
		return o, errOSSSelection
	}
	switch provider {
	case "gitlab":
		if verb == "sync" {
			o.ExcludeEphemeral = a["noEphemeral"] == nil || a.flag("noEphemeral")
			o.TypeFilter = parseTypeList(a.str("type"))
			o.ExcludeTypes = parseTypeList(a.str("excludeType"))
			if len(o.TypeFilter) == 0 && len(o.ExcludeTypes) == 0 {
				o.ExcludeTypes = []types.IssueType{types.TypeMolecule, types.TypeMessage, types.TypeEvent}
			}
		}
	case "linear":
		o.ExcludeEphemeral = !a.flag("includeEphemeral")
		for _, t := range a.list("type") {
			o.TypeFilter = append(o.TypeFilter, types.IssueType(strings.ToLower(t)))
		}
		for _, t := range a.list("excludeType") {
			o.ExcludeTypes = append(o.ExcludeTypes, types.IssueType(strings.ToLower(t)))
		}
		o.DependencySources = linearPullDependencySources(a.flag("relations"))
	case "notion":
		o.ExcludeEphemeral = true
	}
	return o, nil
}

// An allow-list entry is an exact provider/verb. Read opt-in alone never
// grants write access. The dedicated local Jira fixture cannot push.
func ossTrackerWrites(opts serveOptions, st tracker.Store, provider uow.UnitOfWorkProvider) map[string]func(context.Context, map[string]json.RawMessage, string) (any, error) {
	if st == nil || opts.Protocol != "bdp" || opts.AllowNonLoopback {
		return nil
	}
	providers := splitCSV(config.PrivateGetenv("BD_EXPERIMENTAL_OSS_TRACKERS"))
	enabled := splitCSV(config.PrivateGetenv("BD_EXPERIMENTAL_OSS_TRACKER_WRITES"))
	writes := map[string]func(context.Context, map[string]json.RawMessage, string) (any, error){}
	gate := make(chan struct{}, 1)
	for _, member := range enabled {
		p, verb, ok := strings.Cut(member, "/")
		if !ok || ossTrackerWriteMember(p+" "+verb) != member || !slices.Contains(providers, p) {
			continue
		}
		var fixture tracker.IssueTracker
		if member == "jira/pull" && config.PrivateGetenv("BD_EXPERIMENTAL_OSS_JIRA_PULL_PORT") != "" {
			var err error
			fixture, err = jira.NewLoopbackPull(config.PrivateGetenv("BD_EXPERIMENTAL_OSS_JIRA_PULL_PORT"), config.PrivateGetenv("BD_EXPERIMENTAL_OSS_JIRA_PULL_PROJECT"))
			if err != nil {
				continue
			}
		} else if opts.Auth == nil || opts.InsecureNoAuth {
			continue
		}
		if verb == "init" || verb == "connect" {
			if provider == nil || config.PrivateGetenv("NOTION_TOKEN") == "" || config.PrivateGetenv("BD_EXPERIMENTAL_OSS_NOTION_TARGET") == "" {
				continue
			}
		}
		writes[member] = func(ctx context.Context, raw map[string]json.RawMessage, actor string) (any, error) {
			a := ossTrackerArgs(raw)
			if p == "linear" && verb == "sync" && !a.flag("noWait") {
				select {
				case gate <- struct{}{}:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			} else {
				select {
				case gate <- struct{}{}:
				default:
					return nil, errors.New("tracker busy")
				}
			}
			defer func() { <-gate }()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if verb == "init" || verb == "connect" {
				return ossNotionSetup(ctx, provider, verb, a)
			}
			o, err := a.options(p, verb)
			if err != nil {
				return nil, err
			}
			if fixture != nil {
				return tracker.NewEngine(fixture, st, actor).PullSelected(ctx, o.IssueIDs, o.DryRun)
			}
			tr, err := tracker.NewTracker(p)
			if err != nil {
				return nil, err
			}
			defer func() { _ = tr.Close() }()
			return runOSSTracker(ctx, st, tr, p, verb, a, actor, o)
		}
	}
	return writes
}

func ossLinearFresh(ctx context.Context, st tracker.Store, a ossTrackerArgs) (any, error) {
	threshold := linear.DefaultStaleThreshold
	if a["threshold"] != nil {
		d, err := time.ParseDuration(a.str("threshold"))
		if err != nil || d < 0 {
			return nil, errOSSSelection
		}
		threshold = d
	}
	if !a.flag("pullIfStale") {
		return nil, nil
	}
	stamp, err := st.GetLocalMetadata(ctx, "linear.last_sync")
	if err != nil || stamp == "" {
		return nil, err
	}
	last, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return nil, err
	}
	if age := time.Since(last); age < threshold {
		return map[string]any{"is_fresh": true, "skipped": true, "age": linear.FormatAge(age), "last_pull": stamp}, nil
	}
	return nil, nil
}

func runOSSTracker(ctx context.Context, base tracker.Store, tr tracker.IssueTracker, p, verb string, a ossTrackerArgs, actor string, o tracker.SyncOptions) (any, error) {
	if actor == "" || (!o.Pull && !o.Push) {
		return nil, errOSSSelection
	}
	st := &tracker.ServiceStore{Store: base, Dry: o.DryRun}
	if o.Push {
		st.Order = o.IssueIDs
		st.SkipPushBacklinks = p == "linear" && a["updateRefs"] != nil && !a.flag("updateRefs")
	}
	if p == "linear" && verb == "sync" {
		v, err := ossLinearFresh(ctx, st, a)
		if v != nil || err != nil {
			return v, err
		}
	}
	if p == "ado" && (a.flag("reconcile") || (a.flag("bootstrapMatch") && (!o.Pull || o.Push || len(o.IssueIDs) > 0))) {
		// These native modes require access to the local administrative store.
		return nil, errOSSSelection
	}
	if err := tr.Init(ctx, st); err != nil {
		return nil, err
	}
	// Restrict request-supplied project selectors to a subset of the
	// administrator's configuration, before any content is fetched or pushed.
	narrow := func(selected, allowed []string) bool {
		for _, v := range selected {
			if !slices.Contains(allowed, v) {
				return false
			}
		}
		return true
	}
	engine := tracker.NewEngine(tr, st, actor)
	switch t := tr.(type) {
	case *jira.Tracker:
		if ids := a.list("project"); len(ids) > 0 {
			if !narrow(ids, t.ProjectKeys()) {
				return nil, errOSSSelection
			}
			t.SetProjectKeys(ids)
			if err := t.Init(ctx, st); err != nil {
				return nil, err
			}
		}
		engine.PushHooks = buildJiraPushHooksForStore(ctx, st)
	case *ado.Tracker:
		if ids := a.list("project"); len(ids) > 0 {
			if !narrow(ids, t.Projects()) {
				return nil, errOSSSelection
			}
			t.SetProjects(ids)
			if err := t.Init(ctx, st); err != nil {
				return nil, err
			}
		}
		filters := map[string]string{}
		for arg, key := range map[string]string{"areaPath": "area_path", "iterationPath": "iteration_path", "types": "types", "states": "states"} {
			value, err := st.GetConfig(ctx, "ado.filter."+key)
			if err != nil {
				return nil, err
			}
			if a[arg] != nil {
				value = a.str(arg)
			}
			filters[arg] = value
		}
		f := &ado.PullFilters{AreaPath: filters["areaPath"], IterationPath: filters["iterationPath"], WorkItemTypes: splitCSV(filters["types"]), States: splitCSV(filters["states"])}
		if err := f.Validate(); err != nil {
			return nil, err
		}
		t.SetFilters(f)
		engine.PushHooks = buildADOPushHooks(t.FieldMapper(), t.IsExternalRef, f, a.flag("noCreate"))
	case *linear.Tracker:
		if ids := a.list("team"); len(ids) > 0 {
			if !narrow(ids, t.TeamIDs()) {
				return nil, errOSSSelection
			}
			t.SetTeamIDs(ids)
			if err := t.Init(ctx, st); err != nil {
				return nil, err
			}
		} else if o.Push && len(t.TeamIDs()) > 1 {
			return nil, errOSSSelection
		}
		if o.Push {
			if err := t.ValidatePushStateMappings(ctx); err != nil {
				return nil, err
			}
		}
		applyLinearExcludeIDConfig(ctx, st, &o)
		engine.PushHooks = buildLinearPushHooksForStore(ctx, st, t, o.ParentID != "" || len(o.IssueIDs) > 0)
		engine.PullHooks = buildLinearPullHooksForStore(ctx, st, linearPullHookOptions{DryRun: o.DryRun, Actor: actor, Milestones: a.flag("milestones")})
	case *github.Tracker:
		engine.PushHooks = buildGitHubPushHooks(t)
	case *gitlab.Tracker:
		f := &gitlab.IssueFilter{Labels: a.str("label"), Milestone: a.str("milestone"), Assignee: a.str("assignee")}
		if a["project"] != nil {
			id, err := strconv.Atoi(a.str("project"))
			if err != nil || id <= 0 || t.GitLabClient().GroupID == "" {
				return nil, errOSSSelection
			}
			f.ProjectID = id
		}
		if *f != (gitlab.IssueFilter{}) {
			t.SetFilter(f)
		}
		engine.PushHooks = buildGitLabPushHooks()
	case *notion.Tracker:
		prefix, err := st.GetConfig(ctx, "notion.push_prefix")
		if err != nil {
			return nil, err
		}
		label, err := st.GetConfig(ctx, "notion.push_label")
		if err != nil {
			return nil, err
		}
		engine.PushHooks = &tracker.PushHooks{ShouldPush: func(row *types.Issue) bool {
			return row != nil && notion.SupportsIssueType(row.IssueType, nil) && shouldPushNotionIssue(row, t, prefix, label)
		}}
	}
	if err := tr.Validate(); err != nil {
		return nil, err
	}
	if o.Pull && engine.PullHooks == nil && p != "jira" {
		prefix, err := st.GetConfig(ctx, "issue_prefix")
		if err != nil {
			return nil, err
		}
		if prefix == "" {
			prefix = "bd"
		}
		engine.PullHooks = &tracker.PullHooks{GenerateID: func(_ context.Context, row *types.Issue) error {
			if row.ID == "" {
				row.ID = generateIssueID(prefix)
			}
			return nil
		}}
	}
	var bootstrap ossADOBootstrap
	if t, ok := tr.(*ado.Tracker); ok && o.Pull && (a.flag("noCreate") || a.flag("bootstrapMatch")) {
		if err := bootstrap.bind(ctx, st, t, actor, engine.PullHooks, a.flag("bootstrapMatch"), a.flag("noCreate")); err != nil {
			return nil, err
		}
	}
	result, err := engine.Sync(ctx, o)
	if err != nil {
		return nil, err
	}
	if bootstrap.err != nil {
		return nil, bootstrap.err
	}
	value, err := finishOSSTracker(ctx, st, tr, p, verb, a, o, result)
	if r, ok := value.(adoSyncResult); ok {
		r.BootstrapMatched = bootstrap.matches
		return r, err
	}
	return value, err
}

func finishOSSTracker(ctx context.Context, st *tracker.ServiceStore, tr tracker.IssueTracker, p, verb string, a ossTrackerArgs, o tracker.SyncOptions, result *tracker.SyncResult) (any, error) {
	stats := result.Stats
	warned := len(result.Warnings) > 0
	warn := func(string) { warned = true }
	var links, skipped, milestones int
	if result.Success && stats.Errors == 0 && o.Push {
		switch t := tr.(type) {
		case *linear.Tracker:
			if verb == "sync" && a["team"] == nil && !syncIsScoped(&o) {
				var notices []string
				reconcileLinearParentsForStore(ctx, st, t, o.DryRun, true, &notices)
				warned = warned || len(notices) > 0
			}
		case *gitlab.Tracker:
			links, skipped, milestones = pushGitLabDependencyLinks(ctx, t, st, o, o.DryRun, io.Discard, warn)
		case *ado.Tracker:
			// The native ADO link helper acts on all work items. Never run it
			// for a selection or preview.
			if verb == "sync" && !o.DryRun && len(o.IssueIDs) == 0 && o.ParentID == "" && a["project"] == nil && a["areaPath"] == nil && a["iterationPath"] == nil && a["types"] == nil && a["states"] == nil {
				var notices []string
				links, notices = pushADOLinks(ctx, ado.NewLinkResolver(t.ADOClient()), t, st, warn)
				warned = warned || len(notices) > 0
			}
		case *github.Tracker:
			issues, err := st.AllIssues(ctx)
			if err != nil {
				return nil, err
			}
			data, notices := collectGitHubLinksForIssues(ctx, st, t.RefScope(), o, issues)
			warned = warned || len(notices) > 0
			if resolver := t.LinkResolver(); resolver != nil && len(data.DesiredLinks) > 0 {
				outcome := resolver.PushLinks(ctx, data.DesiredLinks, github.PushLinkOptions{DryRun: o.DryRun})
				warned = warned || len(outcome.Errors) > 0 || outcome.UnsupportedSkipped > 0 || outcome.SourceMissing > 0
			}
		}
	}
	// Do not leak native API warnings, URLs, user data or credentials through
	// success values. A partial pull cannot move a complete scope's watermark.
	result.Error = ""
	result.LastSync = ""
	result.Warnings = nil
	if warned {
		result.Warnings = []string{"tracker reported warnings; inspect service state before retrying"}
	}
	if stats.Errors != 0 || !result.Success || warned {
		result.Success = false
		result.Error = "tracker synchronization incomplete"
		if stats.Errors == 0 {
			stats.Errors = 1
		}
	} else if !o.DryRun && o.Pull {
		suffix := ".last_sync"
		for _, key := range []string{"project", "areaPath", "iterationPath", "types", "states", "team", "label", "milestone", "assignee", "type", "excludeType"} {
			if a[key] != nil {
				suffix = ".last_selected_pull"
			}
		}
		if len(o.IssueIDs) > 0 || o.ParentID != "" || o.CreateOnly || a.flag("noCreate") || (o.State != "" && o.State != "all") {
			suffix = ".last_selected_pull"
		}
		if st.PendingCursor == "" {
			return nil, errOSSSelection
		}
		if err := st.Store.SetLocalMetadata(ctx, tr.ConfigPrefix()+suffix, st.PendingCursor); err != nil {
			return nil, err
		}
		result.LastSync = st.PendingCursor
	}
	result.Stats = stats
	if p == "ado" && verb == "sync" {
		return adoSyncResult{DryRun: o.DryRun, LinksPushed: links, Pulled: stats.Pulled, Pushed: stats.Pushed, Updated: stats.Updated, Created: stats.Created, Skipped: stats.Skipped, Conflicts: stats.Conflicts, Errors: stats.Errors, Warnings: result.Warnings}, nil
	}
	if p == "gitlab" && verb != "pull" {
		return gitlabSyncResult{DryRun: o.DryRun, LinksPushed: links, LinksLicenseSkipped: skipped, MilestonesUpdated: milestones, Pulled: stats.Pulled, Pushed: stats.Pushed, Updated: stats.Updated, Created: stats.Created, Skipped: stats.Skipped, Conflicts: stats.Conflicts, Errors: stats.Errors, Warnings: result.Warnings}, nil
	}
	return result, nil
}

// Stage the native setup helper's two config changes, then save together.
type ossNotionConfig map[string]string

func (c ossNotionConfig) SetConfig(_ context.Context, k, v string) error { c[k] = v; return nil }
func (c ossNotionConfig) DeleteConfig(_ context.Context, k string) error { delete(c, k); return nil }

func ossNotionSetup(ctx context.Context, provider uow.UnitOfWorkProvider, verb string, a ossTrackerArgs) (notionSetupResult, error) {
	var out notionSetupResult
	target := config.PrivateGetenv("BD_EXPERIMENTAL_OSS_NOTION_TARGET")
	token := config.PrivateGetenv("NOTION_TOKEN")
	if provider == nil || target == "" || token == "" {
		return out, errOSSSelection
	}
	client := newNotionSetupClient(token)
	pending := ossNotionConfig{}
	var err error
	switch verb {
	case "init":
		if a.str("parent") != target {
			return out, errOSSSelection
		}
		title := a.str("title")
		if a["title"] == nil {
			title = notion.DefaultDatabaseTitle
		}
		out, err = runNotionInitAfterValidation(ctx, client, target, title, pending, pending)
	case "connect":
		if a.str("url") != target || !strings.HasPrefix(target, "https://") || ossTrackerURL(target) == "" {
			return out, errOSSSelection
		}
		out, err = runNotionConnectAfterValidation(ctx, client, target, pending, pending)
	default:
		return out, errOSSSelection
	}
	if err != nil {
		return notionSetupResult{}, err
	}
	out.ViewURL = ossTrackerURL(out.ViewURL)
	err = uow.RunTx(ctx, provider, func(ctx context.Context, uw uow.UnitOfWork) (string, error) {
		cfg := uw.ConfigUseCase()
		if err := cfg.SetConfig(ctx, "notion.data_source_id", pending["notion.data_source_id"]); err != nil {
			return "", err
		}
		const message = "bd: configure Notion tracker"
		if value, ok := pending["notion.view_url"]; ok {
			return message, cfg.SetConfig(ctx, "notion.view_url", value)
		}
		_, err := cfg.DeleteConfigWithOutcome(ctx, "notion.view_url")
		return message, err
	})
	return out, err
}

// Bootstrap matching is scoped to this request's store, never the native
// command's global store. An ambiguous candidate is not a new issue.
type ossADOBootstrap struct {
	matches int
	err     error
}

func (b *ossADOBootstrap) bind(ctx context.Context, st *tracker.ServiceStore, t *ado.Tracker, actor string, hooks *tracker.PullHooks, match, noCreate bool) error {
	rows, err := st.AllIssues(ctx)
	if err != nil {
		return err
	}
	byID := map[string]*types.Issue{}
	for _, row := range rows {
		byID[row.ID] = row
	}
	index := ado.BuildBootstrapIndex(rows)
	matcher := ado.NewBootstrapMatcher(t.FieldMapper(), true)
	hooks.ShouldImport = func(ext *tracker.TrackerIssue) bool {
		if b.err != nil {
			return false
		}
		ref := t.BuildExternalRef(ext)
		existing, err := st.GetIssueByExternalRef(ctx, ref)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			b.err = err
			return false
		}
		if existing != nil {
			return true
		}
		if !match {
			return !noCreate
		}
		candidate := matcher.FindMatchIndexed(ext, index)
		if candidate.Candidates > 1 {
			b.err = errOSSSelection
			return false
		}
		if !candidate.Matched {
			return !noCreate
		}
		b.err = st.BindBootstrap(ctx, byID[candidate.BeadsID], ref, actor)
		if b.err != nil {
			return false
		}
		delete(byID, candidate.BeadsID)
		b.matches++
		return true
	}
	return nil
}
