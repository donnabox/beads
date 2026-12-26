package rc8read

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage/dolt"
)

// This fixture has a dedicated marker and a closed public Note shape.
// Never infer permission to publish a generic workspace from its row type.
func validateNote(body bdpbead.Object) error {
	var title *string
	var public *bool
	if len(body) != 2 || json.Unmarshal(body["title"], &title) != nil || title == nil || json.Unmarshal(body["public"], &public) != nil || public == nil {
		return errors.New("invalid rehearsal Note")
	}
	return nil
}

func serve(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 2 || args[0] != "--mount" || (args[1] != "/" && args[1] != "/v-bdp/") {
		return errors.New("expected serve --mount / or /v-bdp/")
	}
	if os.Getenv("BEADS_DOLT_PASSWORD") != "" || os.Getenv("BEADS_DOLT_SERVER_SOCKET") != "" {
		return errors.New("the anonymous rehearsal requires an uncredentialed TCP connection")
	}
	dir, err := filepath.Abs(".beads")
	if err != nil {
		return err
	}
	cfg, err := configfile.LoadForDiscovery(dir)
	if err != nil {
		return err
	}
	if cfg == nil || cfg.DoltMode != configfile.DoltModeServer || cfg.DoltServerHost != configfile.DefaultDoltServerHost || cfg.DoltDatabase != "rc8read" || cfg.DoltServerPort < 1 || cfg.DoltServerPort > 65535 || cfg.DoltServerUser != configfile.DefaultDoltServerUser {
		return errors.New("expected dedicated loopback rc8read fixture in .beads")
	}
	reg, err := bdpbead.Compile([]bdpbead.Definition{{TypeRef: bdpbead.TypeRef{Authority: "urn:test:rc8read", Type: "Note"}, Closure: "v1", Fields: []bdpbead.Field{{Name: "title", Stored: true, Declaration: "string"}, {Name: "public", Stored: true, Declaration: "bool"}}, Validate: validateNote}})
	if err != nil {
		return err
	}
	db, err := dolt.New(ctx, &dolt.Config{Path: filepath.Join(dir, "dolt"), BeadsDir: dir, Database: cfg.DoltDatabase, ServerMode: true, ServerHost: cfg.DoltServerHost, ServerPort: cfg.DoltServerPort, ServerUser: cfg.DoltServerUser, ReadOnly: true, MaxOpenConns: 3})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	w, err := bdpbead.OpenReader(ctx, db, reg.WithProtocolIDs(), "rc8read-v1")
	if err != nil {
		return err
	}
	defer w.Close()
	ln, err := net.Listen("tcp4", net.JoinHostPort(configfile.DefaultDoltServerHost, "0"))
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	h, err := New(ln.Addr(), args[1], w, func(b bdpbead.Bead) bool { return string(b.Body["public"]) == "true" })
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
	if _, err = fmt.Fprintf(out, "http://%s%s\n", ln.Addr(), args[1]); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	if err = srv.Serve(ln); errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
