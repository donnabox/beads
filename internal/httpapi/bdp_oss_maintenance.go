package httpapi

import (
	"errors"
	"net/http"
	"strings"
)

func maintenanceMember(path string) bool {
	switch path {
	case "beads-oss/admin/cleanup", "beads-oss/admin/compact", "beads-oss/compact", "beads-oss/conflicts/resolve", "beads-oss/events/prune", "beads-oss/flatten", "beads-oss/gc", "beads-oss/migrate/issues", "beads-oss/migrate/schema", "beads-oss/migrate/sync", "beads-oss/prune", "beads-oss/restore", "beads-oss/sql", "beads-oss/audit/label", "beads-oss/audit/record":
		return true
	}
	return false
}

func (s *Server) bdpOSSMaintenance(r *http.Request, c *bdpPkgCall) (any, error) {
	run := s.cfg.OSSMaintenance[strings.TrimPrefix(c.op.Path, "beads-oss/")]
	if !maintenanceMember(c.op.Path) || run == nil {
		return nil, bdpFail("capability-not-supported", "maintenance operation unavailable")
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	for k, v := range c.args {
		if string(v) == "null" {
			return nil, bdpInvalid(k, "null maintenance argument")
		}
	}
	v, err := run(r.Context(), c.args, actor)
	if errors.Is(err, ErrOSSMaintenanceUnsupported) {
		return nil, bdpFail("capability-not-supported", "unsupported maintenance mode")
	}
	if errors.Is(err, ErrOSSAdministrationDenied) {
		return nil, bdpFail("forbidden", "maintenance request outside configured policy")
	}
	if err != nil {
		return nil, bdpFail("temporarily-unavailable", "maintenance operation failed")
	}
	return v, nil
}

var ErrOSSMaintenanceUnsupported = errors.New("unsupported maintenance mode")
