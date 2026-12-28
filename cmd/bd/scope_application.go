package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/rc8read"
)

type singleOperand struct {
	pflag.Value
	used bool
	key  string
	argv []string
}

func (v *singleOperand) Set(s string) error {
	if (v.key == "dry-run" || v.key == "history") && s != "true" && s != "false" {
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
		return a == "export" || a == "import" || a == "show" || a == "list" || a == "create" || a == "update" || a == "delete" || a == "revisions"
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
	for _, key := range []string{"authority", "target", "properties"} {
		if flags.Lookup(key) == nil {
			added = append(added, key)
		}
	}
	cmd.Annotations[skipStoreAnnotation] = "1"
	cmd.Args = func(c *cobra.Command, _ []string) error {
		restore := func(args []string) error {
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
			cmd.Long = "Write one validated whole current JSONL file to stdout. History export is unavailable."
			flags.Bool("history", false, "Only --history=false is supported")
		} else {
			cmd.Use = "import <file|->"
			cmd.Short = "Import one complete current BDP JSONL backup"
			cmd.Long = "Read one current backup from a path or - for stdin. Import commits by default. Use --dry-run=true for a preview. Do not repeat an interrupted import without reconciling the destination."
			flags.String("file", "", "Backup file path or - for stdin")
			flags.String("conflict", "", "Conflict policy: fail (default), skip, or replace")
		}
	}
	if cmd.Name() == "delete" {
		cmd.Use = "delete <id>"
		cmd.Short = "Preview BDP deletion, or commit with --dry-run=false"
		cmd.Long = "Delete exactly one current BDP target. Preview is the default. Use --if-revision to guard either the preview or the commit."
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
	if cmd.Name() == "create" {
		flags.String("authority", "", "Exact authority URI of the declared BDP type")
		flags.Lookup("body").Hidden = false
		flags.Lookup("body").Usage = "Initial BDP body as a JSON object"
	}
	if cmd.Name() == "create" || cmd.Name() == "update" {
		flags.String("properties", "", "Initialize or merge a BDP body from a JSON object")
	}
	keys := []string{"authority", "properties", "body", "if-revision", "type", "id", "limit", "target", "after", "dry-run"}
	if cmd.Name() == "import" {
		keys = []string{"file", "input", "conflict", "dry-run"}
	}
	if cmd.Name() == "export" {
		keys = []string{"history"}
	}
	for _, key := range keys {
		if f := flags.Lookup(key); f != nil && (key != "dry-run" || cmd.Name() == "delete" || cmd.Name() == "import") {
			f.Value = &singleOperand{Value: f.Value, key: key, argv: argv}
		}
	}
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
			flags[f.Name] = f.Value.String()
		}
	})
	op, err := rc8read.PlanApplication(name, args, flags)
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
	if output.Len() != 0 {
		if _, e := output.WriteTo(os.Stdout); e != nil {
			return bdpLocalError("writing BDP result: %v", e)
		}
	}
	if code != 0 {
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
