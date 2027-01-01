package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// projectReadCommands stages the JSON-only command pair for the pinned
// projection. Tests mount it under bdp in place of the RC4 commands.
// Leave the shipping command tree untouched until the coordinated cutover.
func projectReadCommands() []*cobra.Command {
	show := &cobra.Command{Use: "show <id>", Aliases: []string{"get"}, Short: "Read one whole issue by local ID", Args: cobra.ExactArgs(1)}
	list := &cobra.Command{Use: "list", Short: "Read the current issue collection", Args: cobra.NoArgs}
	list.Flags().StringArrayP("limit", "n", nil, "Maximum number of issues (zero for all)")
	for _, cmd := range []*cobra.Command{show, list} {
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.Annotations = map[string]string{skipStoreAnnotation: "1"}
		cmd.Flags().StringArray("output-format", nil, "Response format (json)")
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

func runProjectRead(cmd *cobra.Command, args []string) error {
	fail := func(code int, msg string) error {
		fmt.Fprintln(cmd.ErrOrStderr(), "Error:", msg)
		return &exitError{Code: code}
	}
	flags := cmd.Flags()
	if flags.Changed("output-mode") {
		return fail(1, "--output-mode is retired, use --output-format")
	}
	formats, err := flags.GetStringArray("output-format")
	if err != nil || len(formats) > 1 || len(formats) == 1 && (formats[0] != "json" || flags.Changed("json")) {
		return fail(1, "expected a single --output-format json")
	}
	scope, err := flags.GetString("scope")
	if err != nil {
		return fail(1, "missing scope option")
	}
	if flags.Changed("scope") {
		u, err := url.Parse(scope)
		if err != nil || u.Host == "" || u.User != nil || u.Scheme != "http" && u.Scheme != "https" || u.RawQuery != "" || u.ForceQuery || strings.Contains(scope, "#") {
			return fail(1, "invalid --scope URL")
		}
	}
	limit := 0
	if cmd.Name() == "list" {
		limits, err := flags.GetStringArray("limit")
		if err != nil || len(limits) > 1 {
			return fail(1, "expected one --limit")
		}
		if len(limits) == 1 {
			n, err := strconv.ParseUint(limits[0], 10, 31)
			if err != nil {
				return fail(1, "--limit must be a nonnegative integer")
			}
			limit = int(n)
		}
	} else if !wire.ValidProjectID(args[0]) {
		return fail(1, "invalid project ID")
	}
	conn, _, err := dialBDPScope(scope)
	if err != nil {
		return err
	}
	var data json.RawMessage
	if cmd.Name() == "list" {
		data, err = conn.ProjectList(cmd.Context(), limit)
	} else {
		data, err = conn.ProjectShow(cmd.Context(), args[0])
	}
	code := 0
	if err != nil {
		var fault *wire.ProjectFault
		if !errors.As(err, &fault) {
			return fail(bdpExitOther, err.Error())
		}
		data = fault.Body
		code = bdpExitOther
		switch {
		case fault.Status == 501:
			code = bdpExitNotSupported
		case fault.Status >= 400 && fault.Status < 500:
			code = bdpExitClientError
		}
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), string(data)); err != nil {
		return fail(bdpExitOther, "writing project response failed")
	}
	if code != 0 {
		return &exitError{Code: code}
	}
	return nil
}
