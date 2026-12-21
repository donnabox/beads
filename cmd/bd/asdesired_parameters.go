package main

import (
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/ui"
)

// projectionLocalFlags reads Cobra's local flags without calling LocalFlags,
// which permanently merges inherited flags into the native command's Flags().
// A local shadow has a different identity from the nearest inherited flag.
func projectionLocalFlags(c *cobra.Command) *pflag.FlagSet {
	local := pflag.NewFlagSet(c.Name(), pflag.ContinueOnError)
	c.Flags().VisitAll(func(f *pflag.Flag) {
		for parent := c.Parent(); parent != nil; parent = parent.Parent() {
			if inherited := parent.PersistentFlags().Lookup(f.Name); inherited != nil {
				if inherited == f {
					return
				}
				break
			}
		}
		local.AddFlag(f)
	})
	local.AddFlagSet(c.PersistentFlags())
	return local
}

// The local CLI overlay covers client options as well as wire parameters.
// Carry the native value bindings for custom parsers (e.g. repeated --status)
// and flags backed by command variables, but keep Cobra's parser, name lookup,
// Changed bits and annotations separate from the ordinary command tree.
//
//go:embed asdesired.parameters.json
var desiredParameterJSON []byte

// Paths observed by the v0 connect matrix, classified by the most extensive
// request in any of their cases. The documented group only opens the store
// according to the fixture. It is outside the runnable matrix.
//
//go:embed asdesired.v0.json
var desiredV0JSON []byte

type desiredParameter struct {
	Name, Short, Type, Default, Implicit, Usage string
	Annotations                                 map[string][]string
}

func mountDesiredParameters(top *cobra.Command) error {
	var paths map[string][]desiredParameter
	if err := json.Unmarshal(desiredParameterJSON, &paths); err != nil {
		return err
	}

	for path, params := range paths {
		words := strings.Fields(path)
		native, rest, err := rootCmd.Find(words)
		if err != nil || len(rest) != 0 {
			return fmt.Errorf("missing native command %q", path)
		}
		leaf, rest, err := top.Find(words)
		if err != nil || len(rest) != 0 || leaf == top || !leaf.Runnable() {
			return fmt.Errorf("missing projection for %q", path)
		}

		old := leaf.Flags()
		leaf.ResetFlags()
		nativeFlags := projectionLocalFlags(native)
		for _, p := range params {
			f := nativeFlags.Lookup(p.Name)
			if f == nil || f.Value.Type() != p.Type {
				return fmt.Errorf("%s --%s: expected %s binding", path, p.Name, p.Type)
			}
			binding := f.Value
			if prev := old.Lookup(p.Name); path != "remember" && prev != nil && prev.Value.Type() == p.Type && prev.DefValue == p.Default {
				binding = prev.Value
			}
			leaf.Flags().AddFlag(&pflag.Flag{Name: p.Name, Shorthand: p.Short, Usage: p.Usage, Value: binding, DefValue: p.Default, NoOptDefVal: p.Implicit, Annotations: p.Annotations})
		}
		leaf.Short = native.Short

		switch path {
		case "count", "status", "types", "comment", "comments", "comments add", "dep add", "dep", "link", "remember", "label remove":
			original := leaf.RunE
			arity := leaf.Args
			leaf.Args = func(cmd *cobra.Command, argv []string) error {
				if _, ok := asdesiredTarget(); ok && native.Args != nil {
					return native.Args(cmd, argv)
				}
				if arity != nil {
					return arity(cmd, argv)
				}
				return nil
			}
			leaf.RunE = func(cmd *cobra.Command, argv []string) error {
				if _, ok := asdesiredTarget(); ok && native.RunE != nil && (path != "dep" || cmd.Flags().Changed("blocks")) {
					return native.RunE(cmd, argv)
				}
				for _, p := range params {
					if cmd.Flags().Changed(p.Name) && old.Lookup(p.Name) == nil {
						return fmt.Errorf("--%s requires a connected BDP workspace", p.Name)
					}
				}
				return original(cmd, argv)
			}
		}
	}
	// Walk the actual command tree on each build. The parameter overlay
	// identifies executable projections, never the universe of commands.
	top.SetUsageTemplate(strings.ReplaceAll(top.UsageTemplate(), "{{.UseLine}}", "bd {{.UseLine}}"))
	rootCmd.InitDefaultHelpCmd()
	registerHelpAllFlag()
	rootCmd.InitDefaultCompletionCmd()
	var mount func(*cobra.Command, *cobra.Command, string)
	mount = func(native, parent *cobra.Command, prefix string) {
		for _, child := range native.Commands() {
			if native == rootCmd && child.Name() == "reflected" {
				continue
			}
			path := strings.TrimSpace(prefix + " " + child.Name())
			leaf := asbuiltChild(parent, child.Name(), path)
			leaf.Aliases = append([]string(nil), child.Aliases...)
			leaf.Hidden = child.Hidden
			leaf.Use = child.Use
			if _, ok := paths[path]; !ok {
				leaf.Short = child.Short
				leaf.Args = cobra.ArbitraryArgs

				if path == "help" {
					top.SetHelpCommand(leaf)
					leaf.RunE = func(cmd *cobra.Command, argv []string) error {
						if len(argv) == 0 {
							return top.Help()
						}
						target, rest, err := top.Find(argv)
						if err != nil || len(rest) != 0 {
							return fmt.Errorf("unknown reflected command %q", strings.Join(argv, " "))
						}
						return target.Help()
					}
				} else if child.Runnable() {
					leaf.Annotations = map[string]string{"bd:unavailable": "true"}
					leaf.Short = "[unavailable] " + child.Short
					leaf.Long = child.Short + "\n\nThis command has no reflected implementation."
					leaf.RunE = func(_ *cobra.Command, _ []string) error {
						return fmt.Errorf("bd reflected %s is not implemented", path)
					}
				} else {
					leaf.RunE = nil
				}
				// Copy only declarations. Even a custom native Value.Set must not
				// run for an unavailable command.
				projectionLocalFlags(child).VisitAll(func(f *pflag.Flag) {
					if f.Name == "help" || f.Hidden || f.Deprecated != "" || leaf.Flags().Lookup(f.Name) != nil {
						return
					}
					stub := *f
					stub.Changed = false
					stub.Value = unavailableValue{kind: f.Value.Type(), value: f.DefValue}
					leaf.Flags().AddFlag(&stub)
				})
			}
			mount(child, leaf, path)
		}
	}
	mount(rootCmd, top, "")
	top.SetHelpFunc(reflectedHelp(top, top.HelpFunc()))
	return nil
}

type unavailableValue struct{ kind, value string }

func (v unavailableValue) Type() string     { return v.kind }
func (v unavailableValue) String() string   { return v.value }
func (v unavailableValue) Set(string) error { return nil }

func reflectedInventory(top *cobra.Command) []httpapi.ReflectedCommand {
	var out []httpapi.ReflectedCommand
	var walk func(*cobra.Command, string)
	walk = func(cmd *cobra.Command, path string) {
		var parent, name string
		if i := strings.LastIndexByte(path, ' '); i >= 0 {
			parent, name = path[:i], path[i+1:]
		} else {
			parent, name = "", path
		}
		status := "projected"
		if !cmd.Runnable() {
			status = "group"
		} else if cmd.Annotations["bd:unavailable"] == "true" {
			status = "unavailable"
		}
		row := httpapi.ReflectedCommand{Path: path, Name: name, Mount: "/" + strings.ReplaceAll(parent, " ", "/"), Use: cmd.Use, About: strings.TrimPrefix(cmd.Short, "[unavailable] "), Aliases: cmd.Aliases, Hidden: cmd.Hidden, Status: status, Implemented: status == "projected", Runnable: cmd.Runnable(), Flags: []httpapi.ReflectedFlag{}}
		if cmd == top {
			row.Status = "group"
			row.Implemented = false
			row.Runnable = false
			row.About = "Reflected CLI"
			row.Use = "bd reflected"
		}
		projectionLocalFlags(cmd).VisitAll(func(f *pflag.Flag) {
			if f.Hidden || f.Deprecated != "" || f.Name == "help" {
				return
			}
			flag := httpapi.ReflectedFlag{Name: f.Name, Type: f.Value.Type(), Short: f.Shorthand, Usage: f.Usage}
			// Native defaults, implied values and annotations can contain
			// settings from the serving process. Only project declarations.
			if top != rootCmd {
				flag.Implicit, flag.Annotations = f.NoOptDefVal, f.Annotations
			}
			if top != rootCmd && row.Implemented {
				flag.Default = f.DefValue
			}
			row.Flags = append(row.Flags, flag)
		})
		out = append(out, row)
		for _, c := range cmd.Commands() {
			if cmd == rootCmd && c.Name() == "reflected" {
				continue
			}
			walk(c, path+" "+c.Name())
		}
	}
	walk(top, "bd")
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func reflectedHelp(top *cobra.Command, inherited func(*cobra.Command, []string)) func(*cobra.Command, []string) {
	return func(cmd *cobra.Command, args []string) {
		if cmd != top {
			inherited(cmd, args)
			return
		}
		out := cmd.OutOrStdout()
		if top.Annotations["bd:live"] == "true" {
			fmt.Fprintln(out, "Commands discovered from the connected BDP service.")
		} else {
			fmt.Fprintln(out, "Commands projected from the local BDP catalog snapshot. Use bd reflected --help for the connected service.")
		}
		fmt.Fprintf(out, "\nUsage:\n  %s <command> [flags]\n", top.CommandPath())
		rows := reflectedInventory(top)
		if top.Annotations["bd:live"] == "true" {
			for i := range rows {
				if rows[i].Path == "bd help" {
					rows[i].Status = "group"
				}
			}
		}
		for _, section := range []struct{ status, title string }{{"projected", "Available Commands"}, {"unavailable", "Unavailable in reflected"}, {"group", "Command Groups"}} {
			n := 0
			for _, row := range rows {
				if row.Path != "bd" && row.Status == section.status {
					n++
				}
			}
			fmt.Fprintf(out, "\n%s (%d paths):\n", section.title, n)
			for _, row := range rows {
				if row.Path != "bd" && row.Status == section.status {
					fmt.Fprintf(out, "  %-22s %s\n", strings.TrimPrefix(row.Path, "bd "), row.About)
				}
			}
		}
		fmt.Fprintf(out, "\nUse %s <command> --help for flags.\n", top.CommandPath())
		if top.Annotations["bd:live"] == "true" {
			fmt.Fprint(out, "\nGlobal Flags:\n", top.Flags().FlagUsages())
		}
	}
}

// Decode only the service contract. This path has no catalog lookup, native
// command registry, command-specific binders, or local execution fallback.
type liveParamHints struct {
	Default json.RawMessage
	Source  struct {
		File  string
		Stdin bool
	}
	Flag, Short string
	Aliases     []string
	Hidden      bool
	Positional  *int
}

type liveMode struct{ Of, Flag string }
type liveMember struct {
	rc7Verified bool
	restore     bool
	checkWrite  func() error
	graphInline bool
	read        *coreRead
	conn        *httpclient.Conn
	mode        liveMode
	route       string
	installedID string
	localScope  bool
	hints       map[string]liveParamHints

	PackageAuthority struct{ ID string }
	MemberName       string
	Safe             bool
	Signature        struct {
		Parameters []reflectedParam
		Async      string
	}
	Metadata struct {
		Extern struct{ CLI httpapi.ReflectedCommand }
	}
}

type liveInvoke func(string, []wire.CallArgument, bool) (*wire.CallResult, error)

func liveReflectedTree() (*cobra.Command, error) {
	return liveOperationTree(false)
}

func liveOperationTree(qualified bool) (*cobra.Command, error) {
	t, ok := packageTarget()
	if !ok {
		return nil, fmt.Errorf("connect a workspace with bd connect --protocol bdp first")
	}
	return operationTreeFor(t, qualified, false)
}

func operationTreeFor(t httpclient.Target, qualified, issueOnly bool) (*cobra.Command, error) {
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return nil, err
	}
	if t.ExpectProjectID != "" {
		if _, err := conn.Handshake(rootCtx); err != nil {
			return nil, err
		}
	}
	_, split, err := conn.DiscoveryCapabilities(rootCtx)
	if err != nil {
		return nil, err
	}
	rows, err := discoverOperations(rootCtx, conn, split, false)
	if err != nil {
		return nil, err
	}
	if issueOnly {
		if !split {
			return nil, fmt.Errorf("installed Issue requires operation discovery")
		}
		verify, err := projectionVerifier()
		if err != nil {
			return nil, err
		}
		var trusted []json.RawMessage
		for _, row := range rows {
			var m struct{ ID wire.Ref }
			if json.Unmarshal(row, &m) == nil && strings.HasPrefix(m.ID.ID, wire.PackagesPath+"issue/") && verify(m.ID.ID, row) {
				trusted = append(trusted, row)
			}
		}
		if len(trusted) == 0 {
			return nil, fmt.Errorf("no verified Issue installation")
		}
		rows = trusted
	}
	var members []liveMember
	if !split || len(rows) > 0 {
		members, err = operationDeclarations(rows, qualified)
		if err != nil {
			return nil, err
		}
	}
	targets := map[string]string{}
	checkWrite := func() error {
		if t.ExpectProjectID == "" {
			if !t.V0NotOffered {
				return fmt.Errorf("writes require a verified project")
			}
			_, err := conn.Discover(rootCtx)
			return err
		}
		if !t.V0NotOffered && currentActor() == "" {
			return fmt.Errorf("writes require an actor (set BEADS_ACTOR)")
		}
		return nil
	}
	for i := range members {
		members[i].checkWrite = checkWrite
		if id := members[i].installedID; id != "" {
			targets[members[i].route] = id
		}
		members[i].conn = conn
	}
	tree, err := buildLiveTree(members, func(member string, args []wire.CallArgument, safe bool) (*wire.CallResult, error) {
		actor := ""
		if !safe {
			if err := checkWrite(); err != nil {
				return nil, err
			}
			actor = currentActor()
		}
		call := conn.CallAs
		if split {
			call = conn.CallUnkeyed
		}
		path := targets[member]
		if path == "" {
			if split {
				return nil, fmt.Errorf("missing installation for %s", member)
			}
			path = wire.PackagesPath + member
		}
		reply, err := call(rootCtx, path, args, actor)
		if err != nil {
			// No trustworthy outcome. Surface the transport failure without
			// trying a second writer or translating it to a usage error.
			return nil, bdpLocalError("%s: %s", member, ui.SanitizeForTerminal(err.Error()))
		}
		return reply, nil
	})
	if err == nil && qualified {
		tree.Use = "package"
		tree.Annotations[cobra.CommandDisplayNameAnnotation] = "bd package"
	}
	if err == nil && split && !issueOnly {
		parent := tree
		if qualified {
			parent = asbuiltChild(tree, "core", "")
		}
		for _, kind := range []string{"types", "operations"} {
			for _, child := range parent.Commands() {
				if child.Name() == kind {
					return nil, fmt.Errorf("operation shadows Core discovery command %s", kind)
				}
			}
			parent.AddCommand(discoveryCommand(kind, conn, rows))
		}
	}
	return tree, err
}

// Project the two intrinsic Protocol reads even on services with no
// installed operations. Their wire routes do not depend on package IDs.
func discoveryCommand(kind string, conn *httpclient.Conn, operations []json.RawMessage) *cobra.Command {
	return &cobra.Command{Use: kind, Short: "List installed BDP " + kind, Args: cobra.NoArgs,
		Annotations: map[string]string{skipStoreAnnotation: "1"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDiscovery(cmd, kind, conn, operations)
		}}
}

func runDiscovery(cmd *cobra.Command, kind string, conn *httpclient.Conn, operations []json.RawMessage) error {
	if conn == nil {
		t, ok := packageTarget()
		if !ok {
			return HandleErrorRespectJSON("connect to a BDP service first")
		}
		var err error
		conn, err = httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
		if err != nil {
			return err
		}
		if t.ExpectProjectID != "" {
			if _, err := conn.Handshake(rootCtx); err != nil {
				return err
			}
		}
	}
	rows := operations
	if kind != "operations" || rows == nil {
		var err error
		rows, err = conn.Installed(rootCtx, kind)
		if err != nil {
			return bdpLocalError("%s: %s", kind, ui.SanitizeForTerminal(err.Error()))
		}
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	mode, err := bdpOutputMode(cmd)
	if err != nil {
		return err
	}
	if f := cmd.Flag("output-mode"); f != nil && f.Changed {
		mode = f.Value.String()
	} else if f := cmd.Flag("json"); f != nil && f.Value.String() == "true" {
		mode = "raw"
	}
	return bdpPrint(cmd.OutOrStdout(), mode, raw, false)
}

var liveName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

// The verified Annotation prefix mode consumes every operand as a target.
// It must never fall back to exact removal after a refused dispatch.
func labelPrefixInputs(cmd *cobra.Command, argv []string, members []liveMember) ([]wire.CallArgument, error) {
	available := false
	for _, op := range members {
		if op.rc7Verified && op.route == "annotation/label/removeByPrefix" && op.Metadata.Extern.CLI.Binding == op.route && !op.Safe {
			available = true
			break
		}
	}
	if !available {
		return nil, fmt.Errorf("label remove --prefix requires the installed prefix operation")
	}
	f, ok := cmd.Flags().Lookup("prefix").Value.(*liveFlag)
	if !ok || len(f.values) != 1 || f.values[0] == "" || len(argv) == 0 || cmd.Flags().Changed("labels") || cmd.Flags().Changed("refs") {
		return nil, fmt.Errorf("supply one nonempty --prefix with target IDs only")
	}
	refs := make([]wire.Ref, 0, len(argv))
	for _, word := range argv {
		ref, err := wire.ParseRef(word)
		if err != nil || ref.ID == "" || ref.Pinned() || strings.HasPrefix(word, "//") {
			return nil, fmt.Errorf("label remove --prefix requires local unpinned target IDs")
		}
		refs = append(refs, ref)
	}
	return []wire.CallArgument{arg("refs", refs), arg("prefix", f.values[0])}, nil
}

// Core export is an intrinsic JSONL transfer. Do not turn an incomplete
// stream into a successful value or dispatch a Call on transport failure.
func projectedExport(cmd *cobra.Command, conn *httpclient.Conn, args []wire.CallArgument, format string) error {
	if conn == nil {
		return fmt.Errorf("core/export requires a GET transport")
	}
	if cmd.Flags().Changed("json") || (cmd.Flags().Changed("output-mode") && format != "raw") {
		return fmt.Errorf("core/export requires raw JSONL output")
	}
	params := wire.ExportParams{}
	for _, arg := range args {
		history, ok := arg.Value.(bool)
		if arg.Name != "history" || !ok || params.History != nil {
			return fmt.Errorf("expected one boolean history choice")
		}
		params.History = &history
	}
	result, err := conn.ExportStream(cmd.Context(), params)
	if err != nil {
		return bdpLocalError("export: %v", err)
	}
	if result.Problem != nil {
		return bdpReportProblem(cmd.ErrOrStderr(), format, "export", "connected service", result.Status, result.Problem)
	}
	defer func() { _ = result.Lines.Close() }()
	if result.Cursor != "" {
		return bdpLocalError("core/export requires a complete backup in one response")
	}
	if _, err := io.Copy(cmd.OutOrStdout(), result.Lines); err != nil {
		return bdpLocalError("export: %v", err)
	}
	return nil
}

func buildLiveTree(members []liveMember, invoke liveInvoke) (*cobra.Command, error) {
	top := asbuiltGroup("reflected", "bd")
	top.CompletionOptions.DisableDefaultCmd = true
	top.Annotations = map[string]string{"bd:live": "true", cobra.CommandDisplayNameAnnotation: "bd reflected"}
	top.SetHelpFunc(reflectedHelp(top, top.HelpFunc()))
	mode := bdpDefaultOutputMode
	jsonMode, readOnly := jsonOutput, readonlyMode
	top.PersistentFlags().BoolVar(&jsonMode, "json", jsonMode, "Return the operation value as JSON")
	top.PersistentFlags().BoolVar(&readOnly, "readonly", readOnly, "Refuse calls not marked safe")
	top.PersistentFlags().StringVar(&mode, "output-mode", mode, "markdown (source), text (alias), json or raw")
	seen := map[string]bool{}
	for _, m := range members {
		c := m.Metadata.Extern.CLI
		parts := strings.Split(m.MemberName, "/")
		if m.PackageAuthority.ID != httpapi.ReflectedCLIAuthority || parts[0] != "bd" || strings.Join(parts, " ") != c.Path || seen[m.MemberName] {
			return nil, fmt.Errorf("invalid or duplicate reflected member %q", m.MemberName)
		}
		seen[m.MemberName] = true
		if c.Status != "group" && c.Status != "unavailable" && c.Status != "projected" || c.Implemented != (c.Status == "projected") || c.Binding != "" && (!c.Runnable || !c.Implemented || m.Signature.Async != "no") {
			return nil, fmt.Errorf("inconsistent reflected member %q", m.MemberName)
		}
		if len(parts) == 1 {
			if c.Status != "group" {
				return nil, fmt.Errorf("invalid reflected root")
			}
			continue
		}
		leaf := top
		for index, part := range parts[1:] {
			if !liveName.MatchString(part) {
				return nil, fmt.Errorf("invalid command segment %q", part)
			}
			leaf = asbuiltChild(leaf, part, "")
			if index < len(parts)-2 && !seen[strings.Join(parts[:index+2], "/")] {
				leaf.Short = "Commands under " + strings.Join(parts[1:index+2], " ")
			}
		}
		leaf.Short = ui.SanitizeForTerminal(c.About)
		leaf.Hidden = c.Hidden
		if m.MemberName == "bd/help" && c.Binding == "" {
			leaf.Annotations = map[string]string{"bd:client-help": "true"}
			top.SetHelpCommand(leaf)
			leaf.Args = cobra.ArbitraryArgs
			leaf.RunE = func(_ *cobra.Command, args []string) error {
				target, rest, err := top.Find(args)
				if err != nil || len(rest) != 0 {
					return fmt.Errorf("unknown reflected command %q", strings.Join(args, " "))
				}
				return target.Help()
			}
			continue
		}
		if c.Status == "group" {
			// Keep asbuiltGroup’s NoArgs and help handler. Cobra skips
			// argument validation on a command with no run handler.
			continue
		}
		if c.Binding == "" {
			leaf.Annotations = map[string]string{"bd:unavailable": "true"}
			leaf.Long = leaf.Short + "\n\nNo server binding (no reflected implementation)."
			leaf.Args = cobra.ArbitraryArgs
			leaf.RunE = func(*cobra.Command, []string) error {
				return fmt.Errorf("%s is not implemented by the connected service", m.MemberName)
			}
			continue
		}
		route := m.route
		if route == "" {
			route = m.MemberName
		}
		leaf.Long = leaf.Short + "\n\nBDP member: " + route
		var transfer projectedBackup
		if m.restore {
			transfer.flags(leaf)
		}
		bind, err := liveParameters(leaf, m)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.MemberName, err)
		}
		leaf.RunE = func(cmd *cobra.Command, argv []string) error {
			if !m.Safe && (readOnly || readonlyMode) {
				return fmt.Errorf("read-only mode refuses %s", m.MemberName)
			}
			format := mode
			out := cmd.OutOrStdout()
			if cmd.Flags().Changed("output-mode") {
				if format == "markdown" {
					out = markdownSource{out}
				}
			} else if jsonMode {
				format = "json"
			}
			switch format {
			case "text":
				format = "markdown"
			case "raw", "json", "markdown":
			default:
				return fmt.Errorf("unknown output mode %q", format)
			}
			if m.restore {
				if len(argv) != 0 {
					return fmt.Errorf("use --records FILE or --records -")
				}
				return transfer.run(cmd, m, format)
			}
			invokeRoute := route
			var args []wire.CallArgument
			var err error
			if m.rc7Verified && route == "annotation/label/remove" && cmd.Flags().Changed("prefix") {
				invokeRoute = "annotation/label/removeByPrefix"
				args, err = labelPrefixInputs(cmd, argv, members)
			} else {
				args, err = bind(argv)
			}
			if err != nil {
				return err
			}
			if m.localScope {
				args = append([]wire.CallArgument{arg("scope", nil)}, args...)
			}
			if m.read != nil {
				if m.read.Name == "export" {
					return projectedExport(cmd, m.conn, args, format)
				}
				if m.read.Name == "show" {
					ref, sel, err := coreShowTarget(args)
					if err != nil {
						return err
					}
					if m.conn == nil {
						return fmt.Errorf("core/show requires a GET transport")
					}
					return coreShow(cmd.Context(), m.conn, out, format, "connected service", []wire.Ref{ref}, sel)
				}
				if err := m.read.Limits.check(args); err != nil {
					return err
				}
			}
			res, err := invoke(invokeRoute, args, m.Safe)
			if err != nil {
				return err
			}
			if res.Kind != "success" {
				return reportCallResult(m.MemberName, "connected service", res, format)
			}
			var outcome struct{ Value json.RawMessage }
			if err := json.Unmarshal(res.Outcome, &outcome); err != nil {
				return err
			}
			if m.read != nil && m.read.Name == "list" {
				if err := coreListResult(outcome.Value); err != nil {
					return err
				}
			}
			if len(outcome.Value) == 0 {
				return fmt.Errorf("%s returned no value", m.MemberName)
			}
			if format == "markdown" && m.read != nil && m.read.Name == "list" {
				page, err := json.Marshal(map[string]any{"items": outcome.Value})
				if err != nil {
					return err
				}
				return bdpPrint(out, format, page, true)
			}
			return bdpPrint(out, format, outcome.Value, false)
		}
	}
	// A file-backed mode selects its own operation, never the parent writer.
	for _, m := range members {
		if m.mode.Of == "" || !m.Metadata.Extern.CLI.Implemented {
			continue
		}
		var parent, child *cobra.Command
		for _, candidate := range members {
			if candidate.route != m.mode.Of && candidate.route != m.route {
				continue
			}
			leaf, rest, err := top.Find(strings.Split(strings.TrimPrefix(candidate.MemberName, "bd/"), "/"))
			if err != nil || len(rest) != 0 {
				continue
			}
			if candidate.route == m.route {
				child = leaf
			} else if parent == nil {
				parent = leaf
			}
		}
		if parent == nil || child == nil || parent.RunE == nil || child.RunE == nil {
			continue
		}
		name := m.mode.Flag
		flag := child.Flags().Lookup(name)
		if flag == nil || flag.Value.Type() != "path" || parent.Flags().Lookup(name) != nil {
			return nil, fmt.Errorf("invalid mode flag %q", name)
		}
		parent.Flags().AddFlag(flag)
		run := parent.RunE
		parent.RunE = func(cmd *cobra.Command, argv []string) error {
			if !flag.Changed {
				return run(cmd, argv)
			}
			other := false
			cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
				if f != flag && f.Changed {
					other = true
				}
			})
			if len(argv) != 0 || other {
				return fmt.Errorf("--%s cannot be combined with other operation inputs", name)
			}
			return child.RunE(child, nil)
		}
	}
	if !seen["bd"] || len(seen) < 2 {
		return nil, fmt.Errorf("service did not advertise a reflected CLI tree")
	}
	return top, nil
}

// Resolve scalars, references and arrays from the inline JSON Schema.
// Structured parameters accept JSON. The server enforces the full schema.
type liveSchema struct {
	Const  json.RawMessage
	Format string
	AnyOf  []liveSchema `json:"anyOf"`
	Type   string
	Ref    string                 `json:"$ref"`
	Defs   map[string]*liveSchema `json:"$defs"`
	Items  *liveSchema
}

// nullableURI recognizes the Model URI-or-null shape without treating an
// older object reference or an arbitrary union as a string.
func nullableURI(options []liveSchema, defs map[string]*liveSchema) bool {
	if len(options) != 2 {
		return false
	}
	uri, other := &options[0], &options[1]
	if uri.Type == "null" {
		uri, other = other, uri
	}
	if other.Type != "null" {
		return false
	}
	for n := 0; uri != nil && n <= len(defs); n++ {
		if uri.Ref == "" {
			return uri.Type == "string" && uri.Format == "uri"
		}
		if !strings.HasPrefix(uri.Ref, "#/$defs/") {
			return false
		}
		uri = defs[strings.TrimPrefix(uri.Ref, "#/$defs/")]
	}
	return false
}

func liveKind(s *liveSchema, defs map[string]*liveSchema) string {
	for n := 0; s != nil && n <= len(defs); n++ {
		if s.Type == "ref" {
			return "ref"
		}
		if s.Ref == "" {
			if s.Type == "" && len(s.AnyOf) > 0 {
				if nullableURI(s.AnyOf, defs) {
					return "uri"
				}
				for _, option := range s.AnyOf {
					if len(option.Const) == 0 || option.Const[0] != '"' {
						return ""
					}
				}
				return "choice"
			}
			return s.Type
		}
		if s.Ref == "#/$defs/ResourceRef" || s.Ref == "#/$defs/unpinned" || s.Ref == "#/$defs/core.unpinned__any" || strings.HasSuffix(s.Ref, ".ref") || strings.HasSuffix(s.Ref, ".ResourceRef") {
			return "ref"
		}
		s = defs[strings.TrimPrefix(s.Ref, "#/$defs/")]
	}
	return ""
}

func liveValue(kind, value string) (any, error) {
	switch kind {
	case "uri":
		if strings.TrimSpace(value) == "null" {
			return json.RawMessage("null"), nil
		}
		fallthrough
	case "choice":
		// Preserve the prior explicit JSON string spelling as well.
		if strings.HasPrefix(strings.TrimSpace(value), `"`) {
			var word string
			if err := json.Unmarshal([]byte(value), &word); err != nil {
				return nil, err
			}
			return word, nil
		}
		return value, nil
	case "string":
		return value, nil
	case "ref":
		if !strings.HasPrefix(strings.TrimSpace(value), "{") {
			return wire.ParseRef(value)
		}
	case "integer", "number", "boolean":
		typ, _ := json.Marshal(map[string]string{"kind": "scalar", "of": map[string]string{"integer": "integer", "number": "number", "boolean": "bool"}[kind]})
		return asbuiltArgValue(typ, value)
	}
	if !json.Valid([]byte(value)) {
		return nil, fmt.Errorf("expected JSON")
	}
	return json.RawMessage(value), nil
}

// Keep the schema type in generated help, including for repeated values.
// Binding happens after parsing so duplicate scalar options can be refused.
type liveFlag struct {
	label  string
	values []string
}

func (f *liveFlag) Type() string       { return f.label }
func (f *liveFlag) String() string     { return "" }
func (f *liveFlag) Set(s string) error { f.values = append(f.values, s); return nil }

// A stdin-only reference stream is opt-in. Never drain a terminal,
// or let a remote default authorize reading local data. Empty input
// leaves the optional parameter absent.
func liveReferenceStream(leaf *cobra.Command) ([]string, error) {
	f := leaf.Flags().Lookup("flags")
	if f == nil || !f.Changed {
		return nil, nil
	}
	enabled, ok := f.Value.(*liveFlag)
	if !ok || enabled.label != "boolean" || len(enabled.values) != 1 || enabled.values[0] != "true" {
		return nil, nil
	}
	if file, ok := leaf.InOrStdin().(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeCharDevice != 0 {
			return nil, nil
		}
	}
	data, err := liveFile(leaf, "-", true)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, line := range strings.Split(string(data), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func liveFile(leaf *cobra.Command, path string, stdin bool) ([]byte, error) {
	var reader io.Reader
	if path == "-" && stdin {
		reader = leaf.InOrStdin()
	} else {
		// #nosec G304 -- only an explicitly supplied file flag can reach this read.
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		reader = f
	}
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if len(data) > limit {
		return nil, fmt.Errorf("file input exceeds %d bytes", limit)
	}
	return data, err
}

// Each scalar array flag is a single CSV record. Do not split positionals,
// file contents, stdin IDs or service defaults. Reject a second record
// rather than silently discarding part of a mutation.
func liveArrayFlags(values []string, structured bool) ([]string, error) {
	var parts []string
	for _, raw := range values {
		// A single typed JSON object is one element. Preserve nested commas,
		// escaped quotes and repeated objects. Scalar names still use CSV.
		if structured && strings.HasPrefix(strings.TrimSpace(raw), "{") {
			if !json.Valid([]byte(raw)) {
				return nil, fmt.Errorf("invalid JSON object")
			}
			parts = append(parts, raw)
			continue
		}
		r := csv.NewReader(strings.NewReader(raw))
		fields, err := r.Read()
		if err != nil || r.InputOffset() != int64(len(raw)) || strings.HasPrefix(raw, "\n") || strings.HasPrefix(raw, "\r\n") {
			return nil, fmt.Errorf("expected one CSV record per flag")
		}
		parts = append(parts, fields...)
	}
	return parts, nil
}

func liveParameters(leaf *cobra.Command, m liveMember) (func([]string) ([]wire.CallArgument, error), error) {
	type input struct {
		param reflectedParam
		flag  *liveFlag
		file  *liveFlag
		kind  string
		array bool
		pos   int
		name  string
	}
	var inputs []input
	var positions []string
	explicitPositions := false
	for _, hint := range m.hints {
		if hint.Positional != nil {
			explicitPositions = true
			break
		}
	}
	for _, p := range m.Signature.Parameters {
		hint := m.hints[p.Name]
		flag := hint.Flag
		if flag == "" {
			flag = p.Name
		}

		if ui.SanitizeForTerminal(p.Name) != p.Name {
			return nil, fmt.Errorf("invalid parameter %q", p.Name)
		}
		if hint.Short != "" && (len(hint.Short) != 1 || !liveName.MatchString(hint.Short) || hint.Short == "h" || leaf.Flags().ShorthandLookup(hint.Short) != nil) {
			return nil, fmt.Errorf("invalid or duplicate parameter %q", p.Name)
		}
		var typ struct {
			Kind       string
			JSONSchema struct{ Text string }
		}
		var schema liveSchema
		if json.Unmarshal(p.Type, &typ) != nil || typ.Kind != "json-type" || json.Unmarshal([]byte(typ.JSONSchema.Text), &schema) != nil {
			return nil, fmt.Errorf("unsupported type for %s", p.Name)
		}
		kind := liveKind(&schema, schema.Defs)
		array := kind == "array"
		if array {
			kind = liveKind(schema.Items, schema.Defs)
		}
		i := input{param: p, kind: kind, array: array, pos: -1, name: flag}
		label := kind
		if label == "" || label == "object" {
			label = "JSON"
		}
		if !liveName.MatchString(label) {
			return nil, fmt.Errorf("invalid schema type for %s", p.Name)
		}
		if array {
			label = "[]" + label
		}
		i.flag = &liveFlag{label: label}
		usage := "Optional"
		if p.Required {
			usage = "Required"
		}
		if hint.Positional != nil {
			index := *hint.Positional
			if index < 0 || index >= len(m.Signature.Parameters) {
				return nil, fmt.Errorf("invalid position for %s", p.Name)
			}
			for len(positions) <= index {
				positions = append(positions, "")
			}
			if positions[index] != "" {
				return nil, fmt.Errorf("duplicate position %d", index)
			}
			i.pos = index
			positions[index] = "[" + p.Name + "]"
			if p.Required {
				positions[index] = "<" + p.Name + ">"
			}
		} else if p.Required && !explicitPositions {
			i.pos = len(positions)
			positions = append(positions, "<"+p.Name+">")
		}
		if array {
			usage += " (repeat or supply a JSON array)"
		}
		for _, f := range m.Metadata.Extern.CLI.Flags {
			if f.Name == p.Name && f.Usage != "" {
				usage += ". " + strings.ReplaceAll(ui.SanitizeForTerminal(f.Usage), string(rune(96)), "'")
				break
			}
		}
		for j, name := range append([]string{flag}, hint.Aliases...) {
			if !liveName.MatchString(name) || asbuiltReservedFlags[name] || name == "output-mode" || leaf.Flags().Lookup(name) != nil {
				return nil, fmt.Errorf("invalid or duplicate flag %q", name)
			}
			short := ""
			if j == 0 {
				short = hint.Short
			}
			leaf.Flags().VarP(i.flag, name, short, usage)
			f := leaf.Flags().Lookup(name)
			f.Hidden = hint.Hidden || j > 0
			if kind == "boolean" && !array {
				f.NoOptDefVal = "true"
			}
		}
		if name := hint.Source.File; name != "" {
			// Remote metadata must not reinterpret arbitrary string flags as local files.
			summary := m.route == "beads-oss/admin/compact" && p.Name == "summaryText" && name == "summary" && os.Getenv("BD_EXPERIMENTAL_BEADS_OSS") == "1"
			if !summary && name != "file" && name != "input" && name != "graph" && !strings.HasSuffix(name, "-file") {
				return nil, fmt.Errorf("unsupported file input flag %q", name)
			}
			if !liveName.MatchString(name) || asbuiltReservedFlags[name] || name == "output-mode" || leaf.Flags().Lookup(name) != nil {
				return nil, fmt.Errorf("invalid or duplicate file flag %q", name)
			}
			i.file = &liveFlag{label: "path"}
			leaf.Flags().Var(i.file, name, "Read "+flag+" from a file")
		}
		inputs = append(inputs, i)
	}
	if len(positions) == 0 && m.route == "" {
		for j, in := range inputs {
			if strings.Contains(m.Metadata.Extern.CLI.Use, "["+in.name+"]") || in.kind == "ref" && strings.Contains(m.Metadata.Extern.CLI.Use, "[id") {
				inputs[j].pos = 0
				positions = append(positions, "["+in.name+"]")
				break
			}
		}
	}
	leaf.Use = strings.TrimSpace(leaf.Name() + " " + strings.Join(positions, " "))
	leaf.Args = cobra.MaximumNArgs(len(positions))
	for _, in := range inputs {
		if in.array && in.pos >= 0 && in.pos == len(positions)-1 {
			leaf.Args = cobra.ArbitraryArgs
		}
	}
	return func(argv []string) ([]wire.CallArgument, error) {
		args := []wire.CallArgument{}
		for _, in := range inputs {
			values := in.flag.values
			// Preserve the established JSON spelling for structured inputs
			// (e.g. reclaim --where). A bracketed label is still a name.
			structured := in.kind == "" || in.kind == "object" || in.kind == "array" || in.kind == "ref"
			jsonArray := in.array && structured && len(values) == 1 && strings.HasPrefix(strings.TrimSpace(values[0]), "[")
			if in.array && len(values) > 0 && !jsonArray {
				fields, err := liveArrayFlags(values, structured)
				if err != nil {
					return nil, fmt.Errorf("--%s: %w", in.name, err)
				}
				values = fields
			}
			if in.pos >= 0 && in.pos < len(argv) {
				if len(values) > 0 {
					return nil, fmt.Errorf("duplicate argument %s", in.name)
				}
				values = argv[in.pos : in.pos+1]
				if in.array && in.pos == len(positions)-1 {
					values = argv[in.pos:]
				}
			}
			hint := m.hints[in.param.Name]
			if hint.Source.Stdin && hint.Source.File == "" && in.array && in.kind == "ref" {
				ids, err := liveReferenceStream(leaf)
				if err != nil {
					return nil, err
				}
				if len(ids) > 0 {
					if len(values) > 0 {
						return nil, fmt.Errorf("duplicate argument %s", in.name)
					}
					values = ids
				}
			}
			if in.file != nil && len(in.file.values) > 0 {
				if len(values) > 0 || len(in.file.values) != 1 {
					return nil, fmt.Errorf("duplicate argument %s", in.name)
				}
				// Never read a filename supplied by a remote default.
				data, err := liveFile(leaf, in.file.values[0], hint.Source.Stdin)
				if err != nil {
					return nil, err
				}
				values = []string{string(data)}
			}
			if m.rc7Verified && !m.graphInline && m.route == "stdlib/graph" && len(values) > 0 {
				switch in.param.Name {
				case "select", "rootSelect", "neighborSelect":
					return nil, fmt.Errorf("installed Stdlib graph does not support selectors")
				}
			}
			if len(values) == 0 && len(hint.Default) > 0 {
				args = append(args, arg(in.param.Name, hint.Default))
				continue
			}
			if len(values) == 0 {
				if in.param.Required {
					return nil, fmt.Errorf("missing --%s", in.name)
				}
				continue
			}
			if !in.array && len(values) > 1 {
				return nil, fmt.Errorf("duplicate --%s", in.name)
			}
			var val any
			if jsonArray || (in.array && in.file != nil && len(in.file.values) > 0 && len(values) == 1 && strings.HasPrefix(strings.TrimSpace(values[0]), "[")) {
				if !json.Valid([]byte(values[0])) {
					return nil, fmt.Errorf("invalid JSON array for --%s", in.name)
				}
				val = json.RawMessage(values[0])
			} else {
				var items []any
				for _, v := range values {
					item, err := liveValue(in.kind, v)
					if err != nil {
						return nil, fmt.Errorf("--%s: %w", in.name, err)
					}
					items = append(items, item)
				}
				val = items[0]
				if in.array {
					val = items
				}
			}
			args = append(args, arg(in.param.Name, val))
		}
		return args, nil
	}, nil
}

// Whole operation beads carry their address in id, their signature in body,
// and CLI placement on the outer bead. Never infer the wire path from a CLI
// name. Older servers return bare CLI declarations under a separate authority.
func liveDeclarations(raw []json.RawMessage) ([]liveMember, error) {
	return operationDeclarations(raw, false)
}

// Use only a locally selected snapshot. A remote cannot select a trust root.
func projectionVerifier() (httpapi.RC7Verifier, error) {
	dir, pin := os.Getenv(genericSnapshotEnv), os.Getenv("BD_EXPERIMENTAL_GENERIC_SHA256")
	if dir == "" && pin == "" {
		return httpapi.VerifiedRC7Operation, nil
	}
	if dir == "builtin:rc7" {
		_, digest, err := httpapi.RC7Snapshot()
		if err != nil {
			return nil, err
		}
		if pin != "" && pin != digest {
			return nil, fmt.Errorf("wrong built-in RC7 digest")
		}
		return httpapi.VerifiedRC7Operation, nil
	}
	if dir == "" || pin == "" {
		return nil, fmt.Errorf("external RC7 projection requires a local snapshot and SHA256")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return httpapi.NewRC7Verifier(root.FS(), pin)
}

// snapshotCoreBinding checks the full installed member against the operator's
// pinned catalog. The address alone never identifies a Core operation.
func snapshotCoreBinding(raw json.RawMessage, verify *httpapi.RC7Verifier) (*bdpcatalog.Operation, error) {
	var m struct {
		ID   struct{ ID string }
		Body struct{ PackageAuthority, MemberName string }
	}
	if json.Unmarshal(raw, &m) != nil {
		return nil, nil
	}
	// The previous versioned peer exposes the same Core reads. Only
	// recognize these candidates for full verification below. In particular
	// show must never be sent as a Call.
	const peerCore = "urn:bdp:rc7:252b7e2251de2712cfe189cb801e6b092603dea1d71975ed746530e86be70aa9:core"
	peerRead := m.Body.PackageAuthority == peerCore && (m.Body.MemberName == "show" || m.Body.MemberName == "list")
	if m.Body.PackageAuthority != bdpcatalog.SnapshotCoreURI && !peerRead {
		return nil, nil
	}
	if *verify == nil {
		v, err := projectionVerifier()
		if err != nil {
			return nil, err
		}
		*verify = v
	}
	if !(*verify)(m.ID.ID, raw) {
		return nil, fmt.Errorf("unverified RC7 Core member %q", m.ID.ID)
	}
	if m.Body.MemberName == "import" {
		return &bdpcatalog.Operation{Name: "import", Path: "core/import", InstalledID: m.ID.ID, Authority: m.Body.PackageAuthority, Member: raw}, nil
	}
	if m.Body.MemberName == "export" {
		// The pinned verifier above checks both the complete signature and installed address.
		return &bdpcatalog.Operation{Name: "export", Path: "core/export", InstalledID: m.ID.ID, Safe: true, Idempotent: true, Authority: m.Body.PackageAuthority, Member: raw}, nil
	}
	cat, err := bdpcatalog.SnapshotCore()
	if err != nil {
		return nil, err
	}
	op := cat.Op("core/" + m.Body.MemberName)
	if op == nil || op.InstalledID != m.ID.ID {
		return nil, fmt.Errorf("invalid RC7 Core installation %q", m.ID.ID)
	}
	return op, nil
}

func operationDeclarations(raw []json.RawMessage, qualified bool) ([]liveMember, error) {
	var verify httpapi.RC7Verifier
	var rows []liveMember
	var ops []liveMember
	routes := map[string]bool{}
	for _, data := range raw {
		var bead struct {
			ID          struct{ ID string }
			Type        string
			Implemented *bool
			Metadata    struct {
				Extern struct {
					CLI struct {
						Name, Mount string
						ModeOf      liveMode
						Aliases     []string
						Hidden      bool
					}
				}
				Playground struct{ PreviewOnly bool }
			}
			Body struct {
				MemberName, About string
				Limits            struct{ Selector bool }
				Pure, Safe        bool
				Signature         struct {
					Parameters []struct {
						Name     string
						Required bool
						Type     json.RawMessage
						Default  json.RawMessage
						Metadata struct {
							Extern struct{ CLI liveParamHints }
						}
					}
				}
			}
		}
		if err := json.Unmarshal(data, &bead); err != nil {
			return nil, err
		}
		if bead.ID.ID == "" {
			if qualified {
				continue
			}
			var m liveMember
			if err := json.Unmarshal(data, &m); err != nil {
				return nil, err
			}
			if m.PackageAuthority.ID == httpapi.ReflectedCLIAuthority {
				rows = append(rows, m)
			}
			continue
		}
		rc7 := false
		if bead.Type == "Operation" && !modelOperation(data) {
			if verify == nil {
				var err error
				verify, err = projectionVerifier()
				if err != nil {
					return nil, err
				}
			}
			rc7 = verify(bead.ID.ID, data)
		}
		if !rc7 && bead.Type != "operation" && bead.Type != "package/Operation" && !modelOperation(data) {
			continue
		}
		route, ok := strings.CutPrefix(bead.ID.ID, wire.PackagesPath)
		snapshot, err := snapshotCoreBinding(data, &verify)
		if err != nil {
			return nil, err
		}
		var coreDelete bool
		if snapshot != nil {
			route = snapshot.Path
			coreDelete = route == "core/delete"
		} else if modelOperation(data) {
			id, err := wire.NormalizeCallOp(bead.ID.ID)
			if err != nil || id != bead.ID.ID {
				return nil, fmt.Errorf("invalid installed address %q", bead.ID.ID)
			}
			var identity struct {
				Body struct {
					PackageAuthority struct{ ID, Scope, Rev string }
				}
			}
			if err := json.Unmarshal(data, &identity); err != nil {
				return nil, err
			}
			a := identity.Body.PackageAuthority
			switch a.ID {
			case bdpcatalog.OSSAuthority:
				if os.Getenv("BD_EXPERIMENTAL_BEADS_OSS") == "1" {
					route, _, err = installedOSS(data)
					if err != nil {
						return nil, err
					}
				} else if !ok {
					route = id
				}
			case "https://pkg.gastownhall.dev/core", "https://pkg.gastownhall.dev/stdlib":
				if a.Scope != "uri" || (a.Rev != bdpcatalog.CoreAuthorityRevision && !(a.ID == bdpcatalog.CoreAuthorityID && a.Rev == bdpcatalog.GenericCoreRevision)) {
					return nil, fmt.Errorf("unverified package authority for %s", id)
				}
				route = strings.TrimPrefix(a.ID, "https://pkg.gastownhall.dev/") + "/" + bead.Body.MemberName
				writer, _, err := installedCoreWriter(data)
				if err != nil {
					return nil, err
				}
				coreDelete = writer == "core/delete"
			default:
				if !ok {
					route = id
				}
			}
		} else if !ok {
			continue
		}
		for _, part := range strings.Split(route, "/") {
			if !liveName.MatchString(part) {
				return nil, fmt.Errorf("invalid operation address %q", route)
			}
		}
		if routes[route] {
			return nil, fmt.Errorf("duplicate operation address %q", route)
		}
		routes[route] = true
		cli := bead.Metadata.Extern.CLI
		if rc7 {
			var hints struct {
				Metadata map[string]json.RawMessage
				Body     struct {
					Signature struct {
						Parameters []struct{ Metadata map[string]json.RawMessage }
					}
				}
			}
			if err := json.Unmarshal(data, &hints); err != nil {
				return nil, err
			}
			if raw := hints.Metadata["extern.cli"]; raw != nil {
				if err := json.Unmarshal(raw, &cli); err != nil {
					return nil, err
				}
			}
			for i, p := range hints.Body.Signature.Parameters {
				if raw := p.Metadata["extern.cli"]; raw != nil {
					if err := json.Unmarshal(raw, &bead.Body.Signature.Parameters[i].Metadata.Extern.CLI); err != nil {
						return nil, err
					}
				}
			}
		}
		name := cli.Name
		if name == "" {
			_, name, _ = strings.Cut(route, "/")
		}
		name = strings.ReplaceAll(strings.Trim(cli.Mount+"/"+name, "/"), "/", " ")
		if qualified {
			name = strings.ReplaceAll(route, "/", " ")
		}
		var m liveMember
		m.route = route
		m.installedID = bead.ID.ID
		m.rc7Verified = rc7
		m.restore = snapshot != nil && snapshot.Path == "core/import"
		m.graphInline = rc7 && route == "stdlib/graph" && bead.Body.Limits.Selector
		read, err := boundCoreRead(data, snapshot)
		if err != nil {
			return nil, err
		}
		m.read = read
		if !qualified {
			m.mode = cli.ModeOf
		}
		m.PackageAuthority.ID = httpapi.ReflectedCLIAuthority
		m.MemberName = "bd/" + strings.ReplaceAll(name, " ", "/")
		m.Safe = bead.Body.Safe || bead.Body.Pure
		m.Signature.Async = "no"
		m.hints = map[string]liveParamHints{}
		c := &m.Metadata.Extern.CLI
		c.Path = "bd " + name
		c.About = bead.Body.About
		c.Hidden = cli.Hidden
		c.Runnable = true
		c.Status = "projected"
		c.Implemented = true
		c.Binding = route
		if bead.Metadata.Playground.PreviewOnly || (bead.Implemented != nil && !*bead.Implemented) {
			c.Binding = ""
			c.Status = "unavailable"
			c.Implemented = false
		} else {
			if m.restore {
				// The verified intrinsic consumes one backup stream, not Call arguments.
				ops = append(ops, m)
				continue
			}
			for _, param := range bead.Body.Signature.Parameters {
				if param.Name == "scope" && liveScopeType(param.Type) {
					m.localScope = true
					continue
				}
				hint := param.Metadata.Extern.CLI
				if rc7 && route == "stdlib/graph" {
					hint.Default = param.Default
				}
				// A provider may omit CLI annotations. Core delete still
				// requires explicit consent to commit in either projection.
				if coreDelete && param.Name == "dryRun" {
					hint.Default = json.RawMessage("true")
				}
				m.hints[param.Name] = hint
				schema, err := liveCoreSchema(param.Type)
				// The verified unpinned<Memory> record accepts the same
				// positional ID spelling as other reference parameters.
				if rc7 && route == "memory/forget" && param.Name == "target" {
					schema = json.RawMessage(`{"type":"ref"}`)
				}
				if err != nil {
					return nil, fmt.Errorf("%s %s: %w", route, param.Name, err)
				}
				typ, _ := json.Marshal(map[string]any{"kind": "json-type", "jsonSchema": map[string]string{"kind": "inline", "text": string(schema)}})
				m.Signature.Parameters = append(m.Signature.Parameters, reflectedParam{Name: param.Name, Type: typ, Required: param.Required})
			}
		}
		ops = append(ops, m)
		if !qualified {
			for _, alias := range cli.Aliases {
				if rc7 && strings.Trim(alias, "/") == strings.ReplaceAll(name, " ", "/") {
					continue
				}
				a := m
				a.MemberName = "bd/" + strings.Trim(alias, "/")
				a.Metadata.Extern.CLI.Path = strings.ReplaceAll(a.MemberName, "/", " ")
				ops = append(ops, a)
			}
		}
	}
	if len(ops) == 0 {
		if qualified {
			return nil, fmt.Errorf("service returned no package operations")
		}
		return rows, nil
	}
	return joinLiveDeclarations(rows, ops)
}

// The CLI inventory also describes groups and commands with no server
// operation. Use the whole member for its signature and canonical address.
// A shared CLI name alone is never enough to select between operations.
func joinLiveDeclarations(rows, ops []liveMember) ([]liveMember, error) {
	if len(rows) == 0 {
		var root liveMember
		root.MemberName = "bd"
		root.PackageAuthority.ID = httpapi.ReflectedCLIAuthority
		root.Metadata.Extern.CLI = httpapi.ReflectedCommand{Path: "bd", Status: "group"}
		rows = append(rows, root)
	}
	byName := make(map[string]int, len(rows))
	for i, row := range rows {
		if _, exists := byName[row.MemberName]; exists {
			return nil, fmt.Errorf("duplicate CLI declaration %q", row.MemberName)
		}
		byName[row.MemberName] = i
	}
	inventory := len(rows)
	for _, op := range ops {
		i, exists := byName[op.MemberName]
		if !exists {
			byName[op.MemberName] = len(rows)
			rows = append(rows, op)
			continue
		}
		if i >= inventory {
			return nil, fmt.Errorf("ambiguous command %q: use bd package", op.MemberName)
		}
		row := &rows[i]
		cli := row.Metadata.Extern.CLI
		if cli.Binding == "" || cli.Binding != op.route {
			continue
		}
		if !cli.Implemented || !cli.Runnable || cli.Status != "projected" || row.Signature.Async != "no" || cli.Path != op.Metadata.Extern.CLI.Path {
			return nil, fmt.Errorf("inconsistent CLI binding %q", cli.Path)
		}
		op.Metadata.Extern.CLI.Flags = cli.Flags
		*row = op
	}
	for _, row := range rows[:inventory] {
		if row.Metadata.Extern.CLI.Binding != "" && row.route == "" {
			return nil, fmt.Errorf("no matching operation for %q", row.MemberName)
		}
	}
	return rows, nil
}

// A field named scope may also be ordinary application data.
func liveScopeType(data json.RawMessage) bool {
	var t struct {
		Kind, ID   string
		JSONSchema struct{ Text string }
		Options    []struct {
			Kind, Of    string
			Constraints struct{ Format string }
		}
	}
	if json.Unmarshal(data, &t) != nil {
		return false
	}
	if t.Kind == "union" && t.Options == nil {
		return true
	}
	if t.Kind == "json-type" {
		var schema liveSchema
		return t.ID == "/$defs/Scope" || json.Unmarshal([]byte(t.JSONSchema.Text), &schema) == nil && strings.HasSuffix(schema.Ref, "#/$defs/Scope")
	}
	for _, o := range t.Options {
		if o.Kind == "scalar" && o.Of == "string" && o.Constraints.Format == "uri" {
			return true
		}
	}
	return false
}

func liveCoreSchema(data json.RawMessage) (json.RawMessage, error) {
	var typ struct {
		Kind, Of string
		Options  []struct {
			Kind  string
			Value json.RawMessage
		}
		Element    json.RawMessage
		JSONSchema struct{ Text string }
	}
	if err := json.Unmarshal(data, &typ); err != nil {
		return nil, err
	}
	switch typ.Kind {
	case "ref":
		return json.RawMessage(`{"type":"ref"}`), nil
	case "scalar":
		if typ.Of == "bool" {
			typ.Of = "boolean"
		}
		return json.Marshal(map[string]string{"type": typ.Of})
	case "union":
		// Literal string choices are CLI words. Mixed unions still require
		// explicit JSON so a string cannot mask an object or a number.
		if len(typ.Options) > 0 {
			for _, opt := range typ.Options {
				if opt.Kind != "literal" || len(opt.Value) == 0 || opt.Value[0] != '"' {
					return json.RawMessage(`{}`), nil
				}
			}
			return json.RawMessage(`{"type":"choice"}`), nil
		}
	case "array":
		element, err := liveCoreSchema(typ.Element)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"type": "array", "items": element})
	case "json-type":
		if json.Valid([]byte(typ.JSONSchema.Text)) {
			return json.RawMessage(typ.JSONSchema.Text), nil
		}
	}
	return json.RawMessage(`{}`), nil
}

// Only an exact pinned Core import descriptor can select this local file
// binding. Never let provider metadata supply a filename or default to stdin.
type projectedBackup struct{ records, dry, conflict liveFlag }

func (b *projectedBackup) flags(cmd *cobra.Command) {
	b.records.label = "file"
	b.dry.label = "bool"
	b.conflict.label = "policy"
	f := cmd.Flags()
	f.Var(&b.records, "records", "JSONL backup file, or - for stdin (required)")
	f.Var(&b.dry, "dryRun", "Validate and report without applying")
	f.Lookup("dryRun").NoOptDefVal = "true"
	f.Var(&b.conflict, "conflict", "Conflict policy (fail, skip or replace)")
}

func (b *projectedBackup) options() (wire.ImportOptions, error) {
	var opts wire.ImportOptions
	if len(b.records.values) != 1 || b.records.values[0] == "" {
		return opts, fmt.Errorf("supply exactly one --records file or -")
	}
	if len(b.dry.values) > 1 || len(b.conflict.values) > 1 {
		return opts, fmt.Errorf("duplicate import control")
	}
	if len(b.dry.values) == 1 {
		v := b.dry.values[0]
		if v != "true" && v != "false" {
			return opts, fmt.Errorf("expected --dryRun=true or false")
		}
		opts.DryRun = v == "true"
		opts.ExplicitDryRun = true
	}
	if len(b.conflict.values) == 1 {
		switch v := b.conflict.values[0]; v {
		case "fail", "skip", "replace":
			opts.Conflict = v
		default:
			return opts, fmt.Errorf("expected --conflict fail, skip or replace")
		}
	}
	return opts, nil
}

func (b *projectedBackup) run(cmd *cobra.Command, m liveMember, format string) error {
	opts, err := b.options()
	if err != nil {
		return err
	}
	if m.conn == nil || m.checkWrite == nil {
		return fmt.Errorf("core/import requires a verified POST transport")
	}
	in := cmd.InOrStdin()
	if path := b.records.values[0]; path != "-" {
		file, e := os.Open(path) // #nosec G304 -- explicit local --records path
		if e != nil {
			return e
		}
		defer func() { _ = file.Close() }()
		in = file
	}
	data, err := io.ReadAll(in)
	if err != nil {
		return bdpLocalError("import: %v", err)
	}
	backup, err := httpapi.ParseRC7Backup(data)
	if err != nil {
		return bdpLocalError("import: %v", err)
	}
	if err := m.checkWrite(); err != nil {
		return err
	}
	res, err := m.conn.Import(cmd.Context(), data, opts)
	if err != nil {
		return bdpLocalError("import: %v", err)
	}
	if res.Problem != nil {
		return bdpReportProblem(cmd.ErrOrStderr(), format, "import", "connected service", res.Status, res.Problem)
	}
	ack, err := decodeImportAck(res.Answer)
	if err == nil {
		err = ack.checkBackup(backup)
	}
	if err != nil {
		return bdpLocalError("import: %v", err)
	}
	if opts.DryRun && !ack.Complete {
		return bdpLocalError("import preview reported a committed prefix")
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(res.Answer); err != nil {
		return err
	}
	if !ack.Complete {
		return bdpLocalError("partial import: reconcile accepted records before retrying")
	}
	if len(ack.Tallies.Conflicts) > 0 && !(opts.Conflict == "skip" && res.Status == 200) {
		return &exitError{Code: bdpExitClientError}
	}
	return nil
}
