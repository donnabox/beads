package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/dolt"
)

// Direct destinations use bd's existing built-in commands. Their addresses
// are private client selectors, never portable BDP scopes or sync remotes.
func directEndpoint(entry config.NamedRemote) (*url.URL, error) {
	u, err := url.Parse(entry.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid service URL")
	}
	if u.Scheme != "workspace" && u.Scheme != "dolt" {
		return nil, nil
	}
	if u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(entry.URL, "#") || strings.ContainsRune(u.Path, 0) {
		return nil, fmt.Errorf("expected workspace:///absolute/path or dolt://host:port/database without credentials, query or fragment")
	}
	if entry.Protocol != "" && entry.Protocol != u.Scheme {
		return nil, fmt.Errorf("the %s scheme determines the protocol, omit --protocol", u.Scheme)
	}
	if u.Scheme == "workspace" {
		if u.Host != "" || !strings.HasPrefix(entry.URL, "workspace:///") || !filepath.IsAbs(filepath.FromSlash(u.Path)) || strings.HasPrefix(u.Path, "//") {
			return nil, fmt.Errorf("expected workspace:///absolute/path to a Beads workspace")
		}
	} else {
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if u.Hostname() == "" || err != nil || port == 0 || dolt.ValidateDatabaseName(strings.TrimPrefix(u.Path, "/")) != nil {
			return nil, fmt.Errorf("expected dolt://host:port/database with a valid database name and port")
		}
	}
	return u, nil
}

func validateNamedEndpoint(entry config.NamedRemote) (string, error) {
	u, err := directEndpoint(entry)
	if err != nil {
		return "", err
	}
	if u != nil {
		return u.Scheme, nil
	}
	_, err = remoteEndpoint(entry)
	return entry.Protocol, err
}

func directWorkspace(u *url.URL) (string, error) {
	dir := filepath.Clean(filepath.FromSlash(u.Path))
	if filepath.Base(dir) != ".beads" {
		dir = filepath.Join(dir, ".beads")
	}
	dir = beads.FollowRedirect(dir)
	if info, err := os.Stat(filepath.Join(dir, configfile.ConfigFileName)); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("no initialized Beads workspace at %s, use the directory containing .beads/metadata.json", u.Path)
	}
	return dir, nil
}

// Use a private client workspace for an external SQL server. The port is
// invocation-scoped, not the deprecated dolt_server_port metadata field.
func prepareDirectSQL(dir string, u *url.URL, env map[string]string) error {
	db := strings.TrimPrefix(u.Path, "/")
	cfg := configfile.DefaultConfig()
	cfg.Backend = configfile.BackendDolt
	cfg.DoltMode = configfile.DoltModeServer
	cfg.DoltServerHost = u.Hostname()
	cfg.DoltDatabase = db
	env["BEADS_DOLT_AUTO_START"] = "0"
	env["BEADS_DOLT_SERVER_HOST"] = u.Hostname()
	env["BEADS_DOLT_SERVER_PORT"] = u.Port()
	env["BEADS_DOLT_SERVER_DATABASE"] = db

	return cfg.Save(dir)
}
