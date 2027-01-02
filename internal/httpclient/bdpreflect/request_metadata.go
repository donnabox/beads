package bdpreflect

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf16"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// requestFields encodes one explicit JSON object for the selected scope.
// Only GETs of the root, capabilities and descriptor indexes waive absence.
// POST Call carries the returned body alongside the mirrors. Raw Import
// uses the same fields as a non-bootstrap GET.
func requestFields(rows []any, raw json.RawMessage, bootstrap, postCall bool) (http.Header, json.RawMessage, error) {
	rules, err := metadataDeclarations(rows, true)
	if err != nil {
		return nil, nil, err
	}
	invalid := errors.New("invalid request metadata")
	values := map[string]any{}
	if raw != nil {
		var ok bool
		values, ok = wire.ProjectObject(raw)
		if !ok {
			return nil, nil, invalid
		}
	}
	if bootstrap && postCall {
		return nil, nil, invalid
	}
	if !rules.validate(values, bootstrap) {
		return nil, nil, invalid
	}
	h := http.Header{}
	extra := map[string]any{}
	for key, v := range values {
		decl := rules[strings.ToLower(key)]
		if decl == nil || decl["name"] != key {
			extra[key] = v
			continue
		}
		field, e := asciiField(v)
		if e != nil {
			return nil, nil, invalid
		}
		h.Set("BDP-Meta-"+key, field)
	}
	if postCall {
		return h, append(json.RawMessage(nil), raw...), nil
	}
	if len(extra) > 0 {
		field, e := asciiField(extra)
		if e != nil {
			return nil, nil, invalid
		}
		h.Set("BDP-Request-Metadata", field)
	}
	return h, nil, nil
}

func asciiField(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, r := range string(data) {
		switch {
		case r < 127:
			out.WriteRune(r)
		case r <= 0xffff:
			fmt.Fprintf(&out, "\\u%04x", r)
		default:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&out, "\\u%04x\\u%04x", hi, lo)
		}
	}
	return out.String(), nil
}
