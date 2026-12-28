//go:build cgo

package bdhttp_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi"
)

// TestE2E_ConnectDetectsTheProtocol: with no --protocol, bd connect speaks
// v0 only after a native route miss. The unversioned legacy mount needs
// explicit selection and must still confirm the native project.
// An explicit --protocol v0 at the BDP url still refuses, with the hint.
func TestE2E_ConnectDetectsTheProtocol(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	// Serve BDP beside v0 (--protocol both), whatever the tier speaks.
	t.Setenv(e2eProtocolEnv, "bdp")
	bin := buildBD(t)
	addr := startE2EServer(t)

	connect := func(url string, more ...string) (map[string]any, bdResult, string) {
		t.Helper()
		ws := t.TempDir()
		res := runBD(t, bin, ws, nil, append([]string{"connect", url, "--json"}, more...)...)
		var out map[string]any
		if res.code == 0 {
			if err := json.Unmarshal([]byte(res.stdout), &out); err != nil {
				t.Fatalf("connect %s --json: %v\n%s", url, err, res.stdout)
			}
		}
		sidecar, _ := os.ReadFile(filepath.Join(ws, ".beads", "http_target.json"))
		return out, res, string(sidecar)
	}

	root, res, sidecar := connect("http://" + addr)
	if res.code != 0 || root["protocol"] != "v0" || root["protocol_detected"] != nil || strings.Contains(sidecar, `"protocol"`) {
		t.Errorf("root: exit %d, out %v, sidecar %s; want v0, not detected, no protocol recorded\nstderr %s", res.code, root, sidecar, res.stderr)
	}

	mount, res, sidecar := connect("http://" + addr + httpapi.BDPMountPath)
	if res.code == 0 || sidecar != "" {
		t.Errorf("legacy mount automatically selected: exit %d, sidecar %s", res.code, sidecar)
	}
	mount, res, sidecar = connect("http://"+addr+httpapi.BDPMountPath, "--protocol", "bdp")
	if res.code != 0 || mount["protocol"] != "bdp" || mount["protocol_detected"] != nil || mount["v0_operations"] != "offered" ||
		!strings.Contains(sidecar, `"protocol": "bdp"`) || mount["project_id"] != e2eProjectID {
		t.Errorf("/v-bdp: exit %d, out %v, sidecar %s; want explicit bdp, offered, pinned to %s\nstderr %s", res.code, mount, sidecar, e2eProjectID, res.stderr)
	}

	_, res, _ = connect("http://"+addr+httpapi.BDPMountPath, "--protocol", "v0")
	if res.code == 0 || !strings.Contains(res.stderr, "connect with --protocol bdp") {
		t.Errorf("/v-bdp --protocol v0: exit %d, stderr %s; want a refusal with the bdp hint", res.code, res.stderr)
	}
}
