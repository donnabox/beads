package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
)

func TestOSSAdministrativeDispatch(t *testing.T) {
	const key = "beads-oss/dolt/commit"
	s := &Server{}
	req := httptest.NewRequest("POST", "/", nil)
	c := &bdpPkgCall{op: &bdpcatalog.Operation{Path: key}, args: map[string]json.RawMessage{"message": json.RawMessage(`"hello"`)}}
	if s.ossTrackerInstalled(key) {
		t.Fatal("administration installed by default")
	}
	calls := 0
	s.cfg.OSSAdministration = map[string]OSSAdministrationCall{key: func(_ context.Context, a OSSAdministrationArgs) (any, error) {
		calls++
		if a.Message != "hello" {
			return nil, errors.New("private database path")
		}
		return true, nil
	}}
	if !s.ossTrackerInstalled(key) || s.ossTrackerInstalled("beads-oss/dolt/push") {
		t.Fatal("installation escaped allowlist")
	}
	if _, err := s.bdpOSSAdministration(req, c); err == nil || calls != 0 {
		t.Fatal("principal missing")
	}
	req = req.WithContext(context.WithValue(req.Context(), bdpCallContextKey{}, &bdpCallRequest{actor: "test"}))
	for _, bad := range []string{"null", "5"} {
		c.args["message"] = json.RawMessage(bad)
		if _, err := s.bdpOSSAdministration(req, c); err == nil || calls != 0 {
			t.Fatal("accepted invalid argument", bad)
		}
	}
	c.args["message"] = json.RawMessage(`"hello"`)
	if v, err := s.bdpOSSAdministration(req, c); err != nil || v != true || calls != 1 {
		t.Fatal(v, err, calls)
	}
	c.args["message"] = json.RawMessage(`"other"`)
	if _, err := s.bdpOSSAdministration(req, c); err == nil || strings.Contains(err.Error(), "private database") {
		t.Fatal("unsanitized failure", err)
	}
}
