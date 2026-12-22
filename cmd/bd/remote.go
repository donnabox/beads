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
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

var personalName = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,62}$")

func init() {
	rootCmd.PersistentFlags().StringP("remote", "R", "", "Use a named service for this command")
	rootCmd.AddCommand(newRemoteCommand())
	httpclient.RegisterPersonalBearer(personalBearer)
	cobra.OnFinalize(clearRemoteSelection)
}

func newRemoteCommand() *cobra.Command {
	root := &cobra.Command{
		Use: "remote", GroupID: "setup", Short: "Manage personal HTTP and BDP services", Annotations: map[string]string{skipStoreAnnotation: "1"},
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
	addRemoteAuthCommands(root)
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
				hint = "To show a resource, use 'bd -R NAME show ID' or 'bd -R NAME bdp get ID'."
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
	return personalName.MatchString(name) && !slices.Contains([]string{"add", "list", "show", "remove", "default", "help", "login", "logout", "whoami", "providers"}, name)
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
		if entry := r.Remotes[name]; entry.Account != "" {
			file, err := loginFile()
			if err != nil {
				return err
			}
			book, err := loadLoginBook(file)
			if err != nil {
				return err
			}
			for _, row := range book.Scopes {
				if _, ok := row.Accounts[entry.Account]; ok {
					return HandleErrorRespectJSON("remote %q has a saved login. Run 'bd remote logout %s' before removing it", name, name)
				}
			}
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

func resolveNamedRemote(r *config.PersonalRemotes, name string) (httpclient.Target, error) {
	entry, ok := r.Remotes[name]
	if !ok {
		return httpclient.Target{}, HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
	}
	t, err := remoteEndpoint(entry)
	if err != nil {
		return t, HandleErrorRespectJSON("%v", err)
	}
	selectedLogin.Store(nil)
	if entry.Account != "" {
		scope, err := loginScope(t.BaseURL)
		if err != nil {
			return t, err
		}
		selectedLogin.Store(&loginSelection{scope: scope, account: entry.Account})
	}
	if entry.Verified {
		return t, nil
	}
	probe := remoteProbe{target: t}
	if err := probe.verify(entry.Protocol, entry.Protocol != "", ""); err != nil {
		return t, HandleErrorRespectJSON("%v", err)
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

var remoteCleanup func()

func clearRemoteSelection() {
	selectedLogin.Store(nil)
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
	switch path {
	case "list", "show", "ready", "create", "update", "close", "context", "bdp get", "bdp list", "bdp call", "bdp create", "bdp put", "bdp update", "bdp delete", "bdp revisions":
	default:
		if explicit {
			return HandleErrorRespectJSON("-R does not apply to bd %s", path)
		}
		return nil
	}
	if hasLocalSelector(cmd) {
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
	temp, err = os.MkdirTemp("", "bd-remote-")
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	workspace := filepath.Join(temp, ".beads")
	if err := os.Mkdir(workspace, 0700); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	t, resolveErr := resolveNamedRemote(r, name)
	if resolveErr != nil {
		return resolveErr
	}
	if err = bdhttp.Attach(workspace, t); err != nil {
		return err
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

func validateNamedEndpoint(e config.NamedRemote) (string, error) {
	_, err := remoteEndpoint(e)
	return e.Protocol, err
}

func requiresPlaintextConsent(u *url.URL) bool {
	return u.Scheme == "http" && !configfile.IsLocalHostString(u.Hostname())
}
