package httpapi

import (
	"net/http"
	"strings"
)

// The installed closure selects a service-owned tracker. Never copy provider
// diagnostics to the caller: even errors can contain credentials and URLs.
func (s *Server) bdpOSSTrackerWrite(r *http.Request, c *bdpPkgCall) (any, error) {
	member := strings.TrimPrefix(c.op.Path, "beads-oss/synchronization/")
	write := s.cfg.OSSTrackerWrites[member]
	if write == nil {
		return nil, bdpFail("capability-not-supported", "tracker operation is not installed")
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	for _, group := range [][]string{{"pull", "push", "pullOnly", "pushOnly"}, {"preferLocal", "preferNewer", "preferGithub", "preferGitlab", "preferJira", "preferLinear", "preferAdo", "preferNotion"}} {
		selected := false
		for _, key := range group {
			if _, ok := c.args[key]; !ok {
				continue
			}
			var b bool
			if err := c.decode(key, &b); err != nil {
				return nil, err
			}
			if b && selected {
				return nil, bdpInvalid(key, "competing tracker options")
			}
			selected = selected || b
		}
	}
	for _, key := range []string{"refs", "beadIds", "team", "project", "type", "excludeType"} {
		raw, ok := c.args[key]
		if !ok || len(raw) == 0 || raw[0] != '[' {
			continue
		}
		var selection []string
		if err := c.decode(key, &selection); err != nil {
			return nil, err
		}
		if len(selection) == 0 {
			return nil, bdpInvalid(key, "empty selection")
		}
		seen := map[string]bool{}
		for _, id := range selection {
			if id == "" || strings.TrimSpace(id) != id || seen[id] {
				return nil, bdpInvalid(key, "invalid or repeated selection")
			}
			seen[id] = true
		}
	}
	if _, ok := c.args["parent"]; ok {
		if _, ok := c.args["issues"]; ok {
			return nil, bdpInvalid("issues", "issues and parent are mutually exclusive")
		}
	}
	value, err := write(r.Context(), c.args, actor)
	if err != nil {
		return nil, bdpFail("temporarily-unavailable", "tracker request refused or incomplete; verify server configuration and state before retrying")
	}
	return value, nil
}
