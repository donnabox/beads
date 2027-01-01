package rc8read

import (
	"bytes"
	"encoding/json"
	"io"
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/bdpbead"
	"gopkg.in/yaml.v3"
)

// IndexFrontMatter extracts the authorized structured value. The caller
// validates the complete inventory and retains the original bytes for pipes.
func IndexFrontMatter(raw []byte) ([]byte, bool) {
	if !utf8.Valid(raw) || !bytes.HasPrefix(raw, []byte("---\n")) {
		return nil, false
	}
	start := raw[4:]
	for rest := start; len(rest) > 0; {
		line, tail, ok := bytes.Cut(rest, []byte{'\n'})
		if !ok {
			break
		}
		if bytes.Equal(line, []byte("---")) {
			front := start[:len(start)-len(rest)]
			if json.Valid(front) {
				return front, bdpbead.UniqueJSON(front)
			}
			dec := yaml.NewDecoder(bytes.NewReader(front))
			var doc, extra yaml.Node
			if dec.Decode(&doc) != nil || len(doc.Content) != 1 || dec.Decode(&extra) != io.EOF {
				return nil, false
			}
			// yaml.v3 consumes a leading BOM and treats the YAML line
			// breaks below as a single change of line. Match its coordinates
			// without normalizing the actual data or any quoted scalar.
			source := strings.TrimPrefix(string(front), "\uFEFF")
			source = strings.ReplaceAll(source, "\r\n", "\n")
			source = strings.Map(func(r rune) rune {
				switch r {
				case '\r', '\u0085', '\u2028', '\u2029':
					return '\n'
				}
				return r
			}, source)
			marks := make(map[int][]rune)
			for i, line := range strings.Split(source, "\n") {
				if strings.Contains(line, "!") {
					marks[i+1] = []rune(line)
				}
			}
			value, ok := indexNode(doc.Content[0], marks, 0)
			if !ok {
				return nil, false
			}
			data, err := json.Marshal(value)
			return data, err == nil
		}
		rest = tail
	}
	return nil, false
}

func indexNode(n *yaml.Node, marks map[int][]rune, depth int) (any, bool) {
	if depth > 128 || n.Anchor != "" || n.Style&yaml.TaggedStyle != 0 {
		return nil, false
	}
	// yaml.v3 discards the non-specific ! tag.
	if line := marks[n.Line]; n.Column > 0 && n.Column <= len(line) && line[n.Column-1] == '!' {
		return nil, false
	}
	switch n.Kind {
	case yaml.SequenceNode:
		a := make([]any, len(n.Content))
		for i, child := range n.Content {
			v, ok := indexNode(child, marks, depth+1)
			if !ok {
				return nil, false
			}
			a[i] = v
		}
		return a, true
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			key, ok := indexNode(n.Content[i], marks, depth+1)
			k, text := key.(string)
			if _, dup := m[k]; !ok || !text || dup {
				return nil, false
			}
			v, ok := indexNode(n.Content[i+1], marks, depth+1)
			if !ok {
				return nil, false
			}
			m[k] = v
		}
		return m, true
	case yaml.ScalarNode:
		if n.Style != 0 {
			return n.Value, true
		}
		return indexScalar(n.Value)
	}
	return nil, false
}

// Resolve plain tokens using YAML 1.2 Core rather than yaml.v3's inferred
// timestamp, legacy octal or float types. Never round through float64.
var indexDecimal = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
var indexBaseInteger = regexp.MustCompile(`^0(?:x[0-9a-fA-F]+|o[0-7]+)$`)

func indexScalar(s string) (any, bool) {
	switch s {
	case "", "~", "null", "Null", "NULL":
		return nil, true
	case "true", "True", "TRUE":
		return true, true
	case "false", "False", "FALSE":
		return false, true
	case ".nan", ".NaN", ".NAN", ".inf", ".Inf", ".INF", "+.inf", "+.Inf", "+.INF", "-.inf", "-.Inf", "-.INF":
		return nil, false
	}
	if indexBaseInteger.MatchString(s) {
		i, ok := new(big.Int).SetString(s, 0)
		if !ok {
			return nil, false
		}
		return json.Number(i.String()), true
	}
	if !indexDecimal.MatchString(s) {
		return s, true
	}
	sign := ""
	if s[0] == '-' {
		sign = "-"
	}
	s = strings.TrimLeft(s, "+-")
	exp := ""
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		s, exp = s[:i], s[i:]
	}
	whole, fraction, _ := strings.Cut(s, ".")
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	if fraction != "" {
		whole += "." + fraction
	}
	return json.Number(sign + whole + exp), true
}

// DiscoveryFrontMatter reconstructs only the service descriptor's explicit
// verbatim about extraction. Capabilities prose is never structured input.
func DiscoveryFrontMatter(raw []byte, root bool) ([]byte, bool) {
	front, ok := IndexFrontMatter(raw)
	if !ok {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(front, &fields) != nil || fields == nil {
		return nil, false
	}
	marker, marked := fields["$bdp"]
	if !root {
		return front, !marked
	}
	_, body, found := bytes.Cut(raw[4:], []byte("\n---\n"))
	if !found || fields["about"] != nil {
		return nil, false
	}
	if !marked {
		return front, len(body) == 0
	}
	var binding map[string]string
	if json.Unmarshal(marker, &binding) != nil || len(binding) != 1 || binding["bodyProperty"] != "about" {
		return nil, false
	}
	delete(fields, "$bdp")
	about, err := json.Marshal(string(body))
	if err != nil {
		return nil, false
	}
	fields["about"] = about
	data, err := json.Marshal(fields)
	return data, err == nil
}

// resourceFrontMatter reconstructs one resource, never an ordinary record.
// Only an explicit bodyProperty makes the text after the delimiter data.
func resourceFrontMatter(raw []byte) (object, bool) {
	data, ok := IndexFrontMatter(raw)
	if !ok {
		return nil, false
	}
	fields := unpack(data)
	env := obj(fields["$bdp"])
	if env == nil || str(fields["type"]) == "" {
		return nil, false
	}
	for _, key := range []string{"type", "projection"} {
		if _, has := env[key]; has {
			return nil, false
		}
	}
	env["type"] = fields["type"]
	delete(fields, "type")
	delete(fields, "$bdp")
	literal, hasBody := env["body"]
	omitted, hasOmitted := env["bodyOmitted"]
	escaped, hasFields := env["fields"]
	marker, extract := env["bodyProperty"]
	delete(env, "bodyOmitted")
	delete(env, "fields")
	delete(env, "bodyProperty")
	if hasBody || hasOmitted {
		if hasBody && hasOmitted || hasOmitted && omitted != true || obj(literal) != nil || hasFields || extract || len(fields) != 0 {
			return nil, false
		}
		return env, true
	}
	if hasFields {
		if obj(escaped) == nil {
			return nil, false
		}
		for k, v := range obj(escaped) {
			if k != "type" && k != "$bdp" {
				return nil, false
			}
			fields[k] = v
		}
	}
	if extract {
		key := str(marker)
		_, body, found := bytes.Cut(raw[4:], []byte("\n---\n"))
		if _, exists := fields[key]; exists || !found || !validSegment(key) {
			return nil, false
		}
		fields[key] = string(body)
	}
	env["body"] = fields
	return env, true
}
