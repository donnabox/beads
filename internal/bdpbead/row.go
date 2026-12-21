package bdpbead

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/types"
)

const Marker types.IssueType = "bdp"
const privateKey = "$bdp"

// Object preserves JSON numbers without a float64 intermediate.
type Object map[string]json.RawMessage

// Bead holds the logical value before wire packaging. ID is the public path
// used inside ResourceId, never the store's row key.
type Bead struct {
	ID string `json:"id"`
	TypeRef
	Body     Object `json:"body"`
	Metadata Object `json:"metadata,omitempty"`
}

type envelope struct {
	CommentOrder uint64 `json:"commentOrder,omitempty"`
	ID           string `json:"id"`
	V            int    `json:"v"`
	TypeRef
	TitleState string `json:"titleState"`
	BodyState  string `json:"bodyState"`
	Properties Object `json:"properties"`
}

func slot(f Field, props Object, filler string, title bool) (string, string, error) {
	raw, ok := props[f.Name]
	if f.Name == "" || !ok {
		if f.Required {
			return "", "", fmt.Errorf("missing %s", f.Name)
		}
		return filler, "missing", nil
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		if !f.Nullable {
			return "", "", fmt.Errorf("null %s", f.Name)
		}
		delete(props, f.Name)
		return filler, "null", nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return "", "", fmt.Errorf("expected string for %s: %w", f.Name, err)
	}
	// The v1 metadata codec placed titles above 500 bytes in overflow.
	// Keep that representation stable even though native Issue titles
	// are measured in characters.
	if title && !fitsV1Title(text) {
		return filler, "overflow", nil
	}
	delete(props, f.Name)
	return text, "column", nil
}

func fitsV1Title(text string) bool { return len(text) > 0 && len(text) <= 500 }

func publicPath(name string) bool {
	root, _, _ := strings.Cut(name, "/")
	for part := range strings.SplitSeq(name, "/") {
		if part == "-" {
			return false
		}
	}
	return utf8.ValidString(name) && !strings.ContainsAny(name, "\x00\r\n") && validPath(name) && root != "sys" && root != "bdp"
}

func (r *Registry) Encode(id string, b Bead) (*types.Issue, error) {
	return r.encodeOrdered(id, b, 0)
}
func (r *Registry) encodeOrdered(id string, b Bead, ordinal uint64) (*types.Issue, error) {
	if ordinal != 0 && (b.Type != "Comment" || b.Authority != r.prefixes["annotation"]) {
		return nil, ErrInvalidValue
	}

	c, ok := r.types[b.TypeRef]
	if !publicPath(b.ID) || !ok || c.abstract || b.Body == nil || types.ValidateIssueTitle(id) != nil || strings.Contains(id, "/") || strings.TrimSpace(id) != id || !strings.Contains(id, "-") || id == "-" {
		return nil, fmt.Errorf("invalid bead %q or unavailable concrete type", id)
	}
	if _, exists := b.Metadata[privateKey]; exists {
		return nil, fmt.Errorf("reserved metadata key %s", privateKey)
	}
	for _, obj := range []Object{b.Body, b.Metadata} {
		for k, v := range obj {
			if !utf8.ValidString(k) || !UniqueJSON(v) {
				return nil, fmt.Errorf("invalid or ambiguous JSON property")
			}
		}
	}
	// A value may be valid for a read schema and still be computed.
	for name := range b.Body {
		if field, declared := c.fields[name]; declared && !field.Stored {
			return nil, fmt.Errorf("cannot store computed property %q", name)
		}
	}
	if err := c.validate(b.Body); err != nil {
		return nil, err
	}
	e := envelope{CommentOrder: ordinal, ID: b.ID, V: 1, TypeRef: b.TypeRef, Properties: maps.Clone(b.Body)}
	row := &types.Issue{ID: id, IssueType: Marker, Priority: 2, Status: types.StatusOpen}
	var err error
	row.Title, e.TitleState, err = slot(c.slots[0], e.Properties, id, true)
	if err != nil {
		return nil, err
	}
	row.Description, e.BodyState, err = slot(c.slots[1], e.Properties, "", false)
	if err != nil {
		return nil, err
	}
	md := Object{}
	maps.Copy(md, b.Metadata)
	md[privateKey], err = json.Marshal(e)
	if err != nil {
		return nil, err
	}
	row.Metadata, err = json.Marshal(md)
	return row, err
}

func (r *Registry) Decode(row *types.Issue) (Bead, error) {
	if row == nil || row.IssueType != Marker {
		return Bead{}, fmt.Errorf("expected generic bead")
	}
	invalid := func() (Bead, error) { return Bead{}, fmt.Errorf("invalid private bead data for %s", row.ID) }
	md, e, err := privateData(row.Metadata)
	if err != nil || !utf8.ValidString(row.Title) || !utf8.ValidString(row.Description) {
		return invalid()
	}
	if e.CommentOrder != 0 && e.Authority != r.prefixes["annotation"] {
		return invalid()
	}
	c, ok := r.types[e.TypeRef]
	if !ok || c.abstract {
		return invalid()
	}
	for i, state := range []string{e.TitleState, e.BodyState} {
		f := c.slots[i]
		value, filler := row.Description, ""
		if i == 0 {
			value, filler = row.Title, row.ID
		}
		raw, exists := e.Properties[f.Name]
		if state != "column" && value != filler {
			return invalid()
		}
		if f.Name == "" {
			if state != "missing" {
				return invalid()
			}
			continue
		}
		if exists != (state == "overflow") {
			return invalid()
		}
		switch state {
		case "column":
			if i == 0 && !fitsV1Title(value) {
				return invalid()
			}
			text, err := json.Marshal(value)
			if err != nil {
				return invalid()
			}
			e.Properties[f.Name] = text
		case "null":
			if !f.Nullable {
				return invalid()
			}
			e.Properties[f.Name] = json.RawMessage("null")
		case "missing":
			if f.Required {
				return invalid()
			}
		case "overflow":
			var text string
			if i != 0 || string(bytes.TrimSpace(raw)) == "null" || json.Unmarshal(raw, &text) != nil || fitsV1Title(text) {
				return invalid()
			}
		default:
			return invalid()
		}
	}
	for name := range e.Properties {
		if field, ok := c.fields[name]; ok && !field.Stored {
			return invalid()
		}
	}
	if err := c.validate(e.Properties); err != nil {
		return invalid()
	}
	return Bead{e.ID, e.TypeRef, e.Properties, md}, nil
}

// Markdown receives an already visibility-filtered body, never private metadata.
func (r *Registry) Markdown(id TypeRef, visible Object) (string, error) {
	c, ok := r.types[id]
	if !ok {
		return "", fmt.Errorf("unknown type")
	}
	front := Object{}
	maps.Copy(front, visible)
	take := func(f Field, title bool) (string, error) {
		raw, ok := front[f.Name]
		if f.Name == "" || !ok || string(bytes.TrimSpace(raw)) == "null" {
			return "", nil
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", err
		}
		// A visible title remains in the mapping even when repeated as a heading.
		if !title {
			delete(front, f.Name)
		}
		return value, nil
	}
	title, err := take(c.slots[0], true)
	if err != nil {
		return "", err
	}
	body, err := take(c.slots[1], false)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(front)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString("---\n" + string(data) + "\n---\n")
	if title != "" {
		out.WriteString("# ")
		out.WriteString(MarkdownInline(title))
		if body != "" {
			out.WriteString("\n\n")
		}
	}
	out.WriteString(body)
	return out.String(), nil
}

// UniqueJSON rejects duplicate keys before encoding/json can silently replace an ID,
// a user property or a private envelope. UseNumber keeps large integers exact.
func UniqueJSON(raw []byte) bool {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value func() bool
	value = func() bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			keys := map[string]bool{}
			for dec.More() {
				k, err := dec.Token()
				name, ok := k.(string)
				if err != nil || !ok || keys[name] || !value() {
					return false
				}
				keys[name] = true
			}
		case json.Delim('['):
			for dec.More() {
				if !value() {
					return false
				}
			}
		default:
			return true
		}
		_, err = dec.Token()
		return err == nil
	}
	return value()
}

func privateData(raw []byte) (Object, envelope, error) {
	var md, fields Object
	var e envelope
	if UniqueJSON(raw) && json.Unmarshal(raw, &md) == nil && json.Unmarshal(md[privateKey], &fields) == nil && (len(fields) == 7 || len(fields) == 8 && fields["commentOrder"] != nil) {
		for _, name := range []string{"id", "type", "authority", "titleState", "bodyState", "properties", "v"} {
			if fields[name] == nil {
				return nil, e, fmt.Errorf("missing private field %s", name)
			}
		}
		if json.Unmarshal(md[privateKey], &e) == nil && (len(fields) == 7 || e.CommentOrder > 0 && e.Type == "Comment") && e.V == 1 && publicPath(e.ID) && e.Properties != nil {
			delete(md, privateKey)
			return md, e, nil
		}
	}
	return nil, e, fmt.Errorf("invalid private metadata")
}

// MarkdownInline escapes plain text for a heading or link label.
func MarkdownInline(title string) string {
	var out strings.Builder
	newline := false
	for _, ch := range title {
		if ch == '\n' || ch == '\r' {
			if !newline {
				out.WriteByte(' ')
			}
			newline = true
			continue
		}
		newline = false
		if ch >= '!' && ch <= '/' || ch >= ':' && ch <= '@' || ch >= '[' && ch <= '`' || ch >= '{' && ch <= '~' {
			out.WriteByte('\\')
		}
		out.WriteRune(ch)
	}
	return out.String()
}
