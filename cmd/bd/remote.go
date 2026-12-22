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

var personalName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$")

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
		{"default [NAME]", "Inspect, select or clear a user or directory default", 0, 1},
	} {
		c := &cobra.Command{Use: op.use, Short: op.short, Args: remoteArgs(op.min, op.max), SilenceUsage: true, SilenceErrors: true, RunE: runRemoteManagement}
		switch c.Name() {
		case "add":
			c.Flags().String("protocol", "", "Force v0 or bdp instead of detecting on first use")
			c.Flags().String("default", "", "Make this the default for user or directory")
		case "remove":
			c.Flags().Bool("force", false, "Clear all user and directory defaults naming this remote")
		case "default":
			c.Flags().String("for", "user", "Default to manage (user or directory)")
			c.Flags().Bool("clear", false, "Clear the selected default")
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
	if _, err := loginScope(u); err != nil {
		return httpclient.Target{}, err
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
		return fmt.Errorf("invalid or reserved remote name %q (use letters, digits, '-' or '_', starting with a letter or digit)", name)
	}
	if _, exists := r.Remotes[name]; exists {
		return fmt.Errorf("remote %q already exists, inspect it with bd remote show %s", name, name)
	}
	return nil
}

// Keep the public projection separate from configuration and account handles.
type remoteView struct {
	Name             string `json:"name"`
	URI              string `json:"uri"`
	Protocol         string `json:"protocol,omitempty"`
	Project          string `json:"projectId,omitempty"`
	Provider         string `json:"provider,omitempty"`
	Default          bool   `json:"userDefault"`
	DirectoryDefault bool   `json:"directoryDefault"`
}

type remoteRemoval struct {
	Name        string   `json:"name"`
	UserDefault bool     `json:"userDefault"`
	Directories []string `json:"directories"`
}

func reportDefault(r *config.PersonalRemotes, placement, name string) error {
	if jsonOutput {
		out := map[string]string{"placement": placement}
		if name != "" {
			out["name"] = name
		}
		return outputJSON(out)
	}
	if name == "" {
		return reportNames(r, nil, false)
	}
	return reportNames(r, []string{name}, false)
}

func reportNames(r *config.PersonalRemotes, names []string, list bool) error {
	var directoryName string
	if len(r.Directories) > 0 {
		dir, err := remoteDirectory()
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		directoryName = r.Directories[dir]
	}
	rows := make([]remoteView, 0, len(names))
	for _, name := range names {
		entry, ok := r.Remotes[name]
		if !ok {
			return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
		}
		if _, err := validateNamedEndpoint(entry); err != nil {
			return HandleErrorRespectJSON("remote %q: %v", name, err)
		}
		provider := ""
		if entry.Account != "" {
			provider = "bearer"
		}
		rows = append(rows, remoteView{Name: name, URI: entry.URL, Protocol: entry.Protocol, Project: entry.Project, Provider: provider, Default: name == r.Default, DirectoryDefault: name == directoryName})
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
			marker = " (user default)"
		}
		if row.DirectoryDefault {
			marker += " (directory default)"
		}
		fmt.Printf("%s\t%s\t%s%s\n", row.Name, row.URI, protocol, marker)
		if !list && row.Provider != "" {
			fmt.Printf("Provider: %s\n", row.Provider)
		}
		if !list && row.Project != "" {
			fmt.Printf("Project: %s\n", row.Project)
		}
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
	removed := remoteRemoval{Directories: []string{}}
	var placement, directory string
	if cmd.Name() == "default" || cmd.Flags().Changed("default") {
		flag := "for"
		if cmd.Name() == "add" {
			flag = "default"
		}
		placement, _ = cmd.Flags().GetString(flag)
		switch placement {
		case "directory":
			directory, err = remoteDirectory()
			if err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
		case "user":
		default:
			return HandleErrorRespectJSON("choose user or directory for the default")
		}
	}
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

	case "remove":
		if _, ok := r.Remotes[name]; !ok {
			return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
		}
		// Removing a registration never mutates shared credentials.
		removed.Name, removed.UserDefault = name, r.Default == name
		for path, n := range r.Directories {
			if n == name {
				removed.Directories = append(removed.Directories, path)
			}
		}
		slices.Sort(removed.Directories)
		force, _ := cmd.Flags().GetBool("force")
		if !force && (removed.UserDefault || len(removed.Directories) > 0) {
			return HandleErrorRespectJSON("remote %q is a default (user=%t, directories=%q). Run 'bd remote remove %s --force' to clear these references.", name, removed.UserDefault, removed.Directories, name)
		}
		if removed.UserDefault {
			r.Default = ""
		}
		for _, path := range removed.Directories {
			delete(r.Directories, path)
		}
		delete(r.Remotes, name)
	case "default":
		clear, _ := cmd.Flags().GetBool("clear")
		if clear && len(args) > 0 {
			return HandleErrorRespectJSON("choose either 'bd remote default NAME' to set the default or 'bd remote default --clear' to clear it")
		}
		if !clear && len(args) == 0 {
			current := r.Default
			if directory != "" {
				current = r.Directories[directory]
			}
			return reportDefault(r, placement, current)
		}
		if !clear {
			if _, ok := r.Remotes[name]; !ok {
				return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
			}
		}
	}
	switch placement {
	case "user":
		r.Default = name
	case "directory":
		if _, err := os.Lstat(httpclient.TargetPath(filepath.Join(directory, ".beads"))); err == nil {
			return HandleErrorRespectJSON("this directory has an unnamed connection, run 'bd connect --clear' first")
		} else if !os.IsNotExist(err) {
			return HandleErrorRespectJSON("%v", err)
		}
		if name == "" {
			delete(r.Directories, directory)
		} else {
			r.Directories[directory] = name
		}
	}
	if err := r.Save(); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if cmd.Name() == "remove" {
		if jsonOutput {
			return outputJSON(removed)
		}
		if removed.UserDefault || len(removed.Directories) > 0 {
			fmt.Printf("Removed remote %s and cleared its defaults\n", name)
		} else {
			fmt.Println("Removed remote", name)
		}
		return nil
	}
	if cmd.Name() == "default" {
		return reportDefault(r, placement, name)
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

func remoteDirectory() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

// ambientRemote returns an empty name for ordinary workspace discovery.
// Never inherit a parent directory choice across a nested workspace or repository.
func ambientRemote(r *config.PersonalRemotes) (string, error) {
	if name := config.PrivateGetenv("BD_REMOTE"); name != "" {
		if _, ok := r.Remotes[name]; !ok {
			return "", fmt.Errorf("BD_REMOTE selects unknown remote %q, run bd remote list or unset BD_REMOTE", name)
		}
		return name, nil
	}
	if os.Getenv("BEADS_DIR") != "" || os.Getenv("BEADS_DB") != "" || os.Getenv("BD_DB") != "" {
		return "", nil
	}
	if len(r.Directories) > 0 {
		dir, err := remoteDirectory()
		if err != nil {
			return "", err
		}
		for {
			if name, ok := r.Directories[dir]; ok {
				if !isRemoteName(name) {
					return "", fmt.Errorf("invalid directory default at %s", dir)
				}
				return name, nil
			}
			stop := false
			for _, marker := range []string{".beads", ".git"} {
				if _, err := os.Lstat(filepath.Join(dir, marker)); err == nil {
					stop = true
					break
				} else if !os.IsNotExist(err) {
					return "", err
				}
			}
			parent := filepath.Dir(dir)
			if stop || parent == dir {
				break
			}
			dir = parent
		}
	}
	if beads.FindBeadsDir() != "" {
		return "", nil
	}
	return r.Default, nil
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
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	name, _ := flags.GetString("remote")
	if !explicit {
		name, err = ambientRemote(r)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if name == "" {
			return nil
		}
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
