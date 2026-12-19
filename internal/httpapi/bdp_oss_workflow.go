package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// OSSWorkflowOp receives the validated named arguments and, for mutations,
// the principal attributed by the normal Call machinery.
type OSSWorkflowOp func(context.Context, string, json.RawMessage) (any, error)

var ErrOSSWorkflowInput = errors.New("invalid workflow arguments")

func (s *Server) isOSSWorkflowOp(path string) bool {
	switch path {
	case "beads-oss/epic/closeEligible", "beads-oss/gate/discover", "beads-oss/mol/ready",
		"beads-oss/mol/pour", "beads-oss/mol/bond", "beads-oss/mol/wisp/create", "beads-oss/mol/wisp/gc",
		"beads-oss/rename", "beads-oss/renamePrefix", "beads-oss/orphans", "beads-oss/recomputeBlocked":
		return true
	}
	return false
}

func (s *Server) bdpOSSWorkflowOp(r *http.Request, c *bdpPkgCall) (any, error) {
	f := s.cfg.OSSWorkflowOps[strings.TrimPrefix(c.op.Path, "beads-oss/")]
	if f == nil || !s.isOSSWorkflowOp(c.op.Path) {
		return nil, bdpFail("capability-not-supported", "workflow unavailable")
	}
	for name, value := range c.args {
		if string(value) == "null" {
			return nil, bdpInvalid(name, "null workflow argument")
		}
	}
	var actor string
	var err error
	if !c.op.Safe {
		actor, err = bdpActorOr(r, "")
		if err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(c.args)
	if err != nil {
		return nil, bdpFail("invalid-parameter", "invalid workflow arguments")
	}
	result, err := f(r.Context(), actor, raw)
	if errors.Is(err, ErrOSSAdministrationDenied) {
		return nil, bdpFail("forbidden", "workflow outside configured policy")
	}
	if errors.Is(err, ErrOSSWorkflowInput) {
		return nil, bdpFail("invalid-parameter", "invalid workflow arguments")
	}
	if err != nil {
		return nil, bdpFail("temporarily-unavailable", "workflow failed")
	}
	return result, nil
}
