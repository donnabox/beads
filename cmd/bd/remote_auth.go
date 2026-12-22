package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"
	"golang.org/x/term"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// The resource address never includes an identity. Only the user selects
// the account. The keyring address is independent of the remote's name.
type remoteAccount struct {
	Provider string `json:"provider,omitempty"`
	Handle   string `json:"handle,omitempty"`
	Pin      string `json:"provider_digest,omitempty"`
	Env      string `json:"token_env,omitempty"`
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
	external       *remoteAccount
	scope, account string
	candidate      string // only for the duration of a login handshake
}

var selectedLogin atomic.Pointer[loginSelection]
var accountLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9@._+-]{0,126}$`)
var tokenVariable = regexp.MustCompile(`^BD_TOKEN_[A-Z0-9_]+$`)

func loginFile() (string, error) {
	file, err := config.UserConfigYamlPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(file), "auth.json"), nil
}

func loadLoginBook(file string) (loginBook, error) {
	b := loginBook{Version: 1, Scopes: map[string]*remoteLogins{}}
	f, err := openPersonalFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return b, errTrust
	}
	var saved loginBook
	if json.Unmarshal(data, &saved) != nil || saved.Version != 1 || saved.Scopes == nil {
		return b, fmt.Errorf("invalid bd auth.json, restore the user authentication file")
	}
	for _, row := range saved.Scopes {
		if row == nil || row.Accounts == nil {
			return b, fmt.Errorf("invalid bd auth.json account list")
		}
		for _, account := range row.Accounts {
			if account.Provider != "" && (account.Pin == "" || account.Handle == "") {
				return b, errTrust
			}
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
	if a.Provider != "" {
		return "", errTrust
	}
	if !accountLabel.MatchString(name) {
		return "", fmt.Errorf("invalid account label")
	}
	var token string
	if a.Env != "" {
		if !tokenVariable.MatchString(a.Env) {
			return "", remoteProblem("invalid", "expected a token variable named BD_TOKEN_ followed by uppercase letters, digits or underscores")
		}
		token = config.PrivateGetenv(a.Env)
		if token == "" {
			return "", fmt.Errorf("missing bearer in the caller's environment, run bd remote login again")
		}
	} else {
		var err error
		token, err = keyring.Get(keyringService(scope), name)
		if err != nil {
			return "", fmt.Errorf("cannot read the saved login, unlock the OS keyring or run bd remote login again")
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
	scope, err := httpclient.LoginScope(base)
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
		if sel.account == "" {
			// An explicitly unbound name is anonymous, never a request
			// to consult the URL default or a legacy host credential.
			return func() (string, error) { return "", nil }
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
	return fail(fmt.Errorf("no login for account at this endpoint, run bd remote login again"))
}

// Probe before changing the saved selection. Remote error bodies and
// headers may contain the submitted secret, so report only local guidance.
func verifyLogin(target httpclient.Target, scope, token string, entry *config.NamedRemote, external *remoteAccount) error {
	prior := selectedLogin.Swap(&loginSelection{scope: scope, candidate: token, external: external})
	defer selectedLogin.Store(prior)
	probe := remoteProbe{target: target, login: true}
	if err := probe.verify(target.Protocol, target.Protocol != "", ""); err != nil {
		code := "unavailable"
		if errors.Is(err, wire.ErrProjectMismatch) {
			code = "conflict"
		} else if errors.Is(err, wire.ErrUnauthenticated) {
			code = "rejected"
		}
		return remoteProblem(code, "login check failed at %s, check the token, service URL, TLS and project pin", scope)
	}
	return probe.pin(entry)
}

// A terminal read can stay blocked after the CLI receives SIGINT. Stop
// waiting immediately and restore the caller's terminal before reporting
// cancellation. The batch exits without starting another read.
func readLoginToken(cmd *cobra.Command, stdin bool) (string, error) {
	ctx := getRootContext()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd := int(os.Stdin.Fd())
	var state *term.State
	if !stdin && term.IsTerminal(fd) {
		var err error
		state, err = term.GetState(fd)
		if err != nil {
			return "", fmt.Errorf("cannot inspect terminal")
		}
	}
	type response struct {
		value string
		err   error
	}
	result := make(chan response, 1)
	go func() {
		value, err := readBearerInput(cmd, stdin)
		result <- response{value, err}
	}()
	select {
	case <-ctx.Done():
		if state != nil {
			_ = term.Restore(fd, state)
			fmt.Fprintln(cmd.ErrOrStderr())
		}
		return "", ctx.Err()
	case answer := <-result:
		return answer.value, answer.err
	}
}

func readBearerInput(cmd *cobra.Command, stdin bool) (string, error) {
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

func (b loginBook) row(scope string) *remoteLogins {
	if b.Scopes[scope] == nil {
		b.Scopes[scope] = &remoteLogins{Accounts: map[string]remoteAccount{}}
	}
	return b.Scopes[scope]
}

// The named and unnamed selectors are independent, even at the same URL.
func (row *remoteLogins) selection(named bool, entry config.NamedRemote) string {
	if named {
		return entry.Account
	}
	return row.Default
}

func runBearerAction(cmd *cobra.Command, arg string, report *bearerReport) error {
	file, err := loginFile()
	if err != nil {
		return err
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return err
	}
	named := report.target == nil
	entry, exists := r.Remotes[arg]
	var target httpclient.Target
	if named {
		if !exists || entry != report.entry {
			return remoteProblem("conflict", "remote changed during authentication, retry")
		}
		target, err = remoteEndpoint(entry)
		if err != nil {
			return err
		}
	} else {
		target = *report.target
	}
	if requiresPlaintextConsent(target.BaseURL) {
		return fmt.Errorf("use HTTPS for a saved login outside loopback")
	}
	scope, err := httpclient.LoginScope(target.BaseURL)
	if err != nil {
		return err
	}
	before, err := loadLoginBook(file)
	if err != nil {
		return err
	}
	prior := before.row(scope)
	current := prior.selection(named, entry)
	previous, known := prior.Accounts[current]
	if cmd.Name() == "whoami" {
		switch {
		case current == "":
			report.State = "no saved selection"
		case !known:
			report.State = "signed out"
		case previous.Provider != "":
			var identity providerIdentity
			if err := previous.invoke(getRootContext(), scope, "identity", map[string]any{}, &identity); err != nil {
				return err
			}
			switch identity.Kind {
			case "identified":
				if !identity.valid() {
					return errProvider
				}
				report.Identity = &identity
				report.State, report.Provider = "identified", previous.Provider
			case "unknown":
				report.State, report.Provider = "configured", previous.Provider
			case "signedOut":
				report.State = "signed out"
			default:
				return errProvider
			}
		default:
			report.State, report.Provider = "configured", "bearer"
		}
		return nil
	}

	var candidate stagedLogin
	if cmd.Name() == "login" {
		// Opaque bearers give no evidence of account equivalence. Even a
		// re-login gets a new handle, never an update to a shared secret.
		candidate = stagedLogin{scope: scope, account: rand.Text()}
		var external *remoteAccount
		if report.provider != nil {
			candidate.source, err = report.provider.login(getRootContext(), cmd, scope, report.method)
			if err != nil {
				return err
			}
			// A provider may return an existing account on reauthentication.
			// It is shared state, never an unbound candidate we can discard.
			for _, existing := range prior.Accounts {
				if existing.Provider == candidate.source.Provider && existing.Handle == candidate.source.Handle {
					return remoteProblem("conflict", "provider reused a saved account, previous selection retained")
				}
			}
			external = &candidate.source
			// Even a locally unknown handle may be shared by another client.
			defer func() {
				if report.State != "configured" && candidate.source.mayDiscard(scope) {
					currentBook, loadErr := loadLoginBook(file)
					if loadErr != nil {
						return
					}
					for _, existing := range currentBook.row(scope).Accounts {
						if existing.Provider == candidate.source.Provider && existing.Handle == candidate.source.Handle {
							return
						}
					}
					cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if cleanupErr := candidate.source.logout(cleanup, scope, false); cleanupErr != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "External login was not bound. Provider cleanup failed.")
					}
				}
			}()
		} else {
			candidate.source.Env, _ = cmd.Flags().GetString("token-env")
			if candidate.source.Env == "" {
				stdin, _ := cmd.Flags().GetBool("with-token")
				candidate.token, err = readLoginToken(cmd, stdin)
			} else {
				candidate.token, err = candidate.source.token(scope, candidate.account)
			}
			if err != nil {
				return err
			}
			if err := checkBearer(candidate.token); err != nil {
				return err
			}
		}
		if err := verifyLogin(target, scope, candidate.token, &entry, external); err != nil {
			return err
		}
	} else if current == "" {
		return remoteProblem("unavailable", "no saved login selected for this destination")
	}

	return r.WithRegistryLock(func(saveRegistry func() error) error {
		if err := getRootContext().Err(); err != nil {
			return err
		}
		book, err := loadLoginBook(file)
		if err != nil {
			return err
		}
		row := book.row(scope)
		saved, ok := row.Accounts[current]
		if row.selection(named, entry) != current || ok != known || saved != previous {
			return remoteProblem("conflict", "login changed during authentication, retry")
		}
		saveBook := func() error { return book.save(file) }
		if cmd.Name() == "logout" {
			report.Affected = boundNames(r, scope, current)
			for dir, n := range r.Directories {
				if slices.Contains(report.Affected, n) {
					report.Directories = append(report.Directories, dir)
				}
			}
			slices.Sort(report.Directories)
			// Keep the binding as a signed-out selection, including on
			// unnamed connections. A failed save leaves the key untouched.
			if known {
				if err := row.forget(scope, current, saveBook, true); err != nil {
					return err
				}
			}
			report.State = "signed out"
			return nil
		}
		if candidate.source.Provider != "" {
			for _, existing := range row.Accounts {
				if existing.Provider == candidate.source.Provider && existing.Handle == candidate.source.Handle {
					return remoteProblem("conflict", "account changed during login")
				}
			}
		}
		if named {
			entry.Account = candidate.account
			entry.Provider = candidate.source.Provider
			r.Remotes[arg] = entry
		} else {
			saveRegistry = nil
		}
		if err := candidate.publish(row, saveBook, saveRegistry); err != nil {
			return err
		}
		report.State, report.Provider = "configured", "bearer"
		if candidate.source.Provider != "" {
			report.Provider = candidate.source.Provider
		}
		// Only retire a prior handle after committing the new selection.
		// Keep it when the URL default or another registration uses it.
		if known && row.Default != current && len(boundNames(r, scope, current)) == 0 {
			if err := row.forget(scope, current, saveBook, false); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "Login saved, but the previous credential could not be removed.")
			}
		}
		return nil
	})
}

type stagedLogin struct {
	scope, account, token string
	source                remoteAccount
}

// publish runs under the registry lock. Persist the new source before
// selecting it so readers always see a usable old or new selection.
func (c stagedLogin) publish(row *remoteLogins, saveBook, saveRegistry func() error) (err error) {
	if _, exists := row.Accounts[c.account]; exists {
		return remoteProblem("conflict", "login handle conflict, retry")
	}
	if c.source.Env == "" && c.source.Provider == "" {
		service := keyringService(c.scope)
		if err := keyring.Set(service, c.account, c.token); err != nil {
			return fmt.Errorf("cannot save bearer to OS keyring, unlock it or use --token-env BD_TOKEN_NAME")
		}
		defer func() {
			if err != nil {
				if cleanup := keyring.Delete(service, c.account); cleanup != nil && !errors.Is(cleanup, keyring.ErrNotFound) {
					err = fmt.Errorf("%w (could not clean up staged keyring entry)", err)
				}
			}
		}()
	}
	oldDefault := row.Default
	row.Accounts[c.account] = c.source
	if saveRegistry == nil {
		row.Default = c.account
	}
	if err := saveBook(); err != nil {
		row.Default = oldDefault
		delete(row.Accounts, c.account)
		return err
	}
	if saveRegistry != nil {
		if err := saveRegistry(); err != nil {
			delete(row.Accounts, c.account)
			if rollback := saveBook(); rollback != nil {
				return fmt.Errorf("selection failed: %w (could not clean up staged login record)", err)
			}
			return fmt.Errorf("selection failed: %w", err)
		}
	}
	return nil
}

func (row *remoteLogins) forget(scope, account string, saveBook func() error, explicit bool) error {
	source := row.Accounts[account]
	delete(row.Accounts, account)
	if err := saveBook(); err != nil {
		row.Accounts[account] = source
		return err
	}
	if source.Provider != "" {
		if !explicit && !source.mayDiscard(scope) {
			return nil
		}
		if err := source.logout(getRootContext(), scope, false); err != nil {
			row.Accounts[account] = source
			if rollback := saveBook(); rollback != nil {
				return errProvider
			}
			return err
		}
	} else if source.Env == "" {
		if err := keyring.Delete(keyringService(scope), account); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			row.Accounts[account] = source
			if rollback := saveBook(); rollback != nil {
				return fmt.Errorf("cannot remove keyring entry or restore its login record")
			}
			return fmt.Errorf("cannot remove login from OS keyring")
		}
	}
	return nil
}

type providerIdentity struct {
	Kind, Issuer, Subject, ObservedAt string
}

func (id providerIdentity) valid() bool {
	for _, field := range []string{id.Issuer, id.Subject, id.ObservedAt} {
		if len(field) > 1024 || strings.TrimSpace(field) == "" || strings.IndexFunc(field, unicode.IsControl) >= 0 {
			return false
		}
	}
	observed, err := time.Parse(time.RFC3339, id.ObservedAt)
	return id.Kind == "identified" && err == nil && !observed.After(time.Now())
}

type bearerReport struct {
	Identity    *providerIdentity
	provider    *providerSpec
	method      string
	Name        string
	Provider    string
	State       string
	Affected    []string
	Directories []string
	Failure     *remoteFailure
	target      *httpclient.Target
	entry       config.NamedRemote
}

// Only project public operation fields. Account handles, secret sources and
// the target used for an unnamed connection are private to this client.
func (row bearerReport) public(op string, revoke bool) map[string]any {
	out := map[string]any{}
	if row.target == nil {
		out["name"] = row.Name
	}
	if row.Failure != nil {
		out["error"] = row.Failure
	}
	switch op {
	case "login":
		if row.Failure == nil {
			out["provider"] = row.Provider
		}
	case "logout":
		out["aliases"] = append([]string{}, row.Affected...)
		out["directories"] = append([]string{}, row.Directories...)
		out["removed"] = row.State == "signed out"
		out["revocation"] = "notRequested"
		if revoke && (row.Failure == nil || row.Failure.Code != remoteCanceled) {
			out["revocation"] = "unsupported"
		}
	case "whoami":
		state := "unknown"
		if row.Failure != nil {
			state = "unavailable"
		} else if row.State == "signed out" {
			state = "signedOut"
		} else if id := row.Identity; id != nil {
			state = "identified"
			out["issuer"], out["subject"], out["observedAt"] = id.Issuer, id.Subject, id.ObservedAt
		}
		out["state"] = state
	}
	return out
}

func boundNames(r *config.PersonalRemotes, scope, account string) []string {
	var names []string
	for n, e := range r.Remotes {
		if e.Account != account {
			continue
		}
		t, err := remoteEndpoint(e)
		if err != nil {
			continue
		}
		if s, err := httpclient.LoginScope(t.BaseURL); err == nil && s == scope {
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
			c.Args = remoteArgs(0, 1)
		} else {
			c.Flags().Bool("all", false, "Select all registered remotes instead of the current destination")
		}
		if op.name == "login" {
			c.Flags().String("provider", "bearer", "Authentication provider (see bd remote providers)")
			c.Flags().Bool("with-token", false, "Read a token from stdin and save in the OS keyring")
			c.Flags().String("token-env", "", "Read a BD_TOKEN_ variable on every request")
			c.Flags().Bool("browser", false, "Request browser authorization (unsupported by bearer)")
			c.Flags().Bool("device", false, "Request device authorization (unsupported by bearer)")
			c.MarkFlagsMutuallyExclusive("browser", "device", "with-token", "token-env")
			// Preserve Cobra's flag groups for help and completion. Report invalid
			// combinations through the same JSON envelope as other preflight errors.
			c.PreRunE = func(cmd *cobra.Command, _ []string) error {
				if err := cmd.ValidateFlagGroups(); err != nil {
					return remoteExit(remoteProblem("invalid", "choose only one login method"))
				}
				return nil
			}

		}
		if op.name == "logout" {
			c.Flags().Bool("revoke", false, "Request issuer revocation as well as local logout (unsupported by bearer)")
		}
		root.AddCommand(c)
	}
}

func bearerSubjects(cmd *cobra.Command, args []string) ([]bearerReport, error) {
	all, _ := cmd.Flags().GetBool("all")
	if all && len(args) != 0 {
		return nil, remoteProblem("invalid", "use remote names or --all, not both")
	}
	if cmd.Name() == "login" {
		if cmd.Flags().Changed("token-env") {
			variable, _ := cmd.Flags().GetString("token-env")
			if !tokenVariable.MatchString(variable) {
				return nil, remoteProblem("invalid", "expected a token variable named BD_TOKEN_ followed by uppercase letters, digits or underscores")
			}
		}
		singleInput := cmd.Flags().Changed("with-token") || cmd.Flags().Changed("token-env")
		multiple := slices.ContainsFunc(args, func(n string) bool { return n != args[0] })
		if singleInput && (all || multiple) {
			return nil, remoteProblem("invalid", "token input requires exactly one destination")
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
			return nil, remoteProblem("missing", "no registered remotes, run bd remote add NAME URL")
		}
	} else if len(args) == 0 {
		var name string
		if !hasLocalSelector(cmd) {
			name, _, err = ambientRemote(r)
			if err != nil {
				return nil, err
			}
		}
		if name == "" {
			dir := beads.FindBeadsDir()
			if dir == "" || cmd.Root().PersistentFlags().Changed("db") || cmd.Root().PersistentFlags().Changed("database") || cmd.Root().PersistentFlags().Changed("global") || os.Getenv("BEADS_DB") != "" || os.Getenv("BD_DB") != "" {
				return nil, remoteProblem("missing", "select an HTTP remote by name")
			}
			target, err := httpclient.LoadTarget(dir)
			if err != nil {
				return nil, remoteProblem("missing", "no usable directory connection, specify a remote name")
			}
			if cmd.Name() == "login" {
				id, _ := cmd.Flags().GetString("provider")
				if (cmd.Flags().Changed("provider") && id != "linked-bearer" && !(id == "bearer" && cmd.Flags().Changed("token-env"))) || cmd.Flags().Changed("browser") || cmd.Flags().Changed("device") {
					return nil, remoteProblem("unsupported", "external login requires a named remote")
				}
			}
			return []bearerReport{{Name: "(directory)", target: &target}}, nil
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
			return nil, remoteProblem("missing", "unknown remote %q, run bd remote list", n)
		}
		t, err := remoteEndpoint(entry)
		if err != nil {
			return nil, fmt.Errorf("%s: bearer authentication requires a v0 HTTP or BDP URL: %w", n, err)
		}
		if _, err = httpclient.LoginScope(t.BaseURL); err != nil {
			return nil, err
		}
		if requiresPlaintextConsent(t.BaseURL) {
			return nil, remoteProblem("untrusted", "%s: use HTTPS outside loopback", n)
		}
		report := bearerReport{Name: n, entry: entry}
		if cmd.Name() == "login" {
			scope, err := httpclient.LoginScope(t.BaseURL)
			if err != nil {
				return nil, err
			}
			report.provider, report.method, err = selectProvider(cmd, entry, scope)
			if err != nil {
				return nil, err
			}
		}
		rows = append(rows, report)
	}
	return rows, nil
}

// Preserve completed effects. Once canceled, never prompt or issue a
// request for another destination, even if the action returns a generic error.
func applyBearerRows(ctx context.Context, rows []bearerReport, revoke bool, action func(*bearerReport) error) bool {
	failed, canceled := false, false
	for i := range rows {
		row := &rows[i]
		if canceled || ctx.Err() != nil {
			row.Failure = classifyRemote(context.Canceled)
		} else if err := action(row); err != nil {
			if ctx.Err() != nil {
				err = context.Canceled
			}
			row.Failure = classifyRemote(err)
		} else if revoke {
			row.Failure = remoteProblem("unsupported", "signed out locally, issuer revocation is unsupported by bearer")
		}
		if row.Failure != nil {
			failed = true
			canceled = row.Failure.Code == remoteCanceled
		}
	}
	return failed
}

func runBearerCommands(cmd *cobra.Command, args []string) error {
	rows, err := bearerSubjects(cmd, args)
	if err != nil {
		return remoteExit(err)
	}
	if cmd.Name() == "providers" {
		entries, err := providerCatalog()
		if err != nil {
			return remoteExit(err)
		}
		var scope string
		if len(rows) > 0 {
			t, err := remoteEndpoint(rows[0].entry)
			if err != nil {
				return remoteExit(err)
			}
			scope, err = httpclient.LoginScope(t.BaseURL)
			if err != nil {
				return remoteExit(err)
			}
		}
		offers := []map[string]any{}
		linked := "bearer"
		for _, p := range entries {
			if p.ID == "bearer" {
				linked = "linked-bearer"
			}
			offer := map[string]any{"id": p.ID, "implementation": "external", "methods": p.Methods, "reason": "installed locally"}
			if scope != "" {
				if !slices.Contains(p.Resources, scope) {
					continue
				}
				offer["eligible"] = true
				offer["reason"] = "installed locally for the exact resource, no issuer discovery performed"
			}
			offers = append(offers, offer)
		}
		if jsonOutput {
			offer := map[string]any{"id": linked, "implementation": "linked", "methods": []string{"provision", "environment"}, "reason": "linked bearer provider for HTTP and BDP"}
			if len(rows) > 0 {
				offer["eligible"] = true
				offer["reason"] = "local bearer provisioning policy only, no service discovery performed"
			}
			return outputJSON(append(offers, offer))
		}
		for _, o := range offers {
			fmt.Printf("%s  external  %v\n", o["id"], o["methods"])
		}
		fmt.Println(linked, " linked  v0, bdp  --with-token, --token-env")
		if len(rows) > 0 {
			fmt.Println("Eligible by local provisioning policy only. No service discovery performed.")
		}
		return nil
	}
	revoke, _ := cmd.Flags().GetBool("revoke")
	failed := applyBearerRows(getRootContext(), rows, revoke, func(row *bearerReport) error { return runBearerAction(cmd, row.Name, row) })
	for i := range rows {
		row := &rows[i]
		if !jsonOutput {
			if row.Failure != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", row.Name, row.Failure)
				continue
			}
			fmt.Printf("%s: %s", row.Name, row.State)
			if row.Provider != "" {
				fmt.Printf(" (%s)", row.Provider)
			}
			if id := row.Identity; id != nil {
				fmt.Printf(", issuer %q, subject %q, observed %s", id.Issuer, id.Subject, id.ObservedAt)
			} else if cmd.Name() == "whoami" && row.State != "signed out" {
				fmt.Print(", identity unknown")
			}
			if len(row.Affected) > 1 {
				fmt.Print(", affected remotes: ", strings.Join(row.Affected, ", "))
			}
			if len(row.Directories) > 0 {
				fmt.Printf(", affected directories: %q", row.Directories)
			}
			fmt.Println()
		}
	}
	if jsonOutput {
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, row.public(cmd.Name(), revoke))
		}
		if err := outputJSON(out); err != nil {
			return err
		}
	}
	if failed {
		return SilentExit()
	}
	return nil
}
