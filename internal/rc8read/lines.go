package rc8read

import (
	"bytes"
	"encoding/json"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// The caller checks response status, version, media type and body size.
// Require explicit HTTP/1 framing even for a zero-event catch-up.
func finiteLines(res *http.Response, data []byte) bool {
	if res.ProtoMajor == 1 {
		chunked := len(res.TransferEncoding) == 1 && res.TransferEncoding[0] == "chunked"
		if res.ContentLength >= 0 {
			if len(res.TransferEncoding) != 0 || res.ContentLength != int64(len(data)) {
				return false
			}
		} else if !chunked {
			return false
		}
	}
	return len(data) == 0 || data[len(data)-1] == '\n'
}

// A final file may carry other links. Split link values only after the
// angle-bracketed destination and outside quoted parameter values.
func finalLinks(fields []string) bool {
	for _, field := range fields {
		for {
			raw, ok := strings.CutPrefix(strings.TrimSpace(field), "<")
			_, tail, end := strings.Cut(raw, ">")
			if !ok || !end {
				return false
			}
			quoted, escape := false, false
			stop := len(tail)
			for i, c := range tail {
				if escape {
					escape = false
					continue
				}
				if c == '\\' && quoted {
					escape = true
					continue
				}
				if c == '"' {
					quoted = !quoted
				}
				if c == ',' && !quoted {
					stop = i
					break
				}
			}
			_, params, err := mime.ParseMediaType("link" + tail[:stop])
			if err != nil || quoted {
				return false
			}
			for _, rel := range strings.Fields(params["rel"]) {
				if strings.EqualFold(rel, "next") {
					return false
				}
			}
			if stop == len(tail) {
				break
			}
			field = tail[stop+1:]
		}
	}
	return true
}

func checkBackup(base string, res *http.Response, data []byte, changes, versioned bool) bool {
	if !finiteLines(res, data) || !finalLinks(res.Header.Values("Link")) || len(data) == 0 {
		return false
	}
	lines := bytes.Split(data[:len(data)-1], []byte("\n"))
	if len(lines) < 2 {
		return false
	}
	seen := map[string]bool{}
	for i, line := range lines {
		row := unpack(line)
		if row == nil || !bdpbead.UniqueJSON(line) || !conforms("ExportRecord", row) {
			return false
		}
		switch i {
		case 0:
			if row["kind"] != "export-begin" || row["scope"] != base || row["history"] == true || str(row["cursor"]) == "" || !validCut(row, changes) {
				return false
			}
		case len(lines) - 1:
			if row["kind"] != "export-end" || row["count"] != json.Number(strconv.Itoa(i-1)) {
				return false
			}
		default:
			id := rowID(row)
			if seen[id] || row["current"] == false || !wholeAt(base, id, "", row, false, versioned) {
				return false
			}
			seen[id] = true
		}
	}
	return true
}

func checkChanges(base string, res *http.Response, data []byte, want string, after uint64, versioned bool) bool {
	epoch := res.Header.Get("BDP-Change-Epoch")
	if !finiteLines(res, data) || len(res.Header.Values("BDP-Change-Epoch")) != 1 || !validEpoch.MatchString(epoch) || want != "" && epoch != want {
		return false
	}
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
		event := unpack(line)
		if !bdpbead.UniqueJSON(line) || event["epoch"] != epoch || !conforms("ChangeEvent", event) {
			return false
		}
		token, ok := event["ordinal"].(json.Number)
		n, err := strconv.ParseUint(string(token), 10, 64)
		if !ok || err != nil || n <= after {
			return false
		}
		after = n
		switch event["kind"] {
		case "created", "updated", "deleted":
			if !checkEventSubject(base, event, versioned) {
				return false
			}
		}
	}
	return true
}

func checkEventSubject(base string, event object, versioned bool) bool {
	subject := obj(event["subject"])
	id, rev := str(subject["id"]), str(subject["rev"])
	_, has := subject["rev"]
	if id == "" || subject["scope"] != nil && subject["scope"] != base || has != versioned || versioned && rev == "" {
		return false
	}
	if event["kind"] == "deleted" {
		return true
	}
	row := obj(event["representation"])
	if event["kind"] == "updated" {
		change := obj(event["content"])
		if change["kind"] == "patch" {
			prior := str(change["base"])
			previous, present := obj(change["provenance"])["previousRevision"]
			return versioned && prior != "" && (!present || previous == prior)
		}
		row = obj(change["representation"])
	}
	return wholeAt(base, id, rev, row, false, versioned)
}
