package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	bdhttp "github.com/steveyegge/beads/backend/http"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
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
		args       cobra.PositionalArgs
	}{
		{"add NAME URL", "Register a personal service without contacting it", cobra.ExactArgs(2)},
		{"list", "List personal services", cobra.NoArgs},
		{"show NAME", "Inspect a personal service", cobra.ExactArgs(1)},
		{"remove NAME", "Forget a personal service", cobra.ExactArgs(1)},
		{"default [NAME]", "Show or set the fallback outside Beads workspaces", cobra.MaximumNArgs(1)},
	} {
		c := &cobra.Command{Use: op.use, Short: op.short, Args: op.args, SilenceUsage: true, SilenceErrors: true, RunE: runRemoteManagement}
		switch c.Name() {
		case "add":
			c.Flags().String("protocol", "", "Force v0 or bdp instead of detecting on first use")
		case "default":
			c.Flags().Bool("clear", false, "Clear the user default")
		}
		root.AddCommand(c)
	}
	return root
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

func checkNewRemote(r *config.PersonalRemotes, name string) error {
	if !personalName.MatchString(name) || slices.Contains([]string{"add", "list", "show", "remove", "default", "help"}, name) {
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
		if _, err := remoteEndpoint(entry); err != nil {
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
	}
	return nil
}

func runRemoteManagement(cmd *cobra.Command, args []string) error {
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	var name string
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
		if _, err := remoteEndpoint(entry); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		r.Remotes[name] = entry
	case "remove":
		if _, ok := r.Remotes[name]; !ok {
			return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
		}
		if r.Default == name {
			return HandleErrorRespectJSON("remote %q is the default, run bd remote default --clear first", name)
		}
		delete(r.Remotes, name)
	case "default":
		clear, _ := cmd.Flags().GetBool("clear")
		if clear && len(args) > 0 {
			return HandleErrorRespectJSON("--clear takes no name")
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
			return outputJSON(map[string]string{"removed": name})
		}
		fmt.Println("Removed remote", name)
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
	tree, err := liveOperationTreeFor(t, false)
	if err != nil {
		return HandleErrorRespectJSON("remote %q: %v", name, err)
	}
	tree.Use = name
	tree.Annotations[cobra.CommandDisplayNameAnnotation] = "bd remote " + name
	tree.SetOut(cmd.OutOrStdout())
	tree.SetErr(cmd.ErrOrStderr())
	tree.SetArgs(args[1:])
	err = tree.Execute()
	if err != nil && !isReportedExit(err) {
		return HandleErrorRespectJSON("%v", err)
	}
	return err
}

// Existing commands consume an HTTP workspace. Give them an isolated
// attachment for this invocation only, including commands that read a
// sidecar directly. Never rewrite the caller's selected database.
var remoteCleanup func()

func clearRemoteSelection() {
	if remoteCleanup != nil {
		remoteCleanup()
		remoteCleanup = nil
	}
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
	if flags.Changed("db") || flags.Changed("database") || flags.Changed("global") || changeDir != "" || cmd.Flags().Changed("scope") {
		if explicit {
			return HandleErrorRespectJSON("choose one of -R, -C, --db, --database, --global or --scope")
		}
		return nil
	}
	if !explicit && (os.Getenv("BEADS_DIR") != "" || os.Getenv("BEADS_DB") != "" || os.Getenv("BD_DB") != "" || beads.FindBeadsDir() != "") {
		return nil
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	name := r.Default
	if explicit {
		name, _ = flags.GetString("remote")
	} else if name == "" {
		return nil
	}
	t, err := resolveNamedRemote(r, name)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "bd-remote-")
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	var restore []func()
	remoteCleanup = func() {
		for _, f := range restore {
			f()
		}
		_ = os.RemoveAll(dir)
	}
	workspace := filepath.Join(dir, ".beads")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if err := bdhttp.Attach(workspace, t); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	for _, key := range []string{"BEADS_DB", "BD_DB", "BEADS_DIR"} {
		prev, present := os.LookupEnv(key)
		restore = append(restore, func() {
			if present {
				_ = os.Setenv(key, prev)
			} else {
				_ = os.Unsetenv(key)
			}
		})
		if key == "BEADS_DIR" {
			err = os.Setenv(key, workspace)
		} else {
			err = os.Unsetenv(key)
		}
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	return nil
}
