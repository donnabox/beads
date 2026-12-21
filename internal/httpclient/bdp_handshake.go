package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// HandshakeResult is what `bd connect` learned from a handshake. Over v0 it
// is the context alone. Over bdp it also names the BDP version discovery
// reported and whether the service offers bd's v0 operations; a service that
// does not has no Context.
type HandshakeResult struct {
	Context      *apigen.ContextResponse
	BDPVersion   string
	BDPRevision  string
	V0NotOffered bool
}

// BDPHandshake is `bd connect --protocol bdp`'s handshake. BDP discovery
// (GET /) must answer. A Basis service with an operation inventory must
// advertise the exact bridge address before we send a context Call. Legacy
// services retain the direct probe. An available bridge still enforces API
// version and project identity through ServerContext.
func BDPHandshake(ctx context.Context, target Target, opts DialOptions) (HandshakeResult, error) {
	var r HandshakeResult
	conn, err := Dial(target, opts)
	if err != nil {
		return r, err
	}
	sd, err := conn.Discover(ctx)
	if err != nil {
		return r, fmt.Errorf("BDP discovery: %w", err)
	}
	r.BDPVersion, r.BDPRevision = sd.Version, sd.Revision
	if err := CheckBDPVersion(sd.Version); err != nil {
		return r, err
	}
	offered, err := contextOffered(ctx, conn)
	if err != nil {
		return r, err
	}
	if !offered {
		r.V0NotOffered = true
		return r, nil
	}
	snapshot, err := conn.ServerContext(ctx)
	if errors.Is(err, wire.ErrV0NotOffered) {
		r.V0NotOffered = true
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.Context = snapshot
	return r, nil
}

func contextOffered(ctx context.Context, conn *Conn) (bool, error) {
	caps, basis, err := conn.DiscoveryCapabilities(ctx)
	if err != nil {
		// Older endpoints can support the bridge without serving capabilities.
		return true, nil
	}
	if _, ok := caps["call"]; !ok {
		return false, nil
	}
	if _, indexed := caps["operations"]; !basis || !indexed {
		return true, nil
	}
	rows, err := conn.Installed(ctx, "operations")
	if err != nil {
		return false, fmt.Errorf("BDP operation discovery: %w", err)
	}
	for _, raw := range rows {
		var descriptor struct{ ID struct{ ID string } }
		if err := json.Unmarshal(raw, &descriptor); err != nil {
			return false, err
		}
		if descriptor.ID.ID == wire.CallPath(wire.OpGetContext) {
			return true, nil
		}
	}
	return false, nil
}

// CheckBDPVersion refuses a service whose BDP major.minor this bd does not
// speak. The patch, and any pre-release or build suffix, is never compared:
// a patch release is compatible within its minor (gastownhall/bdp#721).
func CheckBDPVersion(version string) error {
	minor, err := wire.BDPMinor(version)
	if err != nil {
		return fmt.Errorf("BDP discovery: %w", err)
	}
	if minor != wire.SpokenBDPMinor {
		return fmt.Errorf("the service speaks BDP %s; this bd speaks BDP %s.x (upgrade bd, or connect to a %s.x url the service lists)", version, wire.SpokenBDPMinor, wire.SpokenBDPMinor)
	}
	return nil
}

// DiscoverBDP reads target's BDP discovery document, dialing it as bdp
// whatever protocol target records. It is how a v0 connect that failed tells
// a BDP service apart from a url that is not a bd serve at all.
func DiscoverBDP(ctx context.Context, target Target, opts DialOptions) (*wire.ServiceDescriptor, error) {
	probe := target
	probe.Protocol = string(wire.ProtocolBDP)
	probe.ExpectProjectID = ""
	probe.V0NotOffered = false
	conn, err := Dial(probe, opts)
	if err != nil {
		return nil, err
	}
	return conn.Discover(ctx)
}
