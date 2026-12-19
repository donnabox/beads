package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	bdhttp "github.com/steveyegge/beads/backend/http"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

var personalName = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,62}$")

func init() {
	rootCmd.PersistentFlags().StringP("remote", "R", "", "Use a named service for this command")
	rootCmd.AddCommand(newRemoteCommand())
	bdpClassify(bdpClassClient, "", "remote")
	cobra.OnFinalize(clearRemoteSelection)
}

func newRemoteCommand() *cobra.Command {
	root := &cobra.Command{
		Use: "remote [NAME [COMMAND ...]]", GroupID: "setup", Short: "Manage personal services or run a service's projected CLI",
		Long:               "Manage personal services. Use bd remote NAME --help to discover a BDP service's commands.",
		DisableFlagParsing: true, Args: cobra.ArbitraryArgs, SilenceUsage: true, SilenceErrors: true,
		Annotations: map[string]string{skipStoreAnnotation: "1"},
		RunE:        runRemoteProjection,
	}
	for _, op := range []struct {
		use, short string
		min, max   int
	}{
		{"add NAME URL", "Register a personal service without contacting it", 2, 2},
		{"list", "List personal services", 0, 0},
		{"show NAME", "Inspect a personal service", 1, 1},
		{"remove NAME", "Forget a personal service", 1, 1},
		{"default [NAME]", "Show or set the fallback outside Beads workspaces", 0, 1},
	} {
		c := &cobra.Command{Use: op.use, Short: op.short, Args: remoteArgs(op.min, op.max), SilenceUsage: true, SilenceErrors: true, RunE: runRemoteManagement}
		switch c.Name() {
		case "add":
			c.Flags().String("protocol", "", "Force v0 or bdp instead of detecting on first use")
			c.Flags().Bool("default", false, "Make this remote the user default")
		case "remove":
			c.Flags().Bool("force", false, "Also clear the user default if it names this remote")
		case "default":
			c.Flags().Bool("clear", false, "Clear the user default")
		}
		root.AddCommand(c)
	}
	return root
}

// Explain the missing operand in terms of the task, before loading config
// or opening a connection. Do not echo extra arguments that may contain secrets.
func remoteArgs(minimum, maximum int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) >= minimum && len(args) <= maximum {
			return nil
		}
		problem := "takes only one remote name"
		hint := "Run 'bd remote list' to see saved names."
		switch cmd.Name() {
		case "add":
			problem = "requires a name followed by a service URL"
			if len(args) == 1 && isRemoteName(args[0]) {
				problem = "requires a service URL after the remote name"
			}
			hint = "Example: bd remote add work https://example.com/bdp"
		case "list":
			problem = "takes no arguments"
			hint = "Run 'bd remote show NAME' to inspect one remote."
		case "default":
			problem = "takes at most one remote name"
			hint = "Omit NAME to see the default, or use 'bd remote default --clear' to clear it."
		default:
			if len(args) == 0 {
				problem = "requires a remote name"
			} else if cmd.Name() == "show" {
				hint = "To show a resource, use 'bd remote NAME show ID' or 'bd show //NAME/ID'."
			}
		}
		message := fmt.Sprintf("%s %s.", cmd.CommandPath(), problem)
		recovery := fmt.Sprintf("Usage: %s %s\n%s", cmd.Parent().CommandPath(), cmd.Use, hint)
		if jsonOutput {
			jsonStdoutError(message, recovery)
			return &exitError{Code: 1}
		}
		return HandleError("%s\n%s", message, recovery)
	}
}

func remoteEndpoint(r config.NamedRemote) (httpclient.Target, error) {
	u, err := url.Parse(r.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(r.URL, "#") || (u.Scheme != "https" && u.Scheme != "http") {
		return httpclient.Target{}, fmt.Errorf("expected an HTTP(S) service URL without user information, query or fragment")
	}
	if requiresPlaintextConsent(u) && !r.Plaintext {
		return httpclient.Target{}, fmt.Errorf("use HTTPS outside loopback or explicitly connect with --allow-plaintext")
	}
	if r.Protocol != "" {
		if _, err := wire.ParseProtocol(r.Protocol); err != nil {
			return httpclient.Target{}, err
		}
	}
	if r.CAFile != "" && !filepath.IsAbs(r.CAFile) {
		return httpclient.Target{}, fmt.Errorf("expected an absolute CA file path")
	}
	return httpclient.Target{BaseURL: u, Protocol: r.Protocol, ExpectProjectID: r.Project, V0NotOffered: r.Native, CAFile: r.CAFile, AllowInsecureCredential: r.Plaintext}, nil
}

func isRemoteName(name string) bool {
	return personalName.MatchString(name) && !slices.Contains([]string{"add", "list", "show", "remove", "default", "help"}, name)
}

func checkNewRemote(r *config.PersonalRemotes, name string) error {
	if !isRemoteName(name) {
		return fmt.Errorf("invalid or reserved remote name %q (use lowercase letters, digits, '-' or '_', starting with a letter or digit)", name)
	}
	if _, exists := r.Remotes[name]; exists {
		return fmt.Errorf("remote %q already exists, inspect it with bd remote show %s", name, name)
	}
	return nil
}

type remoteView struct {
	Name string `json:"name"`
	config.NamedRemote
	Default bool `json:"default"`
}

func reportNames(r *config.PersonalRemotes, names []string, list bool) error {
	rows := make([]remoteView, 0, len(names))
	for _, name := range names {
		entry, ok := r.Remotes[name]
		if !ok {
			return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
		}
		if _, err := validateNamedEndpoint(entry); err != nil {
			return HandleErrorRespectJSON("remote %q: %v", name, err)
		}
		rows = append(rows, remoteView{name, entry, name == r.Default})
	}
	if jsonOutput {
		if list {
			return outputJSON(rows)
		}
		if len(rows) == 0 {
			return outputJSON(nil)
		}
		return outputJSON(rows[0])
	}
	for _, row := range rows {
		protocol := row.Protocol
		if protocol == "" {
			protocol = "auto"
		}
		marker := ""
		if row.Default {
			marker = " (default)"
		}
		fmt.Printf("%s\t%s\t%s%s\n", row.Name, row.URL, protocol, marker)
	}
	if !list && len(rows) == 0 {
		fmt.Println("No default remote")
	} else if list && len(rows) == 0 {
		fmt.Println("No saved remotes. Use 'bd remote add NAME URL' to register a service.")
	}
	return nil
}

func runRemoteManagement(cmd *cobra.Command, args []string) error {
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	var name string
	clearedDefault := false
	if len(args) > 0 {
		name = args[0]
	}
	switch cmd.Name() {
	case "list":
		names := make([]string, 0, len(r.Remotes))
		for k := range r.Remotes {
			names = append(names, k)
		}
		slices.Sort(names)
		return reportNames(r, names, true)
	case "show":
		return reportNames(r, args, false)
	case "add":
		if err := checkNewRemote(r, name); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		protocol, _ := cmd.Flags().GetString("protocol")
		entry := config.NamedRemote{URL: args[1], Protocol: protocol}
		kind, err := validateNamedEndpoint(entry)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		entry.Protocol = kind
		r.Remotes[name] = entry
		if makeDefault, _ := cmd.Flags().GetBool("default"); makeDefault {
			r.Default = name
		}
	case "remove":
		if _, ok := r.Remotes[name]; !ok {
			return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
		}
		if r.Default == name {
			force, _ := cmd.Flags().GetBool("force")
			if !force {
				return HandleErrorRespectJSON("remote %q is the default. To remove it and clear the default, run 'bd remote remove %s --force'.", name, name)
			}
			r.Default = ""
			clearedDefault = true
		}
		delete(r.Remotes, name)
	case "default":
		clear, _ := cmd.Flags().GetBool("clear")
		if clear && len(args) > 0 {
			return HandleErrorRespectJSON("choose either 'bd remote default NAME' to set the default or 'bd remote default --clear' to clear it")
		}
		if !clear && len(args) == 0 {
			if r.Default == "" {
				return reportNames(r, nil, false)
			}
			return reportNames(r, []string{r.Default}, false)
		}
		if !clear {
			if _, ok := r.Remotes[name]; !ok {
				return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
			}
		}
		r.Default = name
	}
	if err := r.Save(); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if cmd.Name() == "remove" {
		if jsonOutput {
			return outputJSON(map[string]any{"removed": name, "cleared_default": clearedDefault})
		}
		if clearedDefault {
			fmt.Printf("Removed remote %s and cleared the user default\n", name)
		} else {
			fmt.Println("Removed remote", name)
		}
		return nil
	}
	if name == "" {
		return reportNames(r, nil, false)
	}
	return reportNames(r, []string{name}, false)
}

func connectNamedRemote(cmd *cobra.Command, args []string) error {
	name, _ := cmd.Flags().GetString("name")
	makeDefault, _ := cmd.Flags().GetBool("default")
	if name == "" || len(args) != 1 || connectClear || connectForce {
		return HandleErrorRespectJSON("use bd connect URL --name NAME [--default] without --clear or --force")
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if err := checkNewRemote(r, name); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	protocol, _, err := connectProtocolChoice(cmd)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	ca := connectCAFile
	if ca != "" {
		ca, err = filepath.Abs(ca)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	r.Remotes[name] = config.NamedRemote{URL: args[0], Protocol: protocol, Plaintext: connectAllowPlaintext, CAFile: ca, Project: connectExpectProjectID}
	if makeDefault {
		r.Default = name
	}
	if _, err := resolveNamedRemote(r, name); err != nil {
		return err
	}
	return reportNames(r, []string{name}, false)
}

// An offline add defers the connect handshake to first use. Save the
// negotiated protocol and pin together only after a successful check.
func resolveNamedRemote(r *config.PersonalRemotes, name string) (httpclient.Target, error) {
	entry, ok := r.Remotes[name]
	if !ok {
		return httpclient.Target{}, HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
	}
	t, err := remoteEndpoint(entry)
	if err != nil {
		return t, HandleErrorRespectJSON("%v", err)
	}
	if entry.Verified {
		return t, nil
	}
	probe := remoteProbe{target: t}
	if err := probe.verify(entry.Protocol, entry.Protocol != "", ""); err != nil {
		return t, err
	}
	t = probe.target
	entry.Protocol = string(probe.report.protocol)
	entry.Native = t.V0NotOffered
	entry.Project = t.ExpectProjectID
	entry.Verified = true
	r.Remotes[name] = entry
	if err := r.Save(); err != nil {
		return t, HandleErrorRespectJSON("%v", err)
	}
	return t, nil
}

// These flags belong to bd. A projected parameter cannot appropriate
// one of these names or turn a client setting into a service argument.
var serviceGlobals = []string{
	"actor", "directory", "help", "json", "no-color", "quiet", "readonly",
	"remote", "verbose", "version", "output-mode",
}

func installServiceGlobals(tree, client *cobra.Command, name string) {
	for _, key := range serviceGlobals {
		if key == "help" || tree.PersistentFlags().Lookup(key) != nil {
			continue
		}
		if f := client.Flag(key); f != nil {
			copyFlag := *f
			tree.PersistentFlags().AddFlag(&copyFlag)
		}
	}
	tree.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if v, _ := cmd.Flags().GetBool("version"); v {
			fmt.Fprintf(cmd.OutOrStdout(), "bd version %s (%s)\n", Version, Build)
			return &exitError{Code: 0}
		}
		if f := cmd.Flag("remote"); f != nil && f.Changed && f.Value.String() != name {
			return fmt.Errorf("conflicting remotes %q and %q", name, f.Value.String())
		}
		applyNoColorFlag()
		debug.SetVerbose(verboseFlag)
		debug.SetQuiet(quietFlag)
		if changeDir != "" {
			return applyChangeDirSelection()
		}
		return nil
	}
}

func runRemoteProjection(cmd *cobra.Command, args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		return cmd.Help()
	}
	name := args[0]
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	t, err := resolveNamedRemote(r, name)
	if err != nil {
		return err
	}
	if t.Protocol != string(wire.ProtocolBDP) {
		return HandleErrorRespectJSON("remote %q uses v0, projection requires a BDP endpoint", name)
	}
	tree, err := liveOperationTreeFor(t, false, true)
	if err != nil {
		return HandleErrorRespectJSON("remote %q: %v", name, err)
	}
	installServiceGlobals(tree, cmd.Root(), name)
	tree.Use = name
	tree.Annotations[cobra.CommandDisplayNameAnnotation] = "bd remote " + name
	tree.SetOut(cmd.OutOrStdout())
	tree.SetErr(cmd.ErrOrStderr())
	tree.SetArgs(args[1:])
	err = tree.Execute()
	if err != nil && !isReportedExit(err) {
		return HandleErrorRespectJSON("bd remote %s: %v\nRun 'bd remote %s --help' to see available commands.", name, err, name)
	}
	return err
}

// Existing commands consume a workspace. Select an existing one or make
// a temporary attachment, restoring the caller's environment on exit.
var remoteCleanup func()

func clearRemoteSelection() {
	if remoteCleanup != nil {
		remoteCleanup()
		remoteCleanup = nil
	}
}

// Explicit local selectors take precedence over both BD_REMOTE and the
// personal fallback. Help must use the same rule without probing a service.
func hasLocalSelector(cmd *cobra.Command) bool {
	flags := cmd.Root().PersistentFlags()
	return flags.Changed("db") || flags.Changed("database") || flags.Changed("global") || changeDir != "" || cmd.Flags().Changed("scope")
}

func hasWorkspaceSelection() bool {
	return os.Getenv("BEADS_DIR") != "" || os.Getenv("BEADS_DB") != "" || os.Getenv("BD_DB") != "" || beads.FindBeadsDir() != ""
}

func selectPersonalRemote(cmd *cobra.Command) error {
	flags := cmd.Root().PersistentFlags()
	explicit := flags.Changed("remote")
	path := commandRegistryPath(cmd)
	row, ok := bdpClassOf(path)
	if !ok || row.Class == bdpClassClient || row.Class == bdpClassBackend || row.Class == bdpClassIntegration || row.Class == bdpClassOps || path == "connect" || bdpAnswers(path) {
		if explicit {
			return HandleErrorRespectJSON("-R does not apply to bd %s", path)
		}
		return nil
	}
	if hasLocalSelector(cmd) {
		if explicit {
			return HandleErrorRespectJSON("choose one of -R, -C, --db, --database, --global or --scope")
		}
		return nil
	}
	// A checkout's .beads/.env must never select a personal destination.
	envName := config.PrivateGetenv("BD_REMOTE")
	if !explicit && envName == "" && hasWorkspaceSelection() {
		return nil
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	name := r.Default
	if explicit {
		name, _ = flags.GetString("remote")
	} else if envName != "" {
		name = envName
		if _, ok := r.Remotes[name]; !ok {
			return HandleErrorRespectJSON("BD_REMOTE selects unknown remote %q, run bd remote list or unset BD_REMOTE", name)
		}
	} else if name == "" {
		return nil
	}
	entry, ok := r.Remotes[name]
	if !ok {
		return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
	}
	direct, err := directEndpoint(entry)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	var restore []func()
	var temp string
	remoteCleanup = func() {
		for _, f := range restore {
			f()
		}
		if temp != "" {
			_ = os.RemoveAll(temp)
		}
	}
	env := map[string]string{"BEADS_DB": "", "BD_DB": ""}
	if direct != nil {
		// An inherited database override can silently open a different store
		// even when BEADS_DIR points at the requested workspace.
		for _, key := range []string{"BEADS_DOLT_SERVER_HOST", "BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_PORT",
			"BEADS_DOLT_SERVER_DATABASE", "BEADS_DOLT_SERVER_SOCKET", "BEADS_DOLT_SERVER_MODE",
			"BEADS_DOLT_DATA_DIR", "BEADS_DOLT_SHARED_SERVER"} {
			env[key] = ""
		}
	}
	var workspace string
	if direct != nil && direct.Scheme == "workspace" {
		workspace, err = directWorkspace(direct)
		if err != nil {
			return HandleErrorRespectJSON("remote %q: %v", name, err)
		}
	} else {
		temp, err = os.MkdirTemp("", "bd-remote-")
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		workspace = filepath.Join(temp, ".beads")
		if err := os.Mkdir(workspace, 0700); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if direct != nil {
			err = prepareDirectSQL(workspace, direct, env)
		} else {
			t, resolveErr := resolveNamedRemote(r, name)
			if resolveErr != nil {
				return resolveErr
			}
			err = bdhttp.Attach(workspace, t)
		}
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	env["BEADS_DIR"] = workspace
	for key, value := range env {
		prev, present := os.LookupEnv(key)
		restore = append(restore, func() {
			if present {
				_ = os.Setenv(key, prev)
			} else {
				_ = os.Unsetenv(key)
			}
		})
		if value != "" {
			err = os.Setenv(key, value)
		} else {
			err = os.Unsetenv(key)
		}
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	return nil
}

// splitScopedRef is only for reference operands. Never interpret ordinary
// strings, filesystem paths or an explicit show --id as remote selectors.
func splitScopedRef(value string) (string, wire.Ref, error) {
	name, id, ok := strings.Cut(strings.TrimPrefix(value, "//"), "/")
	if !ok || !isRemoteName(name) || id == "" || strings.HasPrefix(id, "/") || strings.HasPrefix(strings.TrimSpace(id), "{") || strings.HasPrefix(strings.TrimSpace(id), "[") {
		return "", wire.Ref{}, fmt.Errorf("expected //NAME/ID or //NAME/ID@REV, got %q", value)
	}
	ref, err := wire.ParseRef(id)
	return name, ref, err
}

// As data a qualified ref travels with the endpoint URI. The receiving
// service has no access to the caller's personal names.
func portableRemoteRef(value string) (any, error) {
	name, ref, err := splitScopedRef(value)
	if err != nil {
		return nil, err
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return nil, err
	}
	entry, ok := r.Remotes[name]
	if !ok {
		return nil, fmt.Errorf("unknown remote %q, run bd remote list", name)
	}
	if _, err := remoteEndpoint(entry); err != nil {
		return nil, err
	}
	return struct {
		wire.Ref
		Scope string `json:"scope"`
	}{ref, entry.URL}, nil
}

// projectionFlagSize recognizes only flags that the live tree consumes.
func projectionFlagSize(args []string) int {
	if len(args) == 0 {
		return 0
	}
	switch args[0] {
	case "--json", "--readonly", "--no-color", "--quiet", "-q", "--verbose", "-v":
		return 1
	case "--output-mode", "--actor", "--directory", "-C":
		if len(args) > 1 {
			return 2
		}
	}
	if strings.HasPrefix(args[0], "--output-mode=") || strings.HasPrefix(args[0], "--actor=") || strings.HasPrefix(args[0], "--directory=") || strings.HasPrefix(args[0], "-C") && len(args[0]) > 2 {
		return 1
	}
	return 0
}

// Cobra renders inherited flags from the root. Limit the change to one
// help render, leaving registration and subsequent local help untouched.
func restrictServiceHelp(cmd *cobra.Command) (restore func(), bdp bool) {
	path := commandRegistryPath(cmd)
	management := path == "remote" || strings.HasPrefix(path, "remote ")
	service := path == "bdp" || strings.HasPrefix(path, "bdp ")
	if !management && !service {
		if row, ok := bdpClassOf(path); path != "" && (!ok || row.Class == bdpClassClient || row.Class == bdpClassBackend || row.Class == bdpClassIntegration) {
			return func() {}, false
		}
		if name := config.PrivateGetenv("BD_REMOTE"); name != "" && !hasLocalSelector(cmd) {
			if r, err := config.LoadPersonalRemotes(); err == nil {
				service = r.Remotes[name].Protocol == string(wire.ProtocolBDP)
			}
		} else if _, ok := packageTarget(); ok {
			service = true
		} else if !hasLocalSelector(cmd) && !hasWorkspaceSelection() {
			if r, err := config.LoadPersonalRemotes(); err == nil && r.Default != "" {
				service = r.Remotes[r.Default].Protocol == string(wire.ProtocolBDP)
			}
		}
	}
	if !management && !service {
		return func() {}, false
	}
	var hidden []*pflag.Flag
	cmd.Root().PersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "json" || (!management && slices.Contains(serviceGlobals, f.Name)) {
			return
		}
		f.Hidden = true
		hidden = append(hidden, f)
	})
	return func() {
		for _, f := range hidden {
			f.Hidden = false
		}
	}, service
}

// A leading selector must dispatch before Cobra resolves command names or
// short-circuits --help. Keep local --remote options (e.g. sync) local.
func remoteInvocation(argv []string) ([][]string, error) {
	original := [][]string{argv}
	// Forward global output and safety flags to the projected command.
	var flags []string
	for size := projectionFlagSize(argv); size > 0; size = projectionFlagSize(argv) {
		flags = append(flags, argv[:size]...)
		argv = argv[size:]
	}
	if len(argv) == 0 {
		return original, nil
	}
	// Built-in BDP commands register output-mode locally. Let their own
	// parser validate its value even when it precedes the command.
	if slices.ContainsFunc(flags, func(s string) bool { return s == "--output-mode" || strings.HasPrefix(s, "--output-mode=") }) && !strings.HasPrefix(argv[0], "-") && argv[0] != "remote" {
		original = [][]string{append(append([]string{argv[0]}, slices.Clone(flags)...), argv[1:]...)}
	}
	var name string
	args := argv
	switch {
	case argv[0] == "-R" || argv[0] == "--remote":
		if len(argv) < 2 || strings.HasPrefix(argv[1], "-") {
			return nil, fmt.Errorf("%s requires a remote name. Run 'bd remote list' to see saved names, then try 'bd -R NAME --help'.", argv[0])
		}
		name, args = argv[1], argv[2:]
	case strings.HasPrefix(argv[0], "--remote="):
		name, args = strings.TrimPrefix(argv[0], "--remote="), argv[1:]
	case strings.HasPrefix(argv[0], "-R"):
		name, args = strings.TrimPrefix(argv[0][2:], "="), argv[1:]
	case argv[0] == "remote" && len(argv) > 1 && isRemoteName(argv[1]):
		name, args = argv[1], argv[2:]
	case argv[0] == "show":
	default:
		return original, nil
	}
	if argv[0] != "show" && !isRemoteName(name) {
		return nil, fmt.Errorf("invalid or reserved remote name %q", name)
	}
	for size := projectionFlagSize(args); size > 0; size = projectionFlagSize(args) {
		flags = append(flags, args[:size]...)
		args = args[size:]
	}
	if name != "" && len(args) == 1 && (args[0] == "-V" || args[0] == "--version") {
		return [][]string{{"--version"}}, nil
	}
	if len(args) > 0 && args[0] == "show" {
		if calls, err := scopedShow(name, append(slices.Clone(args[1:]), flags...)); calls != nil || err != nil {
			return calls, err
		}
	}
	if name != "" && argv[0] == "remote" {
		r, err := config.LoadPersonalRemotes()
		if err != nil {
			return nil, err
		}
		if u, err := directEndpoint(r.Remotes[name]); err != nil {
			return nil, err
		} else if u != nil {
			if len(args) == 0 {
				args = []string{"--help"}
			}
			return [][]string{append(append([]string{"-R", name}, flags...), args...)}, nil
		}
	}
	if name == "" || (argv[0] == "remote" && len(flags) == 0) {
		return original, nil
	}
	if argv[0] != "remote" {
		bdp, err := usesProjection(name)
		if err != nil {
			return nil, err
		}
		if !bdp {
			return original, nil
		}
	}
	call := append([]string{"remote", name}, flags...)
	return [][]string{append(call, args...)}, nil
}

func usesProjection(name string) (bool, error) {
	if err := checkBlockedEnvVars(); err != nil {
		return false, err
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return false, err
	}
	if u, err := directEndpoint(r.Remotes[name]); u != nil || err != nil {
		return false, err
	}
	target, err := resolveNamedRemote(r, name)
	if err != nil {
		return false, err
	}
	return target.Protocol == string(wire.ProtocolBDP), nil
}

// Dispatch qualified reads separately in operand order. A bare operand
// retains its own implicit workspace or the original explicit selection.
func scopedShow(selected string, args []string) ([][]string, error) {
	if !slices.ContainsFunc(args, func(s string) bool { return strings.HasPrefix(s, "//") }) {
		return nil, nil
	}
	var flags, ids []string
	for len(args) > 0 {
		if size := projectionFlagSize(args); size > 0 {
			flags = append(flags, args[:size]...)
			args = args[size:]
			continue
		}
		s := args[0]
		args = args[1:]
		switch s {
		case "--help", "-h":
			return nil, nil
		default:
			if strings.HasPrefix(s, "-") {
				if s == "--id" || strings.HasPrefix(s, "--id=") {
					return nil, nil
				}
				return nil, fmt.Errorf("unsupported option %q with //NAME/ID", s)
			}
			ids = append(ids, s)
		}
	}
	var calls [][]string
	for _, id := range ids {
		name := selected
		if strings.HasPrefix(id, "//") {
			n, ref, err := splitScopedRef(id)
			if err != nil {
				return nil, err
			}
			name, id = n, ref.String()
		}
		if strings.HasPrefix(id, "-") {
			return nil, fmt.Errorf("invalid scoped ID %q", id)
		}
		call := []string{"show", id}
		if name != "" {
			if !isRemoteName(name) {
				return nil, fmt.Errorf("invalid or reserved remote name %q", name)
			}
			bdp, err := usesProjection(name)
			if err != nil {
				return nil, err
			}
			selector := "remote"
			if !bdp {
				ref, err := wire.ParseRef(id)
				if err != nil {
					return nil, err
				}
				if ref.Pinned() {
					return nil, fmt.Errorf("remote %q cannot read a pinned BDP revision", name)
				}
				selector = "-R"
				call[1] = ref.ID
			}
			call = append([]string{selector, name}, call...)
		}
		calls = append(calls, append(call, flags...))
	}
	return calls, nil
}

// Native show wraps even one issue in an array. Projected commands own
// their result shape, including any array returned by the service.
func scopedResult(data []byte, projected bool) (json.RawMessage, error) {
	data = bytes.TrimSpace(data)
	if !json.Valid(data) {
		return nil, fmt.Errorf("invalid JSON from scoped show")
	}
	if !projected && data[0] == '[' {
		var issues []json.RawMessage
		if err := json.Unmarshal(data, &issues); err != nil || len(issues) != 1 {
			return nil, fmt.Errorf("expected one issue from scoped show")
		}
		return issues[0], nil
	}
	return data, nil
}

// Only the parent formats the combined JSON. Native show accepts --json
// across local, HTTP and BDP stores.
func nativeScopedJSON(argv []string) []string {
	start := 2
	if argv[0] == "-R" {
		start = 4
	}
	out := slices.Clone(argv[:start])
	for args := argv[start:]; len(args) > 0; {
		n := max(1, projectionFlagSize(args))
		if args[0] != "--json" && args[0] != "--output-mode" && !strings.HasPrefix(args[0], "--output-mode=") {
			out = append(out, args[:n]...)
		}
		args = args[n:]
	}
	return append(out, "--json")
}

// Each read gets a fresh Cobra tree and workspace lifecycle. Reusing the
// process would carry flags and the previous command's store into the next.
func runScopedReads(calls [][]string) error {
	exe, err := os.Executable()
	if err != nil {
		return HandleError("%v", err)
	}
	var results []json.RawMessage
	jsonMode := slices.Contains(calls[0], "--json")
	mode := ""
	for i, arg := range calls[0] {
		if arg == "--output-mode" && i+1 < len(calls[0]) {
			mode = calls[0][i+1]
		}
		if value, ok := strings.CutPrefix(arg, "--output-mode="); ok {
			mode = value
		}
	}
	jsonMode = jsonMode || mode == "json" || mode == "raw"
	for _, argv := range calls {
		projected := argv[0] == "remote"
		if !projected && (mode == "json" || mode == "raw") {
			argv = nativeScopedJSON(argv)
		}
		// scopedShow builds only show ID with a validated optional selector,
		// and rejects option-like IDs. No shell interprets argv.
		child := exec.CommandContext(context.Background(), exe, argv...) //nolint:gosec // G702: re-exec this binary with validated show operands
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		var buf bytes.Buffer
		if jsonMode {
			child.Stdout = &buf
		}
		if err := child.Run(); err != nil {
			if buf.Len() > 0 {
				fmt.Fprint(os.Stdout, buf.String())
			}
			return err
		}
		if jsonMode {
			result, err := scopedResult(buf.Bytes(), projected)
			if err != nil {
				return HandleError("%v", err)
			}
			results = append(results, result)
		}
	}
	if len(results) > 0 {
		enc := json.NewEncoder(os.Stdout)
		if mode == "json" {
			enc.SetIndent("", "  ")
		}
		return enc.Encode(results)
	}
	return nil
}
