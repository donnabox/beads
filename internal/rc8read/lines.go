package rc8read

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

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
		n, ok := changeOrdinal(base, line, epoch, after, versioned)
		if !ok {
			return false
		}
		after = n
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

func changeOrdinal(base string, line []byte, epoch string, after uint64, versioned bool) (uint64, bool) {
	event := unpack(line)
	if !bdpbead.UniqueJSON(line) || event["epoch"] != epoch || !conforms("ChangeEvent", event) {
		return 0, false
	}
	token, ok := event["ordinal"].(json.Number)
	n, err := strconv.ParseUint(string(token), 10, 64)
	if !ok || err != nil || n <= after {
		return 0, false
	}

	switch event["kind"] {
	case "created", "updated", "deleted":
		if !checkEventSubject(base, event, versioned) {
			return 0, false
		}
	}
	return n, true
}

type followOptions struct {
	epoch, resume string
	after, limit  uint64
}

func planFollow(op, format string, args []string) (wireCommand, error) {
	var zero wireCommand
	if format != "" && format != "sse" {
		return zero, usage81
	}
	if len(args) > 0 && args[0] == "--follow" {
		args = args[1:]
	}
	f := new(followOptions)
	var q []string
	seen := map[string]bool{}
	for len(args) > 0 {
		if len(args) < 2 || seen[args[0]] {
			return zero, usage81
		}
		k, v := args[0], args[1]
		seen[k] = true
		args = args[2:]
		switch k {
		case "--resume":
			epoch, pos, ok := strings.Cut(v, ":")
			n, err := strconv.ParseUint(pos, 10, 64)
			if !ok || !validEpoch.MatchString(epoch) || err != nil {
				return zero, usage81
			}
			f.resume, f.epoch, f.after = v, epoch, n
		case "--epoch":
			if !validEpoch.MatchString(v) {
				return zero, usage81
			}
			f.epoch = v
		case "--after", "--limit":
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return zero, usage81
			}
			if k == "--limit" {
				if n == 0 {
					return zero, usage81
				}
				f.limit = n
			} else {
				f.after = n
			}
		default:
			return zero, usage81
		}
		if k != "--resume" {
			q = append(q, k[2:]+"="+v)
		}
	}
	if f.resume != "" && (seen["--epoch"] || seen["--after"]) || f.after > 0 && f.epoch == "" {
		return zero, usage81
	}
	path := "-/changes"
	if len(q) > 0 {
		path += "?" + strings.Join(q, "&")
	}
	return wireCommand{op: op, method: "GET", media: eventMedia, path: path, follow: f}, nil
}

// Only a blank line commits a frame to the output. The caller owns any
// durable checkpoint and explicitly chooses whether and where to reconnect.
func (f *followOptions) consume(base string, res *http.Response, out io.Writer, versioned bool) error {
	epoch := res.Header.Get("BDP-Change-Epoch")
	if len(res.Header.Values("BDP-Change-Epoch")) != 1 || !validEpoch.MatchString(epoch) || f.epoch != "" && epoch != f.epoch {
		return invalidReply
	}
	const bound = 16 << 20
	scanner := bufio.NewScanner(res.Body)
	scanner.Buffer(nil, bound)
	var frame, data bytes.Buffer
	var id string
	var count uint64
	after := f.after
	for scanner.Scan() {
		line := scanner.Text()
		if !utf8.ValidString(line) || frame.Len()+len(line)+1 > bound {
			return invalidReply
		}
		frame.WriteString(line)
		frame.WriteByte('\n')
		if line != "" {
			if strings.HasPrefix(line, ":") {
				continue
			}
			key, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch key {
			case "id":
				if id != "" || value == "" {
					return invalidReply
				}
				id = value
			case "data":
				data.WriteString(value)
				data.WriteByte('\n')
			case "event":
				if value != "message" && value != "" {
					return invalidReply
				}
			default:
				return invalidReply
			}
			continue
		}
		if data.Len() == 0 && id == "" {
			frame.Reset()
			continue
		}
		n, ok := changeOrdinal(base, data.Bytes(), epoch, after, versioned)
		if !ok || id != epoch+":"+strconv.FormatUint(n, 10) {
			return invalidReply
		}
		if _, err := out.Write(frame.Bytes()); err != nil {
			return err
		}
		count++
		if count == f.limit {
			return nil
		}
		after = n
		id = ""
		frame.Reset()
		data.Reset()
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("Changes interrupted: %w", err)
	}
	return fmt.Errorf("Changes interrupted: %w", io.ErrUnexpectedEOF)
}
