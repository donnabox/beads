package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/jira"
	"github.com/steveyegge/beads/internal/linear"
	"github.com/steveyegge/beads/internal/notion"
	"github.com/steveyegge/beads/internal/tracker"
	"github.com/steveyegge/beads/internal/types"
)

func runOSSTrackerRead(cmd *cobra.Command, t httpclient.Target, member string) error {
	if len(cmd.Flags().Args()) != 0 {
		return HandleErrorRespectJSON("%s takes no arguments", member)
	}
	path := "synchronization/" + member
	raw, err := ossRead[json.RawMessage](cmd.Context(), t, path, nil)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	op := cat.Op("beads-oss/" + path)
	if op == nil || op.ValidateResult(raw) != nil {
		return HandleErrorRespectJSON("invalid tracker result")
	}
	if jsonOutput {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return HandleErrorRespectJSON("invalid tracker result")
		}
		return outputJSON(value)
	}
	return bdpPrint(cmd.OutOrStdout(), "text", raw, false)
}

// Never reflect URL userinfo, query parameters, fragments or parse errors.
func ossTrackerURL(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}

type ossTrackerGet func(context.Context, string) (string, error)
type ossTrackerSearch func(context.Context) ([]*types.Issue, error)

// Resolve credentials only on the service. Bind database lookups to the
// current request's reader, even when a native config helper uses Background.
func ossTrackerStatus(ctx context.Context, provider string, read ossTrackerGet, search ossTrackerSearch) (any, error) {
	var readErr error
	lookup := func(env func(string) string, yaml bool) func(context.Context, string) string {
		return ossTrackerLookup(ctx, read, &readErr, env, yaml)
	}
	switch provider {
	case "ado":
		c := readADOConfig(lookup(adoConfigToEnvVar, false))
		return adoStatusResult{Org: c.Org, Project: c.Project, Projects: c.Projects, HasToken: c.PAT != "", URL: ossTrackerURL(c.URL), Configured: validateADOConfig(c) == nil}, readErr
	case "github":
		c := readGitHubConfig(lookup(githubConfigToEnvVar, true))
		out := map[string]any{"configured": validateGitHubConfig(c) == nil, "owner": c.Owner, "repo": c.Repo}
		if v := ossTrackerURL(c.URL); v != "" {
			out["url"] = v
		}
		return out, readErr
	case "gitlab":
		c := readGitLabConfig(lookup(gitlabConfigToEnvVar, true))
		out := map[string]any{"configured": validateGitLabConfig(c) == nil, "url": ossTrackerURL(c.URL), "project_id": c.ProjectID}
		if c.GroupID != "" {
			out["group_id"] = c.GroupID
		}
		if c.DefaultProjectID != "" {
			out["default_project_id"] = c.DefaultProjectID
		}
		return out, readErr
	case "linear", "jira":
		db := lookup(nil, false)
		out := map[string]any{"last_sync": db(ctx, provider+".last_sync")}
		match := linear.IsLinearExternalRef
		if provider == "jira" {
			endpoint := db(ctx, "jira.url")
			projects := tracker.ResolveProjectIDs(nil, db(ctx, "jira.projects"), db(ctx, "jira.project"))
			out["jira_url"] = ossTrackerURL(endpoint)
			out["jira_projects"] = projects
			out["jira_project"] = ""
			if len(projects) > 0 {
				out["jira_project"] = projects[0]
			}
			out["configured"] = endpoint != "" && len(projects) > 0
			match = func(ref string) bool { return jira.IsJiraExternalRef(ref, endpoint) }
		} else {
			get := lookup(linearConfigToEnvVar, true)
			teams := tracker.ResolveProjectIDs(nil, get(ctx, "linear.team_ids"), get(ctx, "linear.team_id"))
			api := get(ctx, "linear.api_key") != ""
			oauth := get(ctx, "linear.oauth_client_id") != "" && get(ctx, "linear.oauth_client_secret") != ""
			mode := "none"
			if oauth {
				mode = "oauth"
			} else if api {
				mode = "api_key"
			}
			out["configured"] = (api || oauth) && len(teams) > 0
			out["has_api_key"] = api
			out["has_oauth"] = oauth
			out["auth_mode"] = mode
			out["team_ids"] = teams
			out["team_id"] = ""
			if len(teams) > 0 {
				out["team_id"] = teams[0]
			}
		}
		if readErr != nil {
			return nil, readErr
		}
		issues, err := search(ctx)
		if err != nil {
			return nil, errors.New("tracker issue inventory unavailable")
		}
		linked, pending := 0, 0
		for _, issue := range issues {
			if issue.ExternalRef == nil {
				pending++
			} else if match(*issue.ExternalRef) {
				linked++
			}
		}
		out["total_issues"] = len(issues)
		out["pending_push"] = pending
		out["with_"+provider+"_ref"] = linked
		return out, nil
	default:
		return nil, errors.New("unknown tracker")
	}
}

func ossTrackerLookup(ctx context.Context, read ossTrackerGet, readErr *error, env func(string) string, yaml bool) func(context.Context, string) string {
	return func(_ context.Context, key string) string {
		if *readErr != nil {
			return ""
		}
		if yaml && config.IsYamlOnlyKey(key) {
			if v := config.GetString(key); v != "" {
				return v
			}
		} else {
			v, err := read(ctx, key)
			if err != nil {
				*readErr = errors.New("tracker settings unavailable")
				return ""
			}
			if v != "" {
				return v
			}
		}
		if env != nil {
			return os.Getenv(env(key))
		}
		return ""
	}
}

// The server explicitly opts into each account's inventory. Resolve settings
// inside the workspace snapshot and release it before doing any network I/O.
type ossTrackerQuery func(context.Context, ossTrackerGet, trackerIssueSearch) (any, error)
type ossTrackerRequest func(context.Context) (any, error)

func ossTrackerReads(snapshot func(context.Context, ossTrackerQuery) (any, error)) map[string]func(context.Context) (any, error) {
	reads := map[string]func(context.Context) (any, error){}
	for _, p := range splitCSV(config.PrivateGetenv("BD_EXPERIMENTAL_OSS_TRACKERS")) {
		verbs, ok := map[string][]string{"ado": {"status", "projects"}, "github": {"status", "repos"}, "gitlab": {"status", "projects"}, "jira": {"status"}, "linear": {"status", "teams"}, "notion": {"status"}}[p]
		if !ok {
			continue
		}
		for _, verb := range verbs {
			member := p + "/" + verb
			reads[member] = func(ctx context.Context) (any, error) {
				value, err := snapshot(ctx, func(ctx context.Context, get ossTrackerGet, search trackerIssueSearch) (any, error) {
					if verb == "status" && p != "notion" {
						return ossTrackerStatus(ctx, p, get, search.all)
					}
					return prepareOSSTrackerRequest(ctx, member, get)
				})
				if err != nil {
					return nil, err
				}
				if call, ok := value.(ossTrackerRequest); ok {
					return call(ctx)
				}
				return value, nil
			}
		}
	}
	return reads
}

func prepareOSSTrackerRequest(ctx context.Context, member string, get ossTrackerGet) (ossTrackerRequest, error) {
	missing := errors.New("tracker configuration unavailable")
	var readErr error
	switch member {
	case "github/repos":
		cfg := readGitHubConfig(ossTrackerLookup(ctx, get, &readErr, githubConfigToEnvVar, true))
		if readErr != nil || cfg.Token == "" {
			return nil, missing
		}
		return func(ctx context.Context) (any, error) {
			client, err := getGitHubClient(cfg)
			if err != nil {
				return nil, err
			}
			repos, err := client.ListRepositories(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]string, 0, len(repos))
			for _, r := range repos {
				out = append(out, r.FullName)
			}
			return out, nil
		}, nil
	case "ado/projects":
		cfg := readADOConfig(ossTrackerLookup(ctx, get, &readErr, adoConfigToEnvVar, false))
		if readErr != nil || cfg.PAT == "" || (cfg.Org == "" && cfg.URL == "") {
			return nil, missing
		}
		return func(ctx context.Context) (any, error) {
			client, err := getADOClient(cfg)
			if err != nil {
				return nil, err
			}
			projects, err := client.ListProjects(ctx)
			if err != nil {
				return nil, err
			}
			if projects == nil {
				return []any{}, nil
			}
			for i := range projects {
				projects[i].URL = ossTrackerURL(projects[i].URL)
			}
			return projects, nil
		}, nil
	case "gitlab/projects":
		cfg := readGitLabConfig(ossTrackerLookup(ctx, get, &readErr, gitlabConfigToEnvVar, true))
		if readErr != nil || validateGitLabConfig(cfg) != nil {
			return nil, missing
		}
		return func(ctx context.Context) (any, error) {
			client, err := getGitLabClient(cfg)
			if err != nil {
				return nil, err
			}
			projects, err := client.ListProjects(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]map[string]any, 0, len(projects))
			for _, p := range projects {
				out = append(out, map[string]any{"id": p.ID, "name": p.Name, "path_with_namespace": p.PathWithNamespace, "web_url": ossTrackerURL(p.WebURL)})
			}
			return out, nil
		}, nil
	case "linear/teams":
		endpoint, err := get(ctx, "linear.api_endpoint")
		if err != nil {
			return nil, missing
		}
		return func(ctx context.Context) (any, error) {
			client, err := buildLinearClientAPIOnly(ctx, "", desiredSettings{"linear.api_endpoint": endpoint})
			if err != nil {
				return nil, err
			}
			teams, err := client.FetchTeams(ctx)
			if err != nil {
				return nil, err
			}
			out := make([]map[string]string, 0, len(teams))
			for _, t := range teams {
				out = append(out, map[string]string{"id": t.ID, "name": t.Name, "key": t.Key})
			}
			return out, nil
		}, nil
	case "notion/status":
		settings := desiredSettings{}
		for _, key := range []string{"notion.data_source_id", "notion.view_url", "notion.token"} {
			value, err := get(ctx, key)
			if err != nil {
				return nil, missing
			}
			settings[key] = value
		}
		cfg := getNotionConfigWithReader(ctx, settings)
		auth, err := notion.ResolveAuth(ctx, settings)
		if err != nil {
			return nil, missing
		}
		return func(ctx context.Context) (any, error) {
			result := notion.StatusResponse{Configured: validateNotionConfig(cfg, auth) == nil, DataSourceID: cfg.DataSourceID, ViewURL: ossTrackerURL(cfg.ViewURL), Auth: &notion.StatusAuth{OK: auth != nil}}
			if !result.Configured {
				result.Error = "Notion is not configured"
				return result, nil
			}
			client := newNotionStatusClient(auth.Token)
			user, err := client.GetCurrentUser(ctx)
			result.Auth = &notion.StatusAuth{OK: err == nil, Source: string(auth.Source)}
			if err != nil {
				result.Error = "Notion authentication check failed"
			} else {
				result.Auth.User = statusUserFromNotionUser(user)
			}
			ds, err := client.RetrieveDataSource(ctx, cfg.DataSourceID)
			if err != nil {
				result.Error = "Notion data source unavailable"
				return result, nil
			}
			result.Database = &notion.StatusDatabase{ID: ds.ID, Title: notion.DataSourceTitle(ds.Title), URL: ossTrackerURL(ds.URL)}
			result.Schema = notion.ValidateDataSourceSchema(ds)
			result.Ready = result.Auth.OK && len(result.Schema.Missing) == 0
			return result, nil
		}, nil
	default:
		return nil, missing
	}
}
