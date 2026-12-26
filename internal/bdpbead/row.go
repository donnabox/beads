package bdpbead

import (
	"bytes"
	"encoding/json"
	"fmt"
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

func fitsV1Title(text string) bool { return len(text) > 0 && len(text) <= 500 }

func (r *Registry) publicPath(name string) bool {
	root, _, _ := strings.Cut(name, "/")
	for part := range strings.SplitSeq(name, "/") {
		if part == "-" {
			return false
		}
	}
	return utf8.ValidString(name) && !strings.ContainsAny(name, "\x00\r\n") && validPath(name) && ((r.protocolIDs && !strings.Contains(name, "@")) || (!r.protocolIDs && root != "sys" && root != "bdp"))
}
func (r *Registry) Decode(row *types.Issue) (Bead, error) {
	if row == nil || row.IssueType != Marker {
		return Bead{}, fmt.Errorf("expected generic bead")
	}
	invalid := func() (Bead, error) { return Bead{}, fmt.Errorf("invalid private bead data for %s", row.ID) }
	md, e, err := r.privateData(row.Metadata)
	if err != nil || !utf8.ValidString(row.Title) || !utf8.ValidString(row.Description) {
		return invalid()
	}
	if e.CommentOrder != 0 {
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

func (r *Registry) privateData(raw []byte) (Object, envelope, error) {
	var md, fields Object
	var e envelope
	if UniqueJSON(raw) && json.Unmarshal(raw, &md) == nil && json.Unmarshal(md[privateKey], &fields) == nil && (len(fields) == 7 || len(fields) == 8 && fields["commentOrder"] != nil) {
		for _, name := range []string{"id", "type", "authority", "titleState", "bodyState", "properties", "v"} {
			if fields[name] == nil {
				return nil, e, fmt.Errorf("missing private field %s", name)
			}
		}
		if json.Unmarshal(md[privateKey], &e) == nil && (len(fields) == 7 || e.CommentOrder > 0 && e.Type == "Comment") && e.V == 1 && r.publicPath(e.ID) && e.Properties != nil {
			delete(md, privateKey)
			return md, e, nil
		}
	}
	return nil, e, fmt.Errorf("invalid private metadata")
}
