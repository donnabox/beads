package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/rc8read"
	"github.com/steveyegge/beads/internal/ui"
)

type singleOperand struct {
	pflag.Value
	used bool
	key  string
	argv []string
}

func (v *singleOperand) Set(s string) error {
	if (v.key == "dry-run" || v.key == "cascade" || v.key == "history" || v.key == "data-only") && s != "true" && s != "false" {
		return errors.New("expected true or false")
	}
	if v.used {
		return errors.New("duplicate BDP operand")
	}
	if strings.HasPrefix(s, "--") && !slices.Contains(v.argv, "--"+v.key+"="+s) {
		return errors.New("missing BDP operand")
	}
	v.used = true
	return v.Value.Set(s)
}

// Avoid Cobra Find (which merges inherited flags) and diagnostic workspace
// discovery on native invocations. Only a direct saved pair is a hint.
// Normal discovery must still select that same target before registration.
func savedApplicationHint() *httpclient.Target {
	check := func(dir string) *httpclient.Target {
		info, err := os.Lstat(httpclient.TargetPath(dir))
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		cfg, err := configfile.LoadForDiscovery(dir)
		if err != nil || cfg == nil || cfg.GetBackend() != httpclient.Backend {
			return nil
		}
		target, err := httpclient.LoadTarget(dir)
		if err != nil || !target.AnonymousBDP {
			return nil
		}
		return &target
	}
	for _, key := range []string{"BEADS_DB", "BD_DB"} {
		if db := os.Getenv(key); db != "" {
			if filepath.Base(db) == ".beads" {
				return check(db)
			}
			return check(filepath.Dir(db))
		}
	}
	if dir := os.Getenv("BEADS_DIR"); dir != "" {
		return check(dir)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}
	walk := beads.NewAncestorDirWalk(cwd, cwd)
	for parent, ok := walk.Next(); ok; parent, ok = walk.Next() {
		dir := filepath.Join(parent, ".beads")
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			return check(dir)
		}
		if _, err := os.Lstat(filepath.Join(parent, ".git")); !os.IsNotExist(err) {
			break
		}
	}
	return nil
}

// A workspace hint is available before parsing. Personal selection is
// authoritative only after parsing. Keep the native handler and its argument
// checks on this invocation so -R and qualified IDs can take precedence.
type nativeApplicationKey struct{}

func selectNamedApplication(cmd *cobra.Command, args []string) error {
	restore, _ := cmd.Context().Value(nativeApplicationKey{}).(func([]string) error)
	if restore == nil {
		return nil
	}
	return restore(args)
}

// Register the Core operands on the ordinary Cobra command only in a
// workspace that explicitly selected anonymous BDP. Recheck the selection
// after Cobra has resolved global options and the working directory.
func registerSavedApplication(argv []string) {
	registerSavedChanges(argv)
	if !slices.ContainsFunc(argv, func(a string) bool {
		return a == "core" || a == "export" || a == "import" || a == "show" || a == "list" || a == "create" || a == "update" || a == "delete" || a == "revisions"
	}) {
		return
	}
	hint := savedApplicationHint()
	if hint == nil {
		return
	}
	if slices.Contains(argv, "revisions") {
		current, e := activeTarget(rootCmd)
		if e != nil || !reflect.DeepEqual(current, hint) {
			return
		}
		history := &cobra.Command{Use: "revisions <id>", Short: "Read retained BDP revisions oldest first, including retired states", GroupID: "setup"}
		history.Flags().String("limit", "", "Positive history window size")
		history.Flags().String("after", "", "Resume from an opaque history cursor")
		rootCmd.AddCommand(history)
	}
	if slices.Contains(argv, "core") {
		for _, a := range argv {
			if strings.HasPrefix(a, "-R") || a == "--remote" || strings.HasPrefix(a, "--remote=") {
				return
			}
		}
		// Resolve only an explicit saved command tree, never a flag value.
		args := argv
		for len(args) > 0 && strings.HasPrefix(args[0], "-") {
			switch {
			case args[0] == "--output-format" && len(args) > 1:
				args = args[2:]
			case args[0] == "--json" || strings.HasPrefix(args[0], "--output-format="):
				args = args[1:]
			default:
				return
			}
		}
		if len(args) > 0 && args[0] == "core" {
			current, e := activeTarget(rootCmd)
			if e != nil || !reflect.DeepEqual(current, hint) {
				return
			}
			branch := &cobra.Command{Use: "core", Short: "Installed Core operations", GroupID: "setup"}
			rootCmd.AddCommand(branch)
			for _, verb := range []string{"show", "list", "create", "update", "delete", "export", "import"} {
				leaf := &cobra.Command{Use: verb, Annotations: map[string]string{skipStoreAnnotation: "1", "installed-core": "1"}}
				branch.AddCommand(leaf)
				fs := leaf.Flags()
				singles := map[string]string{"show": "target", "list": "limit type", "create": "type id id-prefix body authority properties metadata", "update": "target if-revision properties replace-properties metadata", "delete": "target if-revision if-affected"}
				for _, k := range strings.Fields(singles[verb]) {
					fs.String(k, "", k)
					f := fs.Lookup(k)
					f.Value = &singleOperand{Value: f.Value, key: k, argv: argv}
				}
				if verb == "delete" {
					fs.Bool("dry-run", true, "Preview")
					fs.Bool("cascade", false, "Consent to cascade")
				}
				if verb == "list" {
					fs.StringArray("where", nil, "Match rows")
				}
				if verb == "export" || verb == "import" {
					leaf.Annotations["saved-bdp-transfer"] = "1"
					if verb == "export" {
						fs.Bool("data-only", false, "Export current data without installed dependencies")
						fs.Bool("history", false, "Only --history=false is supported")
					} else {
						fs.String("file", "", "Read backup from path or - for stdin")
						fs.String("input", "", "Read backup from path or - for stdin")
						fs.String("conflict", "", "fail, skip or replace")
						fs.Bool("dry-run", false, "Preview import")
					}
					fs.VisitAll(func(f *pflag.Flag) { f.Value = &singleOperand{Value: f.Value, key: f.Name, argv: argv} })
				} else {
					addProjectionFlags(leaf)
				}
				guardSingularEdits(fs, argv)
				listOperands(leaf, argv)
				configureCoreHelp(leaf, hint)
				leaf.RunE = func(c *cobra.Command, operands []string) error {
					selected, e := activeTarget(c)
					if e != nil || !reflect.DeepEqual(selected, hint) {
						return bdpLocalError("saved BDP workspace changed")
					}
					c.SetContext(context.WithValue(c.Context(), inventoryTargetKey{}, *selected))
					return runSavedApplication(c, operands)
				}
			}
			return
		}
	}
	cmd, _, err := rootCmd.Find(argv)
	if err != nil || cmd == nil || cmd.Parent() != rootCmd {
		return
	}
	switch cmd.Name() {
	case "export", "import", "show", "list", "create", "update", "delete", "revisions":
	default:
		return
	}
	initial, err := activeTarget(cmd)
	if err != nil || !reflect.DeepEqual(initial, hint) {
		return
	}
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	nativeRun, nativeArgs := cmd.RunE, cmd.Args
	prev, hadSkip := cmd.Annotations[skipStoreAnnotation]
	flags := cmd.Flags()
	added := []string{}
	for _, key := range []string{"authority", "target", "properties", "where", "data-only", "if-affected", "id-prefix", "history", "conflict", "file"} {
		if flags.Lookup(key) == nil {
			added = append(added, key)
		}
	}
	cmd.Annotations[skipStoreAnnotation] = "1"
	cmd.Args = func(c *cobra.Command, _ []string) error {
		restore := func(args []string) error {
			if format := c.Context().Value(indexFormatKey{}); format == "page" || format == "markdown" || format == "jsonl" {
				return HandleError("output format requires the saved BDP connection")
			}
			for _, key := range added {
				if f := flags.Lookup(key); f != nil && f.Changed {
					return HandleError("--%s requires the saved BDP connection", key)
				}
			}
			if hadSkip {
				c.Annotations[skipStoreAnnotation] = prev
			} else {
				delete(c.Annotations, skipStoreAnnotation)
			}
			flags.VisitAll(func(f *pflag.Flag) {
				if v, ok := f.Value.(*singleOperand); ok {
					f.Value = v.Value
				}
			})
			c.RunE, c.Args = nativeRun, nativeArgs
			return c.ValidateArgs(args)
		}
		c.SetContext(context.WithValue(c.Context(), nativeApplicationKey{}, restore))
		return nil
	}
	if cmd.Name() == "export" || cmd.Name() == "import" {
		cmd.Annotations["saved-bdp-transfer"] = "1"
		cmd.Example = ""
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) { f.Hidden = f.Name != "input" && f.Name != "dry-run" })
		if cmd.Name() == "export" {
			cmd.Use = "export"
			cmd.Short = "Export a current BDP backup to stdout"
			cmd.Long = "Write a whole current JSONL backup by default. --data-only requests a partial transfer requiring matching installed packages. Only data without installed dependencies is supported for partial transfers. History is unavailable."
			flags.Bool("data-only", false, "Request partial transfer (requires an export offer and client support)")
			flags.Bool("history", false, "Only --history=false is supported")
		} else {
			cmd.Use = "import [file|-]"
			cmd.Short = "Import one complete current BDP JSONL backup"
			cmd.Long = "Read one current backup from a path or stdin (default). Import commits by default. Use --dry-run=true for a preview. Do not repeat an interrupted import without reconciling the destination."
			flags.String("file", "", "Backup file path or - for stdin")
			flags.String("conflict", "", "Conflict policy: fail (default), skip, or replace")
		}
	}
	if cmd.Name() == "delete" {
		cmd.Use = "delete <id>"
		cmd.Short = "Preview BDP deletion, or commit with --dry-run=false"
		cmd.Long = "Preview one target by default. Stay on the same scope and pass --dry-run=false with the reviewed --if-revision to commit. If preview returns an affected token, use --if-affected with that token on commit. The membership may change. Preview again after a stale guard."
		flags.String("if-affected", "", "Require the exact preview token for membership protection")
		cmd.Example = ""
		flags.Lookup("dry-run").Usage = "Preview only unless explicitly set to false"
		flags.Lookup("if-revision").Usage = "Require this exact current revision"
		for _, key := range []string{"cascade", "force", "from-file"} {
			flags.Lookup(key).Hidden = true
		}
	}
	if cmd.Name() == "delete" || cmd.Name() == "revisions" || cmd.Name() == "update" || cmd.Name() == "show" {
		if flags.Lookup("target") == nil {
			flags.String("target", "", "BDP resource ID instead of a positional target")
		}
	}
	// Cobra prints native defaults even though the BDP plan takes only
	// explicitly supplied operands. Change presentation only during help.
	if cmd.Name() == "list" || cmd.Name() == "create" {
		flag, displayed := flags.Lookup("limit"), "0"
		if cmd.Name() == "create" {
			flag, displayed = flags.Lookup("type"), ""
		}
		help := cmd.HelpFunc()
		cmd.SetHelpFunc(func(c *cobra.Command, args []string) {
			prior := flag.DefValue
			defer func() { flag.DefValue = prior }()
			flag.DefValue = displayed
			help(c, args)
		})
	}
	if cmd.Name() == "show" || cmd.Name() == "list" {
		if cmd.Name() == "show" {
			cmd.Short = "Read a whole BDP resource"
			cmd.Use = "show <id[@revision]>..."
		}
		cmd.Example = ""
		cmd.Long = "Read whole resources by default. Matching chooses rows. Use --include, --omit and --expand when supported. Where supported, authorized expansion runs before inclusion and then omission. Both id and type remain. A selector can repeat options such as --expand owner --expand author --include /body/title --include /body/count --omit /body/count --omit /body/private."
		cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) { f.Hidden = (cmd.Name() != "list" || f.Name != "limit") && f.Name != "target" })
		if cmd.Name() == "list" {
			cmd.Use = "list"
			cmd.Short = "List whole BDP resources with optional matching conditions"
			cmd.Long += " Inspect List limits with bd operations. Combine comparisons with lowercase 'and' or repeat --where. All tests must match. Use a declared type for unambiguous property flags. An empty conditions array disables predicates. Intrinsic List supports direct scalar body equality only. Use --output-format jsonl for one whole resource per line."
			cmd.Example = "  bd list --where 'count = 43'\n  bd list --where 'count >= 43 and active = true' --where 'metadata.team = \"export\"'"
			flags.StringArray("where", nil, "Match rows using PATH OP JSON (repeatable)")
			flags.Lookup("limit").Usage = "Maximum matching rows (omit or use zero for all)"
		}
	}
	if cmd.Name() == "create" {
		cmd.Use = "create --type TYPE"
		cmd.Short = "Create a typed BDP resource"
		cmd.Long = "Use --id for an exact ID or --id-prefix for a literal prefix, including a trailing slash. Omit both to delegate allocation."
		cmd.Example = ""
		cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) { f.Hidden = f.Name != "type" && f.Name != "id" && f.Name != "body" })
		flags.Lookup("id").Usage = "Exact requested resource ID"
		flags.Lookup("type").Usage = "Declared BDP type"
		flags.String("id-prefix", "", "Literal prefix for a service-allocated ID")
		flags.String("authority", "", "Exact authority URI of the declared BDP type")
		flags.Lookup("body").Hidden = false
		flags.Lookup("body").Usage = "Initial BDP body as a JSON object"
	}
	if cmd.Name() == "update" {
		flags.String("replace-properties", "", "Replace the whole body with a JSON object")
	}
	if cmd.Name() == "create" || cmd.Name() == "update" {
		flags.String("properties", "", "Initialize or merge a BDP body from a JSON object")
	}
	added = append(added, addProjectionFlags(cmd)...)
	guardSingularEdits(flags, argv)

	keys := []string{"replace-properties", "id-prefix", "if-affected", "authority", "properties", "body", "if-revision", "type", "id", "limit", "target", "after"}
	if cmd.Name() == "import" {
		keys = []string{"file", "input", "conflict", "dry-run"}
	}
	if cmd.Name() == "export" {
		keys = []string{"history", "data-only"}
	}
	for _, key := range keys {
		if f := flags.Lookup(key); f != nil && (key != "dry-run" || cmd.Name() == "delete" || cmd.Name() == "import") {
			f.Value = &singleOperand{Value: f.Value, key: key, argv: argv}
		}
	}
	added = append(added, listOperands(cmd, argv)...)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		selected, err := activeTarget(cmd)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(initial, selected) {
			return bdpLocalError("saved BDP workspace changed during command selection")
		}
		if cmd.CalledAs() != cmd.Name() {
			return HandleError("use the canonical BDP command name")
		}
		cmd.SetContext(context.WithValue(cmd.Context(), inventoryTargetKey{}, *selected))
		return runSavedApplication(cmd, args)
	}
}

func runSavedApplication(cmd *cobra.Command, args []string) error {
	name := cmd.Name()
	flags := map[string]string{}
	cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Changed {
			if _, ordered := f.Value.(*orderedFilter); ordered {
				return
			}
			flags[f.Name] = f.Value.String()
			if values, ok := f.Value.(pflag.SliceValue); ok && f.Name != "where" {
				encoded, _ := json.Marshal(values.GetSlice())
				flags[f.Name] = string(encoded)
			}
		}
	})
	op, err := rc8read.PlanApplication(name, args, flags)
	if name == "list" {
		if ordered, ok := cmd.Flags().Lookup("where").Value.(*orderedFilter); ok {
			if err := op.SetFilters(*ordered.order); err != nil {
				return HandleError("expected --where PATH OP JSON")
			}
		}
	}
	if name == "show" {
		op.RenderShow = ui.IsTerminal() && !jsonOutput
		op.MarkdownShow = cmd.Context().Value(indexFormatKey{}) == "markdown"
	}
	op.LinesList = name == "list" && cmd.Context().Value(indexFormatKey{}) == "jsonl"
	op.MarkdownList = name == "list" && cmd.Context().Value(indexFormatKey{}) == "markdown"
	op.TerminalList = name == "list" && !jsonOutput && (op.MarkdownList || !cmd.Root().PersistentFlags().Changed("output-format")) && ui.IsTerminal()
	op.Page = cmd.Context().Value(indexFormatKey{}) == "page"
	op.Explicit = cmd.Annotations["installed-core"] == "1"
	if err != nil {
		return HandleError("%v", err)
	}
	if name == "export" {
		format, _ := cmd.Context().Value(indexFormatKey{}).(string)
		if cmd.Root().PersistentFlags().Changed("output-format") && format != "jsonl" || cmd.Root().PersistentFlags().Changed("json") && jsonOutput {
			return HandleError("BDP export requires JSONL")
		}
	}
	if name == "import" || name == "create" || name == "update" || name == "delete" {
		if err := bdpReadonlyRefusal(name); err != nil {
			return err
		}
	}
	if name == "import" {
		in := os.Stdin
		if op.Input != "-" {
			in, err = os.Open(op.Input) // #nosec G304 -- explicit local backup supplied by the operator.
			if err != nil {
				return bdpLocalError("opening BDP backup: %v", err)
			}
			defer func() { _ = in.Close() }()
		}
		if err = op.LoadBackup(in); err != nil {
			return bdpLocalError("reading BDP backup: %v", err)
		}
	}
	conn, server, err := savedReader(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	pair, err := readDiscovery(ctx, conn.Client, nil)
	if err != nil {
		var p *wire.ProblemError
		if errors.As(err, &p) && rc8read.ValidDiscoveryProblem(pair.problem, p.Status) {
			return bdpReportProblem(os.Stdout, "raw", name, server, p.Status, pair.problem)
		}
		return bdpLocalError("reading BDP discovery: %v", err)
	}
	client, err := conn.Client.AnonymousBDPHTTP()
	if err != nil {
		return bdpLocalError("%v", err)
	}
	var output bytes.Buffer
	code, err := op.Execute(ctx, client, conn.Client.BaseURL().JoinPath("/").String(), pair.caps, &output)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: BDP %s: %v\n", name, err)
	}
	hasOutput := output.Len() != 0
	if hasOutput {
		if _, e := output.WriteTo(os.Stdout); e != nil {
			return bdpLocalError("writing BDP result: %v", e)
		}
	}
	if code != 0 {
		// The result or diagnostic is already written. Avoid adding Cobra
		// usage and a second, generic exit-code diagnostic after a Call.
		if cmd.Annotations["installed-core"] == "1" && (err != nil || hasOutput) {
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
		}
		return &exitError{Code: code}
	}
	return nil
}

// Add the specialized read only for the current anonymous workspace. It
// neither intercepts legacy bd bdp commands nor initializes native storage.
func registerSavedChanges(argv []string) {
	if !slices.Contains(argv, "changes") {
		return
	}
	hint := savedApplicationHint()
	if hint == nil {
		return
	}
	initial, err := activeTarget(rootCmd)
	if err != nil || !reflect.DeepEqual(initial, hint) {
		return
	}
	cmd := &cobra.Command{
		Use: "changes", Short: "Read the saved BDP change log as JSONL or follow with --output-format sse",
		Long:    "Reads a finite JSONL window by default. Use --output-format sse for an open stream. Resume with --epoch and --after from the last applied event. A positive position requires the matching epoch. No automatic reconnect or checkpoint is performed.",
		GroupID: "setup", Args: cobra.NoArgs, Annotations: map[string]string{skipStoreAnnotation: "1"},
	}
	for _, spec := range [][2]string{{"epoch", "Expected change log epoch"}, {"after", "Read after this ordinal (zero requires complete history)"}, {"limit", "Maximum number of events, greater than zero"}} {
		cmd.Flags().String(spec[0], "", spec[1])
		f := cmd.Flags().Lookup(spec[0])
		f.Value = &singleOperand{Value: f.Value, key: spec[0], argv: argv}
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		selected, err := activeTarget(cmd)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(initial, selected) {
			return bdpLocalError("saved BDP workspace changed during command selection")
		}
		format, _ := cmd.Context().Value(indexFormatKey{}).(string)
		if cmd.Root().PersistentFlags().Changed("output-format") && format == "" {
			return HandleError("changes requires jsonl or sse")
		}
		values := map[string]string{}
		for _, k := range []string{"epoch", "after", "limit"} {
			f := cmd.Flags().Lookup(k)
			if f.Changed && f.Value.String() == "" {
				return HandleError("empty --%s", k)
			}
			values[k] = f.Value.String()
		}
		plan, err := rc8read.PlanChanges(values["epoch"], values["after"], values["limit"], format == "sse")
		if err != nil {
			return HandleError("invalid changes position or limit")
		}
		cmd.SetContext(context.WithValue(cmd.Context(), inventoryTargetKey{}, *selected))
		conn, server, err := savedReader(cmd)
		if err != nil {
			return err
		}
		ctx := getRootContext()
		pair, err := readDiscovery(ctx, conn.Client, nil)
		if err != nil {
			var p *wire.ProblemError
			if errors.As(err, &p) && rc8read.ValidDiscoveryProblem(pair.problem, p.Status) {
				return bdpReportProblem(os.Stdout, "raw", cmd.Name(), server, p.Status, pair.problem)
			}
			return bdpLocalError("reading BDP discovery: %v", err)
		}
		client, err := conn.Client.AnonymousBDPHTTP()
		if err != nil {
			return bdpLocalError("%v", err)
		}
		fields, _ := cmd.Context().Value(metadataKey{}).(rc8read.RequestMetadata)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		code, err := plan.Read(ctx, client, conn.Client.BaseURL().JoinPath("/").String(), pair.caps, fields, os.Stdout)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: BDP changes: %v\n", err)
		}
		if code != 0 {
			return &exitError{Code: code}
		}
		return nil
	}
	rootCmd.AddCommand(cmd)
}

func guardSingularEdits(fs *pflag.FlagSet, argv []string) {
	for _, k := range []string{"dry-run", "cascade", "patch-properties", "patch-metadata", "replace-metadata"} {
		if f := fs.Lookup(k); f != nil {
			f.Value = &singleOperand{Value: f.Value, key: k, argv: argv}
		}
	}
}

func addProjectionFlags(c *cobra.Command) []string {
	fs := c.Flags()
	var added []string
	add := func(k, kind string) {
		if fs.Lookup(k) != nil {
			return
		}
		added = append(added, k)
		switch kind {
		case "many":
			fs.StringArray(k, nil, k)
		case "bool":
			fs.Bool(k, false, k)
		default:
			fs.String(k, "", k)
		}
	}
	switch c.Name() {
	case "create", "update":
		add("set-property", "many")
		add("set-metadata", "many")
		if c.Name() == "update" {
			add("unset-property", "many")
			add("unset-metadata", "many")
			for _, k := range []string{"patch-properties", "patch-metadata", "replace-metadata"} {
				add(k, "")
			}
		}
	case "list", "show":
		for _, k := range []string{"include", "omit", "expand"} {
			add(k, "many")
		}
		if c.Name() == "list" {
			add("include-system", "bool")
			add("scan", "bool")
			add("after-id", "")
			fs.Lookup("scan").Usage = "Order by ascending local ID."
			fs.Lookup("after-id").Usage = "With --scan, start after this decoded local ID."
			add("authority", "")
			add("exact-type", "")
		}
	}
	return added
}

// Preserve flag order across --where, type selection and generated predicates.
// Candidate names are accepted only after checking live type declarations.
type orderedFilter struct {
	key   string
	order *[]rc8read.FilterOperand
}

func (v *orderedFilter) Type() string   { return "string" }
func (v *orderedFilter) String() string { return "" }
func (v *orderedFilter) Set(raw string) error {
	if raw == "" {
		return errors.New("empty condition")
	}
	*v.order = append(*v.order, rc8read.FilterOperand{Name: v.key, Value: raw})
	return nil
}
func listOperands(cmd *cobra.Command, argv []string) []string {
	if cmd.Name() != "list" {
		return nil
	}
	for _, s := range argv {
		if s == "--remote" || strings.HasPrefix(s, "--remote=") || strings.HasPrefix(s, "-R") {
			return nil
		}
	}
	fs := cmd.Flags()
	for _, key := range []string{"scan", "after-id", "include-system"} {
		if f := fs.Lookup(key); f != nil {
			f.Value = &singleOperand{Value: f.Value, key: key, argv: argv}
		}
	}
	var order []rc8read.FilterOperand
	for _, key := range []string{"where", "type", "exact-type", "authority"} {
		f := fs.Lookup(key)
		if f == nil {
			continue
		}
		f.Value = &orderedFilter{key, &order}
		f.Hidden = false
	}
	var added []string
	for _, s := range argv {
		if !strings.HasPrefix(s, "--") {
			continue
		}
		key, _, _ := strings.Cut(s[2:], "=")
		if key == "" || key == "help" || fs.Lookup(key) != nil || rootCmd.PersistentFlags().Lookup(key) != nil {
			continue
		}
		if strings.Trim(key, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			continue
		}
		fs.Var(&orderedFilter{key, &order}, key, "Declared property filter")
		added = append(added, key)
	}
	return added
}

// Only a help request may augment the local description. Dispatch independently
// resolves the target and installation, even after a successful help lookup.
func configureCoreHelp(cmd *cobra.Command, hint *httpclient.Target) {
	descriptions := map[string]string{
		"show":   "Read one or more resources through installed Core Show.",
		"list":   "List resources through installed Core List.",
		"create": "Create a resource of an installed type.",
		"update": "Update a resource, optionally checking its current revision.",
		"delete": "Preview a deletion. Pass --dry-run=false to commit it.",
	}
	name := cmd.Name()
	if name == "export" {
		cmd.Short = "Write a current JSONL backup."
		return
	}
	if name == "import" {
		cmd.Short = "Import a current JSONL backup from file or stdin. Use --dry-run=true to preview."
		return
	}
	cmd.Short = descriptions[name]
	switch name {
	case "show":
		cmd.Use = "show <id[@revision]>..."
	case "update", "delete":
		cmd.Use = name + " <id>"
	}
	for key, usage := range map[string]string{
		"include":            "Keep a JSON Pointer path (repeatable). ID and type remain.",
		"omit":               "Remove a JSON Pointer path after inclusion (repeatable).",
		"expand":             "Expand an authorized reference one hop when supported.",
		"limit":              "Maximum matching rows. Omit or use zero for all.",
		"where":              "Match rows using PATH OP JSON (repeatable).",
		"target":             "Resource ID instead of a positional operand.",
		"id":                 "Exact requested resource ID.",
		"id-prefix":          "Literal prefix for a service-allocated ID.",
		"type":               "Declared resource type.",
		"exact-type":         "Match this type without subtypes.",
		"authority":          "Authority that defines the type.",
		"properties":         "Body properties as a JSON object.",
		"body":               "Initial body as a JSON object.",
		"metadata":           "Resource metadata as a JSON object.",
		"replace-properties": "Replace the whole body with this JSON object.",
		"if-revision":        "Require this exact current revision.",
		"if-affected":        "Require a matching token from the deletion preview.",
	} {
		if f := cmd.LocalNonPersistentFlags().Lookup(key); f != nil && (f.Usage == key || key == "where") {
			f.Usage = usage
		}
	}
	help := cmd.HelpFunc()
	cmd.SetHelpFunc(func(c *cobra.Command, args []string) {
		c.Long = c.Short + "\n\nAvailability could not be verified for this connection."
		defer help(c, args)
		current, err := activeTarget(c)
		if err != nil || !reflect.DeepEqual(current, hint) || hint.ExpectProjectID != "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithValue(c.Context(), inventoryTargetKey{}, *hint), 15*time.Second)
		defer cancel()
		probe := &cobra.Command{Use: "operations"}
		probe.SetContext(ctx)
		conn, _, err := savedReader(probe)
		if err != nil {
			return
		}
		pair, err := readDiscoveryPair(ctx, conn.Client, nil, false, nil)
		if err != nil {
			return
		}
		client, err := conn.Client.AnonymousBDPHTTP()
		if err != nil {
			return
		}
		info, err := rc8read.ReadCoreHelp(ctx, client, conn.Client.BaseURL().JoinPath("/").String(), name, pair.caps)
		if err != nil {
			return
		}
		if info == nil {
			c.Long = c.Short + "\n\nUnavailable on this connection."
			if name == "list" || name == "show" {
				c.Long += " Try bd " + name + " for the intrinsic read."
			}
			return
		}
		if info.Short != "" {
			c.Short = info.Short
		}
		c.Long = strings.TrimSpace(c.Short + "\n\n" + info.Long)
		for key, text := range info.Parameters {
			if f := c.LocalNonPersistentFlags().Lookup(key); f != nil {
				f.Usage = text
			}
		}
		switch name {
		case "show":
			c.Long += "\n\nEach target sends one installed Call. Use --include or --omit to select fields. Plain bd show prefers an equivalent direct read."
		case "list":
			if info.Compare {
				c.Long += "\n\nUse --where to compare fields."
				if !info.Not {
					c.Long += " This installation does not support negated conditions."
				}
			} else {
				c.Flags().Lookup("where").Hidden = true
			}
			if !info.IsType {
				for _, key := range []string{"type", "exact-type", "authority"} {
					c.Flags().Lookup(key).Hidden = true
				}
				c.Long += " Type filters are unavailable on this installation."
			}
			if info.MaxLimit != "" {
				c.Long += " The maximum positive --limit is " + info.MaxLimit + "."
			}
			if info.Selector {
				c.Long += " Use --include or --omit to select fields."
			} else {
				for _, k := range []string{"include", "omit", "expand"} {
					c.Flags().Lookup(k).Hidden = true
				}
			}
		case "delete":
			if !info.IfAffected {
				c.Flags().Lookup("if-affected").Hidden = true
				c.Long += "\n\nMembership can change after preview. This installation issues no affected-set token."
			}
		}
	})
}
