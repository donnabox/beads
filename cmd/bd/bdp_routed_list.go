package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// routedListParams is the one list request for req: its filter, its order,
// its page size, and the selector where the service takes one.
func routedListParams(req bdproute.Request) wire.ListParams {
	params := wire.ListParams{Limit: req.Limit}
	params.Where, _ = json.Marshal(req.Where)
	if len(req.Sort) > 0 {
		params.Sort, _ = json.Marshal(req.Sort)
	}
	selector := map[string][]string{}
	if len(req.Omit) > 0 && !req.OmitHere {
		selector["omit"] = req.Omit
	}
	if len(req.Expand) > 0 {
		selector["expand"] = req.Expand
	}
	if len(selector) > 0 {
		params.Select, _ = json.Marshal(selector)
	}
	return params
}

// routedOmit returns page with the members the pointers name left out of
// each of its items. It is what a selector's omit does, done by bd on the
// answer of a service that takes no selector on list. A pointer names a
// member of one resource (/body/notes); nothing else in the page changes,
// and the members that stay keep their order.
func routedOmit(page json.RawMessage, pointers []string) (json.RawMessage, error) {
	drop := map[string]bool{}
	for _, p := range pointers {
		drop["/items/*"+p] = true
	}
	dec := json.NewDecoder(bytes.NewReader(page))
	dec.UseNumber()
	var out bytes.Buffer
	if err := routedCopyValue(dec, &out, "", drop); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("the answer is more than one JSON value")
	}
	return out.Bytes(), nil
}

// routedCopyValue copies the next value of dec to out, leaving out each
// object member whose path is in drop. A path is a JSON Pointer in which
// every array index is written "*".
func routedCopyValue(dec *json.Decoder, out *bytes.Buffer, path string, drop map[string]bool) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return routedWriteScalar(out, tok)
	}
	out.WriteString(delim.String())
	first := true
	for dec.More() {
		at := path + "/*"
		if delim == '{' {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			at = path + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(name)
			if drop[at] {
				var skipped json.RawMessage
				if err := dec.Decode(&skipped); err != nil {
					return err
				}
				continue
			}
			if !first {
				out.WriteByte(',')
			}
			if err := routedWriteScalar(out, name); err != nil {
				return err
			}
			out.WriteByte(':')
		} else if !first {
			out.WriteByte(',')
		}
		first = false
		if err := routedCopyValue(dec, out, at, drop); err != nil {
			return err
		}
	}
	end, err := dec.Token()
	if err != nil {
		return err
	}
	out.WriteString(end.(json.Delim).String())
	return nil
}

// routedWriteScalar writes one scalar as JSON, a string as the service
// spelled its characters (no HTML escaping).
func routedWriteScalar(out *bytes.Buffer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	out.Write(bytes.TrimRight(buf.Bytes(), "\n"))
	return nil
}
