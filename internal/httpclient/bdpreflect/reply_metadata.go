package bdpreflect

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

type metadataRules map[string]map[string]any

var metadataName = regexp.MustCompile("^[a-zA-Z][a-zA-Z0-9-]*$")

func checkReplyDeclarations(rows []any) (metadataRules, error) {
	return metadataDeclarations(rows, false)
}

func metadataDeclarations(rows []any, request bool) (metadataRules, error) {
	set, err := schemas()
	if err != nil {
		return nil, err
	}
	rules := metadataRules{}
	for i, raw := range rows {
		p, _ := raw.(map[string]any)
		name, _ := p["name"].(string)
		key := strings.ToLower(name)
		_, hasDefault := p["default"]
		typ, _ := p["type"].(map[string]any)
		if set["model.ParameterDeclaration"].Validate(raw) != nil || !metadataName.MatchString(name) || key == "outputmode" || rules[key] != nil || !metadataType(typ) || (hasDefault && (!request || !(Binding{}).resultMatches(typ, p["default"]))) {
			return nil, fmt.Errorf("invalid metadata declaration %d", i+1)
		}
		rules[key] = p
	}
	return rules, nil
}

// Accept a scalar or string enumeration, optionally with a null arm.
func metadataType(t map[string]any) bool {
	if t["kind"] == "scalar" {
		return t["of"] != "bytes" && resultElement(t) && metadataConstraints(t)
	}
	if t["kind"] != "union" {
		return false
	}
	options, _ := t["options"].([]any)
	scalar, nullable := false, false
	literals := 0
	for _, raw := range options {
		opt, _ := raw.(map[string]any)
		switch opt["kind"] {
		case "scalar":
			if scalar || !metadataType(opt) {
				return false
			}
			scalar = true
		case "literal":
			if opt["value"] == nil {
				if nullable {
					return false
				}
				nullable = true
				continue
			}
			if _, ok := opt["value"].(string); !ok {
				return false
			}
			literals++
		default:
			return false
		}
	}
	return scalar && nullable && literals == 0 || !scalar && literals > 0
}

func (rules metadataRules) check(values map[string]any) bool {
	return rules.validate(values, false)
}

func (rules metadataRules) validate(values map[string]any, bootstrap bool) bool {
	for key := range values {
		if strings.EqualFold(key, "outputMode") {
			return false
		}
	}
	for _, decl := range rules {
		name, _ := decl["name"].(string)
		v, ok := values[name]
		if !ok {
			if _, def := decl["default"]; !bootstrap && decl["required"] == true && !def {
				return false
			}
			continue
		}
		if !(Binding{}).resultMatches(decl["type"], v) {
			return false
		}
	}
	return true
}

func (rules metadataRules) headers(h http.Header) (map[string]any, bool) {
	out := map[string]any{}
	for key, fields := range h {
		name, meta := strings.CutPrefix(strings.ToLower(key), "bdp-meta-")
		if !meta {
			continue
		}
		if !metadataName.MatchString(name) || len(fields) != 1 {
			return nil, false
		}
		if decl := rules[name]; decl != nil {
			name, _ = decl["name"].(string)
		}
		if _, dup := out[name]; dup {
			return nil, false
		}
		raw := fields[0]
		for i := 0; i < len(raw); i++ {
			if raw[i] >= 128 {
				return nil, false
			}
		}
		if !wire.ValidProjectJSON([]byte(raw)) {
			return nil, false
		}
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		v, err := dec.Token()
		if _, container := v.(json.Delim); err != nil || container {
			return nil, false
		}
		out[name] = v
	}
	return out, rules.check(out)
}

// Validate even optional declarations before any value is available.
// Compare every applicable bound pair without rounding JSON numbers.
func metadataConstraints(t map[string]any) bool {
	rules, _ := t["constraints"].(map[string]any)
	numeric := t["of"] == "integer" || t["of"] == "number"
	for key, v := range rules {
		switch key {
		case "format": // annotation
		case "pattern":
			if t["of"] != "string" {
				return false
			}
		case "minLength", "maxLength":
			n, ok := rational(v)
			if t["of"] != "string" || !ok || !n.IsInt() || n.Sign() < 0 {
				return false
			}
		case "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf":
			n, ok := rational(v)
			if !numeric || !ok || key == "multipleOf" && n.Sign() <= 0 {
				return false
			}
		default:
			return false
		}
	}
	for _, lower := range []string{"minimum", "exclusiveMinimum", "minLength"} {
		lo, ok := rational(rules[lower])
		if !ok {
			continue
		}
		for _, upper := range []string{"maximum", "exclusiveMaximum", "maxLength"} {
			hi, ok := rational(rules[upper])
			if !ok {
				continue
			}
			cmp := lo.Cmp(hi)
			if cmp > 0 || cmp == 0 && (lower == "exclusiveMinimum" || upper == "exclusiveMaximum") {
				return false
			}
		}
	}
	return true
}

func discoveryValidator(rows []any) (func(http.Header) bool, error) {
	rules, err := checkReplyDeclarations(rows)
	if err != nil {
		return nil, err
	}
	return func(h http.Header) bool { _, ok := rules.headers(h); return ok }, nil
}
