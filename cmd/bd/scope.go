package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/rc8read"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use: "operations", Short: "Read the saved BDP operation inventory", GroupID: "setup",
		Args: cobra.NoArgs, Annotations: map[string]string{skipStoreAnnotation: "1"},
		RunE: func(cmd *cobra.Command, _ []string) error { return showSavedDiscovery(cmd) },
	})
	rootCmd.AddCommand(&cobra.Command{
		Use: "scope", Short: "Read the saved BDP service descriptor and capabilities", GroupID: "setup",
		Args: cobra.NoArgs, Annotations: map[string]string{skipStoreAnnotation: "1"},
		RunE: func(cmd *cobra.Command, _ []string) error { return showSavedDiscovery(cmd) },
	})
}

type inventoryTargetKey struct{}

// activeTarget ignores detached sidecars. An unreadable active backend
// cannot establish that a local command is safe to run.
func activeTarget(cmd *cobra.Command) (*httpclient.Target, error) {
	dir := selectedNoDBBeadsDir(cmd)
	if dir == "" {
		return nil, nil
	}
	cfg, err := configfile.LoadForDiscovery(dir)
	if err != nil {
		return nil, bdpLocalError("reading workspace configuration: %v", err)
	}
	if cfg == nil || cfg.GetBackend() != httpclient.Backend {
		return nil, nil
	}
	target, err := httpclient.LoadTarget(dir)
	if err != nil {
		return nil, bdpLocalError("reading %s: %v", httpclient.TargetFileName, err)
	}
	return &target, nil
}

// Only the current anonymous discriminator reroutes the native types command.
func selectSavedTypes(cmd *cobra.Command) (bool, error) {
	target, err := activeTarget(cmd)
	if err != nil || target == nil || !target.AnonymousBDP {
		return false, err
	}
	cmd.SetContext(context.WithValue(cmd.Context(), inventoryTargetKey{}, *target))
	return true, nil
}

// savedReader keeps the CA but never resolves credentials.
func savedReader(cmd *cobra.Command) (*httpclient.Conn, string, error) {
	target, ok := cmd.Context().Value(inventoryTargetKey{}).(httpclient.Target)
	if !ok {
		t, err := activeTarget(cmd)
		if err != nil {
			return nil, "", err
		}
		if t == nil {
			return nil, "", bdpLocalError("%s requires a saved BDP target, run 'bd connect <url>'", cmd.Name())
		}
		target = *t
	}
	if target.Protocol != string(wire.ProtocolBDP) {
		return nil, "", bdpLocalError("%s requires a saved BDP target, this workspace uses v0", cmd.Name())
	}
	if target.ExpectProjectID != "" {
		return nil, "", bdpLocalError("cannot confirm the saved project pin through BDP discovery")
	}
	conn, err := httpclient.DialWith(target, nil, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return nil, "", bdpLocalError("connecting to the saved target: %v", err)
	}
	return conn, target.String(), nil
}

func showSavedDiscovery(cmd *cobra.Command) error {
	ctx := cmd.Context()
	conn, server, err := savedReader(cmd)
	if err != nil {
		return err
	}
	pair, err := readDiscovery(ctx, conn.Client)
	if err == nil && cmd.Name() != "scope" {
		body, links, indexErr := conn.Client.InventoryJSON(ctx, rc8read.CurrentVersion, cmd.Name())
		if indexErr == nil {
			if !rc8read.ValidInventory(conn.Client.BaseURL().JoinPath("/").String(), cmd.Name(), pair.caps, body, links) {
				return bdpLocalError("invalid or incomplete BDP %s inventory", cmd.Name())
			}
			_, err = fmt.Fprintf(os.Stdout, "%s\n", body)
			return err
		}
		err = indexErr
		pair.problem = body
	}
	if err != nil {
		var p *wire.ProblemError
		if errors.As(err, &p) && rc8read.ValidDiscoveryProblem(pair.problem, p.Status) {
			return bdpReportProblem(os.Stdout, "raw", cmd.Name(), server, p.Status, pair.problem)
		}
		return bdpLocalError("reading BDP discovery: %v", err)
	}
	_, err = fmt.Fprintf(os.Stdout, "{\"service\":%s,\"capabilities\":%s}\n", pair.root, pair.caps)
	return err
}

type discoveryPair struct {
	root, caps, problem []byte
}

func readDiscovery(ctx context.Context, conn *wire.Client) (discoveryPair, error) {
	root, err := conn.DiscoveryJSON(ctx, rc8read.CurrentVersion, false)
	if err != nil {
		return discoveryPair{problem: root}, err
	}
	_, err = rc8read.CheckService(root)
	if err != nil {
		return discoveryPair{}, err
	}
	caps, err := conn.DiscoveryJSON(ctx, rc8read.CurrentVersion, true)
	if err != nil {
		return discoveryPair{problem: caps}, err
	}
	if !rc8read.ValidCapabilities(caps) {
		return discoveryPair{}, errors.New("invalid BDP capabilities")
	}
	return discoveryPair{root: root, caps: caps}, nil
}
