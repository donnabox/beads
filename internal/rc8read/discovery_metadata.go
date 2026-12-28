package rc8read

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// RequestMetadata preserves number tokens and distinguishes omission from null.
type RequestMetadata map[string]any

func ParseRequestMetadata(raw string) (RequestMetadata, error) {
	data := []byte(raw)
	m := unpack(data)
	if m == nil || !bdpbead.UniqueJSON(data) {
		return nil, errors.New("expected one JSON object with unique keys")
	}
	for k := range m {
		if strings.EqualFold(k, "outputMode") {
			return nil, errors.New("reserved metadata key")
		}
	}
	return m, nil
}

type scalarRule func(any) bool

func metadataType(t object) scalarRule {
	switch t["kind"] {
	case "scalar":
		if _, ok := t["constraints"]; ok {
			return nil
		}
		switch t["of"] {
		case "string":
			return func(v any) bool { _, ok := v.(string); return ok }
		case "bool":
			return func(v any) bool { _, ok := v.(bool); return ok }
		case "number":
			return func(v any) bool { _, ok := v.(json.Number); return ok }
		case "integer":
			return func(v any) bool { k, err := keyFor(v, true); return err == nil && k.num != nil && k.num.IsInt() }
		}
	case "union":
		options, _ := t["options"].([]any)
		nullable := false
		var rule scalarRule
		enum := map[string]bool{}
		for _, item := range options {
			opt := obj(item)
			switch opt["kind"] {
			case "literal":
				if opt["value"] == nil {
					if nullable {
						return nil
					}
					nullable = true
					continue
				}
				key, ok := opt["value"].(string)
				if !ok || enum[key] {
					return nil
				}
				enum[key] = true
			case "scalar":
				if rule != nil {
					return nil
				}
				rule = metadataType(opt)
				if rule == nil {
					return nil
				}
			default:
				return nil
			}
		}
		if (rule != nil) == (len(enum) > 0) {
			return nil
		}
		return func(v any) bool {
			if v == nil {
				return nullable
			}
			if rule != nil {
				return rule(v)
			}
			key, ok := v.(string)
			return ok && enum[key]
		}
	}
	return nil
}

var fieldName = regexp.MustCompile("^[A-Za-z][A-Za-z0-9-]*$")

type metadataField struct {
	name     string
	required bool
	valid    scalarRule
}

// DiscoveryFields is derived only from the checked Capabilities document.
type DiscoveryFields struct {
	request, reply map[string]metadataField
}

func DiscoveryPolicy(caps []byte) (DiscoveryFields, error) {
	var p DiscoveryFields
	doc := unpack(caps)
	for _, side := range []string{"requestMetadata", "replyMetadata"} {
		list, _ := doc[side].([]any)
		fields := make(map[string]metadataField)
		for _, item := range list {
			d := obj(item)
			name := str(d["name"])
			key := strings.ToLower(name)
			rule := metadataType(obj(d["type"]))
			if !fieldName.MatchString(name) || key == "outputmode" || fields[key].valid != nil || rule == nil {
				return p, errors.New("invalid or unsupported service metadata declaration")
			}
			if v, ok := d["default"]; ok && (side == "replyMetadata" || !rule(v)) {
				return p, errors.New("invalid service metadata default")
			}
			// Required values with defaults are supplied by the service.
			_, defaulted := d["default"]
			fields[key] = metadataField{name, d["required"] == true && !defaulted, rule}
		}
		if side == "requestMetadata" {
			p.request = fields
		} else {
			p.reply = fields
		}
	}
	return p, nil
}

func asciiJSON(value any) string {
	var b strings.Builder
	for _, r := range string(encode(value)) {
		if r < 127 {
			b.WriteRune(r)
			continue
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, "\\u%04x", unit)
		}
	}
	return b.String()
}

// Bootstrap waives missing required values. Defaults belong to the service.
func (p DiscoveryFields) Headers(values RequestMetadata) (http.Header, error) {
	headers := make(http.Header)
	extra := object{}
	for name, v := range values {
		f, ok := p.request[strings.ToLower(name)]
		if !ok || name != f.name {
			extra[name] = v
			continue
		}
		if !f.valid(v) {
			return nil, fmt.Errorf("invalid metadata value for %s", name)
		}
		headers.Set("BDP-Meta-"+name, asciiJSON(v))
	}
	if len(extra) != 0 {
		headers.Set("BDP-Request-Metadata", asciiJSON(extra))
	}
	return headers, nil
}

func (p DiscoveryFields) CheckReply(h http.Header) error {
	for _, f := range p.reply {
		values := h.Values("BDP-Meta-" + f.name)
		if len(values) == 0 && !f.required {
			continue
		}
		if len(values) != 1 {
			return errors.New("missing or repeated reply metadata")
		}
		raw := []byte(values[0])
		if bytes.IndexFunc(raw, func(r rune) bool { return r > 126 }) >= 0 || !json.Valid(raw) {
			return errors.New("invalid reply metadata encoding")
		}
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&v) != nil || !f.valid(v) {
			return errors.New("invalid reply metadata type")
		}
	}
	return nil
}

// SameMetadataPolicy refuses a changed binding between bootstrap and the
// requested scope reads, without relying on object key order.
func SameMetadataPolicy(a, b []byte) bool {
	old, next := unpack(a), unpack(b)
	for _, key := range []string{"requestMetadata", "replyMetadata"} {
		if !bytes.Equal(encode(old[key]), encode(next[key])) {
			return false
		}
	}
	return true
}
