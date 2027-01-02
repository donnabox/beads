package bdpreflect

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// A reference is argument data. Only accept local ResourceRefs in this
// adapter. A targeted Ref needs separate membership evidence.
func (b Binding) decodeElement(schema map[string]any, token string) (any, string, bool) {
	if schema["kind"] != "ref" {
		return decodeScalar(schema, token)
	}
	if _, targeted := schema["to"]; targeted || !utf8.ValidString(token) || b.localScope == "" {
		return nil, "", false
	}
	var ref map[string]any
	if strings.HasPrefix(strings.TrimLeft(token, " \r\t\n"), "{") {
		ref = explicitReference(token)
	} else {
		id, rev, pinned := strings.Cut(token, "@")
		ref = map[string]any{"id": id}
		if pinned {
			ref["rev"] = rev
		}
	}
	id, _ := ref["id"].(string)
	if !wire.ValidProjectBoundary(id) {
		return nil, "", false
	}
	if scope := ref["scope"]; scope != nil && scope != b.localScope {
		return nil, "", false
	}
	rev, _ := ref["rev"].(string)
	if _, set := ref["rev"]; set && (!b.versioned || rev == "") {
		return nil, "", false
	}
	// All accepted scopes resolve to this mount. Preserve explicit scope
	// presence on the wire; only the uniqueness comparison normalizes it.
	key := id
	if rev != "" {
		key += "@" + rev
	}
	return ref, key, true
}

func explicitReference(token string) map[string]any {
	if !json.Valid([]byte(token)) || !pairedEscapes(token) {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(token))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil
	}
	ref := map[string]any{}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return nil
		}
		key, _ := name.(string)
		if key != "id" && key != "rev" && key != "scope" {
			return nil
		}
		if _, seen := ref[key]; seen {
			return nil
		}
		v, err := dec.Token()
		if err != nil {
			return nil
		}
		if _, ok := v.(string); !ok && v != nil {
			return nil
		}
		ref[key] = v
	}
	return ref
}

// json.Valid checks escape syntax but encoding/json silently substitutes
// U+FFFD for an unpaired surrogate, which would change the reference.
func pairedEscapes(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			continue
		}
		i++
		if s[i] != 'u' {
			continue
		}
		code, _ := strconv.ParseUint(s[i+1:i+5], 16, 16)
		i += 4
		if code < 0xd800 || code > 0xdfff {
			continue
		}
		if code >= 0xdc00 || !strings.HasPrefix(s[i+1:], "\\u") {
			return false
		}
		low, _ := strconv.ParseUint(s[i+3:i+7], 16, 16)
		if low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}
