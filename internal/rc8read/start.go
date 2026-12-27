package rc8read

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/configfile"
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
	j, err := bdpbead.OpenBoundJournal(ctx, ".", port, create, digest)
	if err != nil {
		return 5, err
	}
	defer j.Close()
	if create {
		return 0, nil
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
