package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"
	"golang.org/x/term"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/lockfile"
)

// The resource address never includes an identity. Only the user selects
// the account. The keyring address is independent of the remote's name.
type remoteAccount struct {
	Env string `json:"token_env,omitempty"`
}
type remoteLogins struct {
	Default  string                   `json:"default,omitempty"`
	Accounts map[string]remoteAccount `json:"accounts"`
}
type loginBook struct {
	Version int                      `json:"version"`
	Scopes  map[string]*remoteLogins `json:"scopes"`
}
type loginSelection struct {
	scope, account string
	candidate      string // only for the duration of a login handshake
}

var selectedLogin atomic.Pointer[loginSelection]
var accountLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9@._+-]{0,126}$`)
var tokenVariable = regexp.MustCompile(`^BD_TOKEN_[A-Z0-9_]+$`)

func loginScope(u *url.URL) (string, error) {
	if u == nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery || u.RawPath != "" || strings.ContainsAny(u.Path, "\\%") || strings.Contains(u.Path, "//") {
		return "", fmt.Errorf("login requires an HTTP(S) base URL without credentials, query or ambiguous path")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return "", fmt.Errorf("login URL must not contain dot segments")
		}
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return (&url.URL{Scheme: u.Scheme, Host: net.JoinHostPort(host, port), Path: strings.TrimSuffix(u.Path, "/")}).String(), nil
}

func loginFile() (string, error) {
	file, err := config.UserConfigYamlPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(file), "auth.json"), nil
}

func loadLoginBook(file string) (loginBook, error) {
	b := loginBook{Version: 1, Scopes: map[string]*remoteLogins{}}
	data, err := os.ReadFile(file) // #nosec G304 -- fixed auth.json under the personal config directory
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	var saved loginBook
	if json.Unmarshal(data, &saved) != nil || saved.Version != 1 || saved.Scopes == nil {
		return b, fmt.Errorf("invalid bd auth.json, restore the user authentication file")
	}
	for _, row := range saved.Scopes {
		if row == nil || row.Accounts == nil {
			return b, fmt.Errorf("invalid bd auth.json account list")
		}
	}
	return saved, nil
}

func (b loginBook) save(file string) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(file, append(data, '\n'), 0600)
}

func keyringService(scope string) string {
	return fmt.Sprintf("bd.http.%x", sha256.Sum256([]byte(scope)))
}
func checkBearer(s string) error {
	if s == "" || len(s) > 65536 || strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return fmt.Errorf("expected one non-empty bearer token without whitespace")
	}
	return nil
}

func (a remoteAccount) token(scope, name string) (string, error) {
	if !accountLabel.MatchString(name) {
		return "", fmt.Errorf("invalid account label")
	}
	var token string
	if a.Env != "" {
		if !tokenVariable.MatchString(a.Env) {
			return "", fmt.Errorf("expected a token variable named BD_TOKEN_ followed by uppercase letters, digits or underscores")
		}
		token = config.PrivateGetenv(a.Env)
		if token == "" {
			return "", fmt.Errorf("account %q requires %s in the caller's environment", name, a.Env)
		}
	} else {
		var err error
		token, err = keyring.Get(keyringService(scope), name)
		if err != nil {
			return "", fmt.Errorf("cannot read account %q from the OS keyring, unlock it or run bd remote login again", name)
		}
	}
	if err := checkBearer(token); err != nil {
		return "", err
	}
	return token, nil
}

// Snapshot the identity when constructing a provider. A refresh must never
// switch accounts or fall through to a legacy host-wide token.
func personalBearer(base *url.URL) func() (string, error) {
	fail := func(err error) func() (string, error) { return func() (string, error) { return "", err } }
	file, err := loginFile()
	if err != nil {
		return fail(err)
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return fail(err)
	}
	sel := selectedLogin.Load()
	if len(book.Scopes) == 0 && sel == nil {
		return nil
	}
	scope, err := loginScope(base)
	if err != nil {
		return fail(err)
	}
	logins := book.Scopes[scope]
	name := ""
	if sel != nil {
		if sel.scope != scope {
			return fail(fmt.Errorf("selected login does not match this service URL"))
		}
		if sel.candidate != "" {
			return func() (string, error) { return sel.candidate, nil }
		}
		name = sel.account
	}
	if name == "" && logins != nil {
		name = logins.Default
	}
	if name == "" {
		return nil
	}
	if logins != nil {
		if account, ok := logins.Accounts[name]; ok {
			return func() (string, error) { return account.token(scope, name) }
		}
	}
	return fail(fmt.Errorf("no login for account %q at this endpoint, run bd remote login again", name))
}

// Probe before changing the saved selection. Remote error bodies and
// headers may contain the submitted secret, so report only local guidance.
func verifyLogin(target httpclient.Target, scope, token string) error {
	prior := selectedLogin.Swap(&loginSelection{scope: scope, candidate: token})
	defer selectedLogin.Store(prior)
	probe := remoteProbe{target: target}
	if err := probe.verify(target.Protocol, target.Protocol != "", ""); err != nil {
		return fmt.Errorf("login check failed at %s, check the token, service URL, TLS and project pin", scope)
	}
	return nil
}

func readLoginToken(cmd *cobra.Command, stdin bool) (string, error) {
	if stdin {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 65539))
		if err != nil {
			return "", fmt.Errorf("cannot read token from stdin")
		}
		return strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"), nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", fmt.Errorf("use --with-token to read a bearer from stdin or --token-env BD_TOKEN_NAME")
	}
	fmt.Fprint(cmd.ErrOrStderr(), "Bearer token (hidden): ")
	data, err := term.ReadPassword(fd)
	fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return "", fmt.Errorf("cannot read token from terminal")
	}
	return string(data), nil
}

func runBearerAction(cmd *cobra.Command, arg string, report *bearerReport) error {
	op := cmd.Name()
	if op == "whoami" {
		op = "status"
	}
	var account string
	file, err := loginFile()
	if err != nil {
		return err
	}
	if op != "status" {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return err
		}
		lock, err := os.OpenFile(file+".lock", os.O_CREATE|os.O_RDWR, 0600) // #nosec G304 -- fixed user auth lock adjacent to auth.json
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := lockfile.FlockExclusiveNonBlocking(lock); err != nil {
			return fmt.Errorf("cannot lock login settings, retry after other login commands finish: %w", err)
		}
		defer func() { _ = lockfile.FlockUnlock(lock) }()
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return err
	}
	entry, named := r.Remotes[arg]
	if report.target != nil {
		entry = config.NamedRemote{URL: report.target.BaseURL.String()}
	} else if !named || entry != report.entry {
		return fmt.Errorf("remote changed during authentication, retry")
	}
	target, err := remoteEndpoint(entry)
	if report.target != nil {
		target = *report.target
		err = nil
	}
	if err != nil {
		return err
	}
	if requiresPlaintextConsent(target.BaseURL) {
		return fmt.Errorf("use HTTPS for a saved login outside loopback")
	}
	scope, err := loginScope(target.BaseURL)
	if err != nil {
		return err
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return err
	}
	row := book.Scopes[scope]
	if row == nil {
		row = &remoteLogins{Accounts: map[string]remoteAccount{}}
		book.Scopes[scope] = row
	}
	current := entry.Account
	if current == "" {
		current = row.Default
	}
	switch op {
	case "status":
		account = current
	case "login":
		account = rand.Text()
		if current != "" && (!named || entry.Account != "") {
			account = current
		}
		source, known := row.Accounts[account]
		var token string
		source.Env, _ = cmd.Flags().GetString("token-env")
		if source.Env == "" {
			stdin, _ := cmd.Flags().GetBool("with-token")
			token, err = readLoginToken(cmd, stdin)
		} else {
			token, err = source.token(scope, account)
		}
		if err != nil {
			return err
		}
		if err := checkBearer(token); err != nil {
			return err
		}
		if err := verifyLogin(target, scope, token); err != nil {
			return err
		}
		if known && source.Env != "" && row.Accounts[account].Env == "" {
			return fmt.Errorf("log out of the keyring account first before changing its source")
		}
		if source.Env == "" {
			if err := keyring.Set(keyringService(scope), account, token); err != nil {
				return fmt.Errorf("cannot save bearer to OS keyring, unlock it or use --token-env BD_TOKEN_NAME")
			}
		}
		row.Accounts[account] = source
		if !named {
			row.Default = account
		}
	case "logout":
		account = current
		source, ok := row.Accounts[account]
		if account != "" {
			report.Affected = boundNames(r, scope, account, row.Default)
			if !ok {
				report.State = "signed out"
				return nil
			}
		}
		if !ok {
			return fmt.Errorf("no saved login selected for this destination")
		}
		if source.Env == "" {
			if err := keyring.Delete(keyringService(scope), account); err != nil && !errors.Is(err, keyring.ErrNotFound) {
				return fmt.Errorf("cannot remove login from OS keyring")
			}
		}
		delete(row.Accounts, account)
		// Keep the selection after logout. Otherwise a URL login would
		// silently switch to any legacy host credential on the next call.
		if len(row.Accounts) == 0 && row.Default == "" {
			delete(book.Scopes, scope)
		}
	}
	if op != "status" {
		if err := book.save(file); err != nil {
			return err
		}
		if named && op != "logout" {
			entry.Account = account
			r.Remotes[arg] = entry
			if err := r.Save(); err != nil {
				return fmt.Errorf("login saved, selection failed: %w", err)
			}
		}
	}
	_, saved := row.Accounts[account]
	switch {
	case op == "logout":
		report.State = "signed out"
	case account == "":
		report.State = "no saved selection"
	case !saved:
		report.State = "signed out"
	default:
		report.State = "configured"
		report.Provider = "bearer"
		report.Source = "keyring"
		if row.Accounts[account].Env != "" {
			report.Source = "environment"
		}
	}
	return nil
}

type bearerReport struct {
	Name     string   `json:"name"`
	Provider string   `json:"provider,omitempty"`
	Source   string   `json:"source,omitempty"`
	State    string   `json:"state,omitempty"`
	Identity string   `json:"identity,omitempty"`
	Affected []string `json:"affected,omitempty"`
	Failure  string   `json:"error,omitempty"`
	target   *httpclient.Target
	entry    config.NamedRemote
}

func boundNames(r *config.PersonalRemotes, scope, account, fallback string) []string {
	var names []string
	for n, e := range r.Remotes {
		if e.Account != account && !(e.Account == "" && fallback == account) {
			continue
		}
		t, err := remoteEndpoint(e)
		if err != nil {
			continue
		}
		if s, err := loginScope(t.BaseURL); err == nil && s == scope {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names
}

func addRemoteAuthCommands(root *cobra.Command) {
	for _, op := range []struct{ name, short string }{
		{"providers", "List available authentication providers"},
		{"login", "Save a bearer login for a v0 HTTP or BDP service"},
		{"logout", "Forget saved logins without removing remote registrations"},
		{"whoami", "Inspect saved logins (opaque bearer identity is unknown)"},
	} {
		c := &cobra.Command{Use: op.name + " [NAME...]", Short: op.short, SilenceUsage: true, SilenceErrors: true,
			Annotations: map[string]string{skipStoreAnnotation: "1"}, RunE: runBearerCommands}
		if op.name == "providers" {
			c.Use = "providers [NAME]"
			c.Args = cobra.MaximumNArgs(1)
		} else {
			c.Flags().Bool("all", false, "Select all registered remotes instead of the current destination")
		}
		if op.name == "login" {
			c.Flags().String("provider", "bearer", "Authentication provider (see bd remote providers)")
			c.Flags().Bool("with-token", false, "Read a token from stdin and save in the OS keyring")
			c.Flags().String("token-env", "", "Read a BD_TOKEN_ variable on every request")
			c.MarkFlagsMutuallyExclusive("with-token", "token-env")
		}
		root.AddCommand(c)
	}
}

func bearerSubjects(cmd *cobra.Command, args []string) ([]bearerReport, error) {
	all, _ := cmd.Flags().GetBool("all")
	if all && len(args) != 0 {
		return nil, fmt.Errorf("use remote names or --all, not both")
	}
	if cmd.Name() == "login" {
		provider, _ := cmd.Flags().GetString("provider")
		if provider != "bearer" {
			return nil, fmt.Errorf("unknown provider %q, run bd remote providers", provider)
		}
		if (all || len(args) > 1) && (cmd.Flags().Changed("with-token") || cmd.Flags().Changed("token-env")) {
			return nil, fmt.Errorf("token input requires exactly one destination")
		}
	}
	if cmd.Name() == "providers" && len(args) == 0 {
		return nil, nil
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return nil, err
	}
	if all {
		for n := range r.Remotes {
			args = append(args, n)
		}
		slices.Sort(args)
		if len(args) == 0 {
			return nil, fmt.Errorf("no registered remotes, run bd remote add NAME URL")
		}
	} else if len(args) == 0 {
		name := config.PrivateGetenv("BD_REMOTE")
		if hasLocalSelector(cmd) {
			name = ""
		}
		if name == "" && (hasLocalSelector(cmd) || hasWorkspaceSelection()) {
			dir := beads.FindBeadsDir()
			if dir == "" || cmd.Root().PersistentFlags().Changed("db") || cmd.Root().PersistentFlags().Changed("database") || cmd.Root().PersistentFlags().Changed("global") || os.Getenv("BEADS_DB") != "" || os.Getenv("BD_DB") != "" {
				return nil, fmt.Errorf("select an HTTP remote by name")
			}
			target, err := httpclient.LoadTarget(dir)
			if err != nil {
				return nil, fmt.Errorf("no usable directory connection, specify a remote name")
			}
			return []bearerReport{{Name: "(directory)", target: &target}}, nil
		}
		if name == "" {
			name = r.Default
		}
		if name == "" {
			return nil, fmt.Errorf("specify a remote name or set bd remote default NAME")
		}
		args = []string{name}
	}
	seen := map[string]bool{}
	var rows []bearerReport
	for _, n := range args {
		if seen[n] {
			continue
		}
		seen[n] = true
		entry, ok := r.Remotes[n]
		if !ok {
			return nil, fmt.Errorf("unknown remote %q, run bd remote list", n)
		}
		t, err := remoteEndpoint(entry)
		if err != nil {
			return nil, fmt.Errorf("%s: bearer authentication requires a v0 HTTP or BDP URL: %w", n, err)
		}
		if _, err = loginScope(t.BaseURL); err != nil {
			return nil, err
		}
		if requiresPlaintextConsent(t.BaseURL) {
			return nil, fmt.Errorf("%s: use HTTPS outside loopback", n)
		}
		rows = append(rows, bearerReport{Name: n, entry: entry})
	}
	return rows, nil
}

func runBearerCommands(cmd *cobra.Command, args []string) error {
	rows, err := bearerSubjects(cmd, args)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if cmd.Name() == "providers" {
		if jsonOutput {
			return outputJSON([]map[string]any{{"id": "bearer", "implementation": "linked", "methods": []string{"provision", "environment"}, "protocols": []string{"v0", "bdp"}}})
		}
		fmt.Println("bearer  linked  v0, bdp  --with-token, --token-env")
		return nil
	}
	failed := false
	for i := range rows {
		row := &rows[i]
		if err := runBearerAction(cmd, row.Name, row); err != nil {
			failed = true
			row.Failure = err.Error()
		} else if cmd.Name() == "whoami" {
			row.Identity = "unknown"
		}
		if !jsonOutput {
			if row.Failure != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", row.Name, row.Failure)
				continue
			}
			fmt.Printf("%s: %s", row.Name, row.State)
			if row.Source != "" {
				fmt.Printf(" (bearer, %s)", row.Source)
			}
			if row.Identity != "" {
				fmt.Print(", identity unknown")
			}
			if len(row.Affected) > 1 {
				fmt.Print(", affected remotes: ", strings.Join(row.Affected, ", "))
			}
			fmt.Println()
		}
	}
	if jsonOutput {
		if err := outputJSON(rows); err != nil {
			return err
		}
	}
	if failed {
		return SilentExit()
	}
	return nil
}
