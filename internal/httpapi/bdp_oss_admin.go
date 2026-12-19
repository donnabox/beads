package httpapi

import (
	"context"
	"errors"
	"net/http"
)

// OSSAdministrationCall is bound to a single server-authorized operation.
// The wire fields are selectors, never authority to choose a filesystem path.
type OSSAdministrationCall func(context.Context, OSSAdministrationArgs) (any, error)

type OSSAdministrationArgs struct {
	Message, Name, URL, Remote, Peer, Strategy, Branch, Path, Sovereignty, User string
	Force, NoAdopt, Yes, AllowGitOrigin, Verbose                                bool
	Attempts                                                                    *int
}

var ErrOSSAdministrationDenied = errors.New("administrative request outside configured policy")

func (s *Server) ossAdministrationInstalled(path string) (bool, bool) {
	switch path {
	case "beads-oss/dolt/commit", "beads-oss/vc/commit", "beads-oss/vc/merge",
		"beads-oss/dolt/remote/add", "beads-oss/dolt/remote/remove", "beads-oss/dolt/pull", "beads-oss/dolt/push",
		"beads-oss/federation/addPeer", "beads-oss/federation/removePeer", "beads-oss/federation/status", "beads-oss/federation/sync",
		"beads-oss/sync", "beads-oss/backup/init", "beads-oss/backup/remove", "beads-oss/backup/sync", "beads-oss/backup/restore",
		"beads-oss/repo/add", "beads-oss/repo/remove", "beads-oss/repo/sync":
		return s.cfg.OSSAdministration[path] != nil, true
	}
	return false, false
}

func (s *Server) installOSSAdministration(ops map[string]bdpPackageOp) {
	for path := range s.cfg.OSSAdministration {
		if enabled, _ := s.ossAdministrationInstalled(path); enabled && bdpCatalog().Op(path) != nil {
			ops[path] = (*Server).bdpOSSAdministration
		}
	}
}

func (s *Server) bdpOSSAdministration(r *http.Request, c *bdpPkgCall) (any, error) {
	if enabled, _ := s.ossAdministrationInstalled(c.op.Path); !enabled {
		return nil, bdpFail("capability-not-supported", "administration unavailable")
	}
	if _, err := bdpActorOr(r, ""); err != nil {
		return nil, err
	}
	var a OSSAdministrationArgs
	fields := map[string]any{
		"message": &a.Message, "name": &a.Name, "url": &a.URL, "remote": &a.Remote, "peer": &a.Peer,
		"strategy": &a.Strategy, "branch": &a.Branch, "path": &a.Path, "sovereignty": &a.Sovereignty,
		"user": &a.User, "force": &a.Force, "noAdopt": &a.NoAdopt, "yes": &a.Yes, "allowGitOrigin": &a.AllowGitOrigin,
		"verbose": &a.Verbose, "attempts": &a.Attempts,
	}
	for name, raw := range c.args {
		field, ok := fields[name]
		if !ok || string(raw) == "null" {
			return nil, bdpInvalid(name, "unsupported administrative argument")
		}
		if err := c.decode(name, field); err != nil {
			return nil, err
		}
	}
	v, err := s.cfg.OSSAdministration[c.op.Path](r.Context(), a)
	if errors.Is(err, ErrOSSAdministrationDenied) {
		return nil, bdpFail("forbidden", "administrative request outside configured policy")
	}
	if err != nil {
		return nil, bdpFail("temporarily-unavailable", "administrative operation failed")
	}
	return v, nil
}
