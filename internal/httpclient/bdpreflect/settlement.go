package bdpreflect

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// An envelope is structural evidence only. Validate declared result slots
// and service reply metadata separately before accepting settlement.
type envelope struct {
	kind, id, cause string
	raw             json.RawMessage
	outcome         map[string]any
}

var errUnknownCall = errors.New("unknown BDP Call outcome")

func correlation(fields []string) (string, bool) {
	if len(fields) != 1 {
		return "", false
	}
	raw := fields[0]
	for i := 0; i < len(raw); i++ {
		if raw[i] >= 128 {
			return "", false
		}
	}
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil || !pairedEscapes(raw) {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func callEnvelope(method string, status int, h http.Header, raw []byte) (*envelope, error) {
	if method != "GET" && method != "POST" {
		return nil, errUnknownCall
	}
	doc, ok := wire.ProjectObject(raw)
	if !ok || !pairedEscapes(string(raw)) {
		return nil, errUnknownCall
	}
	media := h.Values("Content-Type")
	if len(media) != 1 {
		return nil, errUnknownCall
	}
	base, param, has := strings.Cut(media[0], ";")
	if has {
		charset := strings.TrimSpace(param)
		if !strings.EqualFold(charset, "charset=utf-8") && !strings.EqualFold(charset, `charset="utf-8"`) {
			return nil, errUnknownCall
		}
	}
	key := "core.Outcome__any__any"
	switch strings.ToLower(strings.TrimSpace(base)) {
	case "application/problem+json":
		key = "core.Problem"
	case "application/json":
		if method == "POST" {
			key = "core.Reply"
		}
	default:
		return nil, errUnknownCall
	}
	set, err := schemas()
	if err != nil {
		return nil, err
	}
	if set[key].Validate(doc) != nil {
		return nil, errUnknownCall
	}
	versions := h.Values("BDP-Version")
	if key == "core.Problem" && doc["code"] == "unsupported-version" {
		if len(versions) != 0 {
			return nil, errUnknownCall
		}
	} else if len(versions) != 1 || versions[0] != wire.ProjectVersion {
		return nil, errUnknownCall
	}
	ids, causes := h.Values("BDP-Call-Id"), h.Values("BDP-Cause")
	if key != "core.Outcome__any__any" && (len(ids) != 0 || len(causes) != 0) {
		return nil, errUnknownCall
	}
	result := &envelope{raw: raw}
	switch key {
	case "core.Problem":
		if !wire.ProjectProblemMatches(doc, status) {
			return nil, errUnknownCall
		}
		result.kind = "problem"
		return result, nil
	case "core.Reply":
		result.id, _ = doc["callId"].(string)
		result.cause, _ = doc["cause"].(string)
		result.outcome, _ = doc["outcome"].(map[string]any)
	default:
		if result.id, ok = correlation(ids); !ok {
			return nil, errUnknownCall
		}
		if result.cause, ok = correlation(causes); !ok {
			return nil, errUnknownCall
		}
		result.outcome = doc
	}
	result.kind, _ = result.outcome["kind"].(string)
	switch result.kind {
	case "success", "canceled":
		ok = status == 200
	case "failure":
		ok = status == 409
	case "fault":
		problem, _ := result.outcome["problem"].(map[string]any)
		// Neither version negotiation nor a refusal establishing no execution can be a dispatched fault.
		code, _ := problem["code"].(string)
		ok = code != "unsupported-version" && code != "temporarily-unavailable" && wire.ProjectProblemMatches(problem, status)
	default:
		ok = false
	}
	if !ok {
		return nil, errUnknownCall
	}
	return result, nil
}
