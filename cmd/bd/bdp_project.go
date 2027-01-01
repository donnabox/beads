package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// projectReadCommands stages the JSON-only command pair for the pinned
// projection. Tests mount it under bdp in place of the RC4 commands.
// Leave the shipping command tree untouched until the coordinated cutover.
func projectReadCommands() []*cobra.Command {
	show := &cobra.Command{Use: "show <id> [id...]", Aliases: []string{"get"}, Short: "Read an issue by local ID", Args: cobra.MinimumNArgs(1)}
	show.Long = `Read whole issues by default. Multiple IDs return a JSON array in input
order, including duplicates and individual Problems. The highest exit code wins.
 The service expands authorized references,
then includes selected locations, then removes omissions. Identity and type
always remain. Repeat options to select multiple locations or names, for example

  bd bdp show item --expand owner --expand author --include /body --include /type --omit /body/private --omit /body/notes`
	show.Flags().StringArray("include", nil, "Include a JSON Pointer into the resource")
	show.Flags().StringArray("omit", nil, "Omit a JSON Pointer from the resource")
	show.Flags().StringArray("expand", nil, "Expand an authorized reference by local name")
	list := &cobra.Command{Use: "list", Short: "Read the current issue collection", Args: cobra.NoArgs}
	list.Flags().StringArrayP("limit", "n", nil, "Maximum number of issues (zero for all)")
	list.Flags().StringArray("scan", nil, "Order by ascending local ID")
	list.Flags().Lookup("scan").NoOptDefVal = "true"
	list.Flags().StringArray("after-id", nil, "Start strictly after this local ID (requires --scan)")
	for _, cmd := range []*cobra.Command{show, list} {
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.Annotations = map[string]string{skipStoreAnnotation: "1"}
		// Shadow the inherited scalar on these two commands only. Otherwise
		// pflag discards earlier scope selections before validation.
		cmd.Flags().StringArray("scope", nil, "BDP service URL (defaults to the saved connection)")
		help := "Response format (json)"
		if cmd == list {
			help = "Response format (json for all matches, page for one Page with its continuation)"
		}
		cmd.Flags().StringArray("output-format", nil, help)
		check := cmd.Args
		cmd.Args = func(cmd *cobra.Command, args []string) error {
			if err := check(cmd, args); err != nil {
				return projectUsage(cmd, err)
			}
			return nil
		}
		cmd.SetFlagErrorFunc(projectUsage)
		cmd.RunE = runProjectRead
	}
	return []*cobra.Command{show, list}
}

func projectUsage(cmd *cobra.Command, err error) error {
	fmt.Fprintln(cmd.ErrOrStderr(), "Error:", err)
	return &exitError{Code: 1}
}

// Read the parsed operands directly. GetStringArray round-trips through
// CSV, which can turn an explicit empty operand into an absent flag.
func projectOperands(flags *pflag.FlagSet, name string) []string {
	return flags.Lookup(name).Value.(pflag.SliceValue).GetSlice()
}

func runProjectRead(cmd *cobra.Command, args []string) error {
	fail := func(code int, msg string) error {
		fmt.Fprintln(cmd.ErrOrStderr(), "Error:", msg)
		return &exitError{Code: code}
	}
	flags := cmd.Flags()
	if flags.Changed("output-mode") {
		return fail(1, "--output-mode is retired, use --output-format")
	}
	formats := projectOperands(flags, "output-format")
	page := len(formats) == 1 && formats[0] == "page" && cmd.Name() == "list"
	if len(formats) > 1 || len(formats) == 1 && (!page && formats[0] != "json" || flags.Changed("json")) {
		return fail(1, "expected one --output-format (json, or page for list)")
	}
	scopes := projectOperands(flags, "scope")
	if len(scopes) > 1 {
		return fail(1, "expected one --scope")
	}
	scope := ""
	if len(scopes) == 1 {
		scope = scopes[0]
		u, err := url.Parse(scope)
		if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || u.User != nil || u.Scheme != "http" && u.Scheme != "https" || u.RawQuery != "" || u.ForceQuery || strings.Contains(scope, "#") {
			return fail(1, "invalid --scope URL")
		}
		if port := u.Port(); port != "" {
			if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
				return fail(1, "invalid --scope port")
			}
		}
	}
	limit := 0
	var selector wire.ProjectSelector
	var scan bool
	var after string
	if cmd.Name() == "list" {
		scans := projectOperands(flags, "scan")
		if len(scans) > 1 || len(scans) == 1 && scans[0] != "true" {
			return fail(1, "expected a single --scan")
		}
		scan = len(scans) == 1
		bounds := projectOperands(flags, "after-id")
		if len(bounds) > 1 || len(bounds) == 1 && (!scan || !wire.ValidProjectBoundary(bounds[0])) {
			return fail(1, "--after-id requires --scan and a single local ID")
		}
		if len(bounds) == 1 {
			after = bounds[0]
		}
		limits := projectOperands(flags, "limit")
		if len(limits) > 1 {
			return fail(1, "expected one --limit")
		}
		if len(limits) == 1 {
			n, err := strconv.ParseUint(limits[0], 10, 31)
			if err != nil {
				return fail(1, "--limit must be a nonnegative integer")
			}
			limit = int(n)
		}
	} else {
		for _, id := range args {
			if !wire.ValidProjectID(id) {
				return fail(1, "invalid project ID")
			}
		}
		if flags.Changed("include") {
			selector.Include = projectOperands(flags, "include")
		}
		if flags.Changed("omit") {
			selector.Omit = projectOperands(flags, "omit")
		}
		if flags.Changed("expand") {
			selector.Expand = projectOperands(flags, "expand")
		}
		if err := selector.Validate(); err != nil {
			return fail(1, err.Error())
		}
	}
	conn, _, err := dialBDPScope(scope)
	if err != nil {
		return err
	}
	var data json.RawMessage
	code := 0
	if page {
		data, err = conn.ProjectListPage(cmd.Context(), limit, scan, after)
	} else if scan {
		data, err = conn.ProjectScan(cmd.Context(), limit, after)
	} else if cmd.Name() == "list" {
		data, err = conn.ProjectList(cmd.Context(), limit)
	} else {
		var rows []wire.ProjectShowResult
		rows, err = conn.ProjectShowMany(cmd.Context(), args, selector)
		if err == nil {
			values := make([]json.RawMessage, len(rows))
			for i, row := range rows {
				values[i] = row.Body
				if row.Fault != nil {
					values[i] = row.Fault.Body
					code = max(code, projectFaultExit(row.Fault.Status))
				}
			}
			if len(values) == 1 {
				data = values[0]
			} else {
				data, err = json.Marshal(values)
			}
		}
	}
	if err != nil {
		if errors.Is(err, wire.ErrProjectLimit) || errors.Is(err, wire.ErrProjectExpansion) {
			return fail(1, err.Error())
		}
		var fault *wire.ProjectFault
		if !errors.As(err, &fault) {
			return fail(bdpExitOther, err.Error())
		}
		data = fault.Body
		code = projectFaultExit(fault.Status)
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), string(data)); err != nil {
		return fail(bdpExitOther, "writing project response failed")
	}
	if code != 0 {
		return &exitError{Code: code}
	}
	return nil
}

func projectFaultExit(status int) int {
	if status == 501 {
		return bdpExitNotSupported
	}
	if status >= 400 && status < 500 {
		return bdpExitClientError
	}
	return bdpExitOther
}
