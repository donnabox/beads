package bdpreflect

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"
)

// DecodeArgv converts ordinary inputs and CLI defaults. Service defaults stay absent.
// A value codec is not a permission to dispatch an operation.
func (cmd Command) DecodeArgv(args []string, reserved ...string) (map[string]any, error) {
	return cmd.DecodeSources(args, nil, nil, reserved...)
}

// DecodeSources accepts declared string file inputs via a caller-supplied
// reader. A non-nil stdin explicitly selects the sole declared stdin input.
// Readers own size limits. A file path is literal, including "-".
func (cmd Command) DecodeSources(args []string, readFile func(string) (string, error), stdin func() (string, error), reserved ...string) (map[string]any, error) {
	plan, err := cmd.Parameters(reserved...)
	if err != nil {
		return nil, err
	}
	sources := map[string]string{}
	raw, err := bindTokens(plan, args, reserved, sources, stdin != nil)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(raw))
	checkedEncoding := false
	for _, p := range plan {
		tokens, present := raw[p.Name]
		if !present {
			if p.cliDefault {
				// The JSON decoder would silently replace malformed surrogate escapes.
				if !checkedEncoding {
					if !utf8.Valid(cmd.Binding.Operation) || !json.Valid(cmd.Binding.Operation) || !pairedEscapes(string(cmd.Binding.Operation)) {
						return nil, fmt.Errorf("invalid CLI default encoding")
					}
					checkedEncoding = true
				}
				value, ok := cmd.Binding.decodeTypedValue(p.schema, p.defaultValue)
				if !ok {
					return nil, fmt.Errorf("invalid or unsupported CLI default for %q", p.Name)
				}
				out[p.Name] = value
			}
			continue
		}
		if path, fromSource := sources[p.Name]; fromSource {
			if p.schema["kind"] != "scalar" || p.schema["of"] != "string" || path != "" && readFile == nil {
				return nil, fmt.Errorf("unsupported source for %q", p.Name)
			}
			continue
		}
		value, ok := cmd.Binding.decodeInput(p.schema, tokens)
		if !ok {
			return nil, fmt.Errorf("invalid or unsupported input for %q", p.Name)
		}
		out[p.Name] = value
	}
	// Check all inline values and source declarations before any I/O.
	for _, p := range plan {
		path, found := sources[p.Name]
		if !found {
			continue
		}
		var text string
		if path == "" {
			text, err = stdin()
		} else {
			text, err = readFile(path)
		}
		if err != nil {
			return nil, fmt.Errorf("read input %q: %w", p.Name, err)
		}
		value, ok := cmd.Binding.decodeInput(p.schema, []string{text})
		if !ok {
			return nil, fmt.Errorf("invalid source input for %q", p.Name)
		}
		out[p.Name] = value
	}
	return out, nil
}

func (b Binding) decodeInput(schema map[string]any, tokens []string) (any, bool) {
	if schema["kind"] != "array" {
		if len(tokens) != 1 {
			return nil, false
		}
		value, _, ok := b.decodeElement(schema, tokens[0])
		return value, ok
	}
	unique := false
	rules, _ := schema["constraints"].(map[string]any)
	for key, limit := range rules {
		switch key {
		case "minItems", "maxItems":
			if !withinSize(len(tokens), limit, key == "minItems") {
				return nil, false
			}
		case "uniqueItems":
			var ok bool
			if unique, ok = limit.(bool); !ok {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	element, _ := schema["element"].(map[string]any)
	values := make([]any, 0, len(tokens))
	seen := map[string]bool{}
	for _, token := range tokens {
		v, key, ok := b.decodeElement(element, token)
		if !ok || unique && seen[key] {
			return nil, false
		}
		if unique {
			seen[key] = true
		}
		values = append(values, v)
	}
	return values, true
}

// Use exact rationals for comparisons without rewriting the wire number.
func rational(v any) (*big.Rat, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return nil, false
	}
	return new(big.Rat).SetString(n.String())
}

func withinSize(size int, limit any, minimum bool) bool {
	n, ok := rational(limit)
	if !ok || !n.IsInt() || n.Sign() < 0 {
		return false
	}
	cmp := big.NewInt(int64(size)).Cmp(n.Num())
	return minimum && cmp >= 0 || !minimum && cmp <= 0
}

func matchesNumber(n *big.Rat, rules map[string]any) bool {
	for key, value := range rules {
		if key == "format" {
			continue
		}
		bound, ok := rational(value)
		if !ok {
			return false
		}
		cmp := n.Cmp(bound)
		switch key {
		case "minimum":
			ok = cmp >= 0
		case "maximum":
			ok = cmp <= 0
		case "exclusiveMinimum":
			ok = cmp > 0
		case "exclusiveMaximum":
			ok = cmp < 0
		case "multipleOf":
			ok = bound.Sign() > 0 && new(big.Rat).Quo(n, bound).IsInt()
		default:
			return false
		}
		if !ok {
			return false
		}
	}
	return true
}

// The comparison key is local to a homogeneous scalar array.
func decodeScalar(schema map[string]any, token string) (any, string, bool) {
	if schema["kind"] != "scalar" || !utf8.ValidString(token) {
		return nil, "", false
	}
	rules, _ := schema["constraints"].(map[string]any)
	// Model treats format as an annotation, never an assertion.
	_, annotated := rules["format"]
	unconstrained := len(rules) == 0 || len(rules) == 1 && annotated
	switch schema["of"] {
	case "integer", "number":
		if token == "" || strings.TrimSpace(token) != token || !json.Valid([]byte(token)) {
			return nil, "", false
		}
		value := json.Number(token)
		n, ok := rational(value)
		if !ok || schema["of"] == "integer" && !n.IsInt() || !matchesNumber(n, rules) {
			return nil, "", false
		}
		return value, n.RatString(), true
	case "bool":
		return token == "true", token, unconstrained && (token == "true" || token == "false")
	case "bytes":
		data, err := base64.StdEncoding.Strict().DecodeString(token)
		return token, token, unconstrained && err == nil && base64.StdEncoding.EncodeToString(data) == token
	case "string":
		for key, limit := range rules {
			switch key {
			case "format":
				continue
			case "minLength", "maxLength":
				if !withinSize(utf8.RuneCountInString(token), limit, key == "minLength") {
					return nil, "", false
				}
			case "pattern":
				pattern, ok := limit.(string)
				if !ok {
					return nil, "", false
				}
				if re := compileScalarPattern(pattern); re == nil || !re.MatchString(token) {
					return nil, "", false
				}
			default:
				return nil, "", false
			}
		}
		return token, token, true
	}
	return nil, "", false
}

// RE2 can treat a malformed repeat as literal text. Only admit shared
// decimal spellings, leaving range and repetition limits to the compiler.
var scalarRepeat = regexp.MustCompile(`^\{(0|[1-9][0-9]{0,3})(,(0|[1-9][0-9]{0,3})?)?\}`)

// compileScalarPattern accepts a bounded subset of ECMA-262 patterns. Keep
// literal characters, groups, anchors, repetition and simple classes.
// Translate dot and whitespace explicitly. Decline unsupported escapes
// and group extensions rather than interpreting them as Go syntax.
func compileScalarPattern(pattern string) *regexp.Regexp {
	const spaces = "\t\n\v\f\r \u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"
	var out strings.Builder
	repeatEnd := -1
	class, escape := false, false
	for i, ch := range pattern {
		if escape {
			escape = false
			switch ch {
			case 's', 'S':
				if class {
					return nil
				}
				out.WriteByte('[')
				if ch == 'S' {
					out.WriteByte('^')
				}
				out.WriteString(spaces)
				out.WriteByte(']')
			case '/':
				out.WriteByte('/')
			default:
				if !strings.ContainsRune(`dDwWnrtfv^$\.*+?()[]{}|-`, ch) {
					return nil
				}
				out.WriteByte('\\')
				out.WriteRune(ch)
			}
			continue
		}
		switch ch {
		case '\\':
			escape = true
			continue
		case '{':
			if !class {
				repeat := scalarRepeat.FindString(pattern[i:])
				if repeat == "" {
					return nil
				}
				repeatEnd = i + len(repeat) - 1
			}
		case '}':
			if !class && i != repeatEnd {
				return nil
			}
		case '[':
			if class || strings.HasPrefix(pattern[i:], "[]") || strings.HasPrefix(pattern[i:], "[^]") {
				return nil
			}
			class = true
		case ']':
			if !class {
				return nil
			}
			class = false
		case '(':
			if !class && strings.HasPrefix(pattern[i:], "(?") {
				return nil
			}
		case '.':
			if !class {
				out.WriteString("[^\r\n\u2028\u2029]")
				continue
			}
		}
		out.WriteRune(ch)
	}
	if class || escape {
		return nil
	}
	re, err := regexp.Compile(out.String())
	if err != nil {
		return nil
	}
	return re
}

// CLI defaults and results are already JSON values. Reuse the normal constraints and
// scope checks, but never coerce strings to numbers or reference shorthand.
// Each array element is independent, with no CSV parsing.
func (b Binding) decodeTypedValue(schema map[string]any, raw any) (any, bool) {
	values := []any{raw}
	if schema["kind"] == "array" {
		var ok bool
		values, ok = raw.([]any)
		if !ok {
			return nil, false
		}
	}
	tokens := make([]string, len(values))
	for i, v := range values {
		if text, ok := v.(string); ok {
			tokens[i] = text
			continue
		}
		data, err := json.Marshal(v)
		if err != nil {
			return nil, false
		}
		tokens[i] = string(data)
	}
	value, ok := b.decodeInput(schema, tokens)
	return value, ok && sameJSON(raw, value)
}
