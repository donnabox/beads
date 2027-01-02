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
	metadata        map[string]any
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
		result.metadata, _ = doc["metadata"].(map[string]any)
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

// typedEnvelope checks an ordinary Call against its prepared signature.
// Validate declared metadata on every dispatched arm, including cancellation.
func (p Prepared) typedEnvelope(method string, status int, h http.Header, raw []byte) (*envelope, error) {
	e, err := callEnvelope(method, status, h, raw)
	if err != nil {
		return nil, err
	}
	b := p.Command.Binding
	row, err := memberValue(b.Operation, b.versioned)
	if err != nil || b.callVersion != wire.ProjectVersion {
		return nil, errUnknownCall
	}
	id, _ := row["id"].(map[string]any)
	body, _ := row["body"].(map[string]any)
	sig, ok := body["signature"].(map[string]any)
	if !ok || id["id"] != p.Command.Target || !supportedResults(sig) {
		return nil, errUnknownCall
	}
	if e.kind == "problem" {
		return e, nil
	}
	if method == "GET" {
		if e.metadata, ok = b.reply.headers(h); !ok {
			return nil, errUnknownCall
		}
	} else if !b.reply.check(e.metadata) {
		return nil, errUnknownCall
	}
	if e.kind != "success" && e.kind != "failure" {
		return e, nil
	}
	key := "value"
	if e.kind == "failure" {
		key = "error"
	}
	value := e.outcome[key]
	slot, declared := sig[e.kind]
	if !declared {
		if e.kind == "success" && value == nil {
			return e, nil
		}
		return nil, errUnknownCall
	}
	if !b.resultMatches(slot, value) {
		return nil, errUnknownCall
	}
	return e, nil
}

// Check both slots before request construction, including element types
// even when a returned collection might be empty.
func supportedResults(sig map[string]any) bool {
	for _, key := range []string{"success", "failure"} {
		if slot, present := sig[key]; present && !supportedResult(slot, key == "success") {
			return false
		}
	}
	return true
}

func supportedResult(slot any, allowSequence bool) bool {
	schema, _ := slot.(map[string]any)
	switch schema["kind"] {
	case "any", "literal", "never":
		return true
	case "scalar", "ref":
		return resultElement(schema)
	case "array":
		element, _ := schema["element"].(map[string]any)
		return resultElement(element)
	case "sequence":
		return allowSequence && supportedResult(schema["element"], false)
	case "union":
		options, _ := schema["options"].([]any)
		for _, option := range options {
			if !supportedResult(option, false) {
				return false
			}
		}
		return len(options) > 0
	}
	return false
}

func resultElement(schema map[string]any) bool {
	if schema["kind"] == "ref" {
		_, targeted := schema["to"]
		return !targeted
	}
	if schema["kind"] == "scalar" {
		switch schema["of"] {
		case "string":
			rules, _ := schema["constraints"].(map[string]any)
			if raw, present := rules["pattern"]; present {
				pattern, ok := raw.(string)
				return ok && compileScalarPattern(pattern) != nil
			}
			return true
		case "integer", "number", "bool", "bytes":
			return true
		}
	}
	return false
}

// Operate only on supported, schema-checked slots. Reuse argument checks
// without accepting shorthand, inserting defaults or rewriting the reply.
func (b Binding) resultMatches(slot, value any) bool {
	schema, _ := slot.(map[string]any)
	switch schema["kind"] {
	case "any":
		return true
	case "literal":
		return sameJSON(schema["value"], value)
	case "sequence":
		items, ok := value.([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			if !b.resultMatches(schema["element"], item) {
				return false
			}
		}
		return true
	case "union":
		options, _ := schema["options"].([]any)
		for _, option := range options {
			if b.resultMatches(option, value) {
				return true
			}
		}
	case "scalar", "ref", "array":
		_, ok := b.decodeTypedValue(schema, value)
		return ok
	}
	return false
}
