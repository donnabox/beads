package rc8read

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/configfile"
)

var usage81 = errors.New("expected --scope URL COMMAND, init PORT [--graph] --confirm or serve PORT MOUNT [--graph] --confirm for a dedicated anonymous loopback workspace")

// Read a bounded local input. Never source a trust document from discovery.
func operatorFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	name := filepath.Base(path)
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalidReply
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, (8<<20)+1))
	if err != nil || len(raw) > 8<<20 {
		return nil, invalidReply
	}
	return raw, nil
}

func startWorkspace(ctx context.Context, args []string, out io.Writer) (int, error) {
	if len(args) < 3 || args[len(args)-1] != "--confirm" {
		return 1, usage81
	}
	graph := args[len(args)-2] == "--graph"
	if graph {
		args = args[:len(args)-1]
	}
	create := args[0] == "init"
	if !(create && len(args) == 3 || args[0] == "serve" && len(args) == 4 && (args[2] == "/" || args[2] == "/v-bdp/")) {
		return 1, usage81
	}
	port, err := strconv.Atoi(args[1])
	if err != nil || port < 1 || port > 65535 || os.Getenv("BEADS_DOLT_PASSWORD") != "" || os.Getenv("BEADS_DOLT_SERVER_SOCKET") != "" {
		return 1, usage81
	}
	digest := os.Getenv("BD_RC811_CATALOG_SHA256")
	if len(digest) != 64 {
		return 1, errors.New("expected BD_RC811_CATALOG_SHA256 from an independent source")
	}
	raw, err := operatorFile(os.Getenv("BD_RC811_CATALOG"))
	if err != nil {
		return 1, errors.New("expected a regular local BD_RC811_CATALOG file")
	}
	binding, err := activateProfile(raw, digest, graph)
	if err != nil {
		return 5, errors.New("unverified workspace catalog")
	}
	if create {
		j, e := bdpbead.CreateInstalledJournal(ctx, ".", port, digest, func(epoch string) []bdpbead.Entry {
			return binding.initialRows(epoch, rand.Text(), time.Now().UTC().Format(time.RFC3339Nano))
		})
		if e != nil {
			return 5, e
		}
		j.Close()
		return 0, nil
	}
	j, err := bdpbead.OpenBoundJournal(ctx, ".", port, false, digest)
	if err != nil {
		return 5, err
	}
	defer j.Close()
	if err = j.Apply(ctx, true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) { return nil, binding.bindStored(c) }); err != nil {
		return 5, err
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(configfile.DefaultDoltServerHost, "0"))
	if err != nil {
		return 5, err
	}
	defer func() { _ = ln.Close() }()
	mount := args[2]
	base := "http://" + ln.Addr().String() + mount
	h := &live{journal: j, binding: binding, mount: mount, view: view{installed: binding.installed, presentation: presentation{base: base, next: map[string]window{}}}}
	if _, err = fmt.Fprintln(out, base); err != nil {
		return 5, err
	}
	// Terminate followers and drain outstanding handlers before releasing
	// the exclusive session, including on a listener error.
	run, cancel := context.WithCancel(ctx)
	srv := &http.Server{Handler: h, BaseContext: func(net.Listener) context.Context { return run }, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
	stop := context.AfterFunc(run, func() { _ = ln.Close() })
	err = srv.Serve(ln)
	stop()
	cancel()
	if e := srv.Shutdown(context.Background()); e != nil {
		return 5, e
	}
	if ctx.Err() == nil || !errors.Is(err, net.ErrClosed) {
		return 5, err
	}
	return 0, nil
}

func protected(r object) bool {
	return r["type"] == "Package" || r["type"] == "PackageDefinition"
}

// Derive all pinned identities from the verified local closure. Only the
// transaction and installation time belong to this particular destination.
func (t leafType) initialRows(epoch, txn, at string) []bdpbead.Entry {
	b := batch{cut: bdpbead.Cut{Epoch: epoch}, transaction: txn, at: at}
	for _, r := range t.installed {
		if protected(r) {
			b.stageRevision(rowID(r), nil, maps.Clone(r), "created", str(obj(r["id"])["rev"]))
		}
	}
	return b.finish()
}

// Rebuild the expected prefix before exposing any route. A matching digest
// alone cannot authorize adoption of an old workspace or missing records.
func (t leafType) bindStored(c bdpbead.Cut) error {
	if len(c.History) == 0 {
		return invalidReply
	}
	ev := unpack(c.History[0].Event)
	txn, at := str(ev["transaction"]), str(ev["at"])
	if _, err := time.Parse(time.RFC3339Nano, at); err != nil || txn == "" {
		return invalidReply
	}
	expected := t.initialRows(c.Epoch, txn, at)
	if len(expected) != 6 || len(c.History) < len(expected) {
		return invalidReply
	}
	for i, e := range c.History {
		if i >= len(expected) {
			if e.ID == "sys" || strings.HasPrefix(e.ID, "sys/") || unpack(e.Event)["transaction"] == txn {
				return invalidReply
			}
			continue
		}
		want := expected[i]
		head := c.Heads[e.ID]
		if e.ID != want.ID || e.Rev != want.Rev || head.Rev != want.Rev || !bytes.Equal(head.State, want.State) || !bytes.Equal(e.State, want.State) || !bytes.Equal(e.Event, want.Event) {
			return invalidReply
		}
	}
	for i, r := range t.installed {
		if protected(r) {
			t.installed[i] = unpack(c.Heads[rowID(r)].State)
		}
	}
	return nil
}
