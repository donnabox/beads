package rc8read

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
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
	"github.com/steveyegge/beads/internal/httpapi"
)

var usage81 = errors.New("expected --scope URL COMMAND, init PORT --confirm or serve PORT MOUNT --confirm for a dedicated anonymous loopback workspace")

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
	binding, err := activate(raw, digest)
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
	if err := serveBound(ctx, ".", port, digest, "", binding, net.JoinHostPort(configfile.DefaultDoltServerHost, "0"), args[2], out); err != nil {
		return 5, err
	}
	return 0, nil
}

// ServeBound opens an operator-provisioned installation only. The configuration
// is independent of the journal and never supplied by a remote client.
func ServeBound(ctx context.Context, path, addr string, out io.Writer) error {
	if _, err := httpapi.ValidateBindAddr(addr, false); err != nil {
		return err
	}
	if !filepath.IsAbs(path) {
		return errors.New("expected an absolute BEADS_BDP_SERVICE configuration path")
	}
	raw, err := operatorFile(path)
	cfg := unpack(raw)
	if err != nil || !bdpbead.UniqueJSON(raw) || !hasOnly(cfg, "directory epoch doltPort catalog sha256 mount") {
		return errors.New("invalid BDP service configuration")
	}
	mount := "/v-bdp/"
	if m, ok := cfg["mount"]; ok {
		mount = str(m)
	}
	dir := str(cfg["directory"])
	port, err := strconv.Atoi(fmt.Sprint(cfg["doltPort"]))
	_, numeric := cfg["doltPort"].(json.Number)
	epoch, catalog, digest := str(cfg["epoch"]), str(cfg["catalog"]), str(cfg["sha256"])
	if err != nil || !numeric || port < 1 || port > 65535 || !filepath.IsAbs(catalog) ||
		!filepath.IsAbs(dir) || epoch == "" || mount != "/" && mount != "/v-bdp/" {
		return errors.New("invalid BDP service target")
	}
	binding, err := operatorBinding(dir, catalog, digest)
	if err != nil {
		return err
	}
	return serveBound(ctx, dir, port, digest, epoch, binding, addr, mount, out)
}

// ProvisionBound creates one operator-approved journal outside the listener.
// No request, remote service or existing workspace can provide the catalog.
func ProvisionBound(ctx context.Context, dir string, port int, catalog, digest string) (string, error) {
	if port < 1 || port > 65535 || os.Getenv("BEADS_DOLT_PASSWORD") != "" || os.Getenv("BEADS_DOLT_SERVER_SOCKET") != "" {
		return "", errors.New("expected an explicit local anonymous Dolt port")
	}
	binding, err := operatorBinding(dir, catalog, digest)
	if err != nil {
		return "", err
	}
	var seed func(string) []bdpbead.Entry
	if binding.bound() {
		seed = func(epoch string) []bdpbead.Entry {
			return binding.initialRows(epoch, rand.Text(), time.Now().UTC().Format(time.RFC3339Nano))
		}
	}
	return bdpbead.ProvisionJournal(ctx, dir, port, digest, seed)
}

func operatorBinding(dir, catalog, digest string) (leafType, error) {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(catalog) {
		return leafType{}, errors.New("expected absolute workspace and catalog paths")
	}
	cwd, err := filepath.Abs(".")
	if err != nil {
		return leafType{}, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	target, targetErr := filepath.EvalSymlinks(dir)
	if err != nil || targetErr != nil || cwd != target {
		return leafType{}, errors.New("BDP service requires its designated working directory")
	}
	raw, err := operatorFile(catalog)
	if err != nil {
		return leafType{}, errors.New("cannot read local BDP catalog")
	}
	// An empty kernel has its own exact independently pinned catalog.
	// Never infer absence from a missing file or a failed installation.
	if bytes.Equal(raw, []byte("[]")) && digest == shaHex(raw) {
		return leafType{}, nil
	}
	binding, err := activateOperator(raw, digest)
	if err != nil {
		return leafType{}, errors.New("unverified BDP installation")
	}
	return binding, nil
}

func serveBound(ctx context.Context, dir string, port int, digest, epoch string, binding leafType, addr, mount string, out io.Writer) error {
	j, err := bdpbead.OpenBoundJournal(ctx, dir, port, false, digest)
	if err != nil {
		return err
	}
	defer j.Close()
	if err = j.Apply(ctx, true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
		if epoch != "" && c.Epoch != epoch {
			return nil, errors.New("unexpected BDP journal epoch")
		}
		if !binding.bound() {
			if digest != shaHex([]byte("[]")) || epoch == "" || len(c.Heads) != 0 || c.Ordinal != 0 || len(c.History) != 0 {
				return nil, errors.New("expected an empty kernel journal")
			}
			return nil, nil
		}
		return nil, binding.bindStored(c)
	}); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	base := "http://" + ln.Addr().String() + mount
	h := &live{journal: j, binding: binding, mount: mount, view: view{emptyKernel: !binding.bound(), installed: binding.installed, presentation: presentation{base: base, next: map[string]window{}}}}
	if _, err = fmt.Fprintln(out, base); err != nil {
		return err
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
		return e
	}
	if ctx.Err() == nil || !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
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
	if len(expected) != t.protectedCount() || len(c.History) < len(expected) {
		return invalidReply
	}
	for i, e := range c.History {
		if i >= len(expected) {
			if e.ID == t.surveyID || e.ID == "sys" || strings.HasPrefix(e.ID, "sys/") || unpack(e.Event)["transaction"] == txn {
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
