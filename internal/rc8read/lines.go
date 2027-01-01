package rc8read

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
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
	next, ok := nextLink(fields)
	return ok && next == ""
}

// A history cursor is usable only in the original link context.
func nextLink(fields []string) (string, bool) {
	next := ""
	for _, field := range fields {
		for {
			raw, ok := strings.CutPrefix(strings.TrimSpace(field), "<")
			address, tail, end := strings.Cut(raw, ">")
			if !ok || !end {
				return "", false
			}
			quoted, escape := false, false
			stop := len(tail)
			relSeen := false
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
				if c == ';' && !quoted {
					key, _, _ := strings.Cut(tail[i+1:], "=")
					key = strings.ToLower(strings.TrimSpace(key))
					if strings.HasPrefix(key, "rel*") || key == "rel" && relSeen {
						return "", false
					}
					if key == "rel" {
						relSeen = true
					}
				}
				if c == ',' && !quoted {
					stop = i
					break
				}
			}
			_, params, err := mime.ParseMediaType("link" + tail[:stop])
			if err != nil || quoted {
				return "", false
			}
			for _, rel := range strings.Fields(params["rel"]) {
				if strings.EqualFold(rel, "next") {
					if _, anchor := params["anchor"]; anchor || next != "" || address == "" {
						return "", false
					}
					next = address
				}
			}
			if stop == len(tail) {
				break
			}
			field = tail[stop+1:]
		}
	}
	return next, true
}

func checkBackup(base string, res *http.Response, data []byte, changes, versioned bool) bool {
	if !finiteLines(res, data) || !finalLinks(res.Header.Values("Link")) || len(data) == 0 {
		return false
	}
	partial := res.Request != nil && res.Request.URL != nil && res.Request.URL.Query().Get("dataOnly") == "true"
	return validateBackup(base, data, changes, versioned, partial)
}

// A file supplied to Import names its own source. Never use that URI as a
// connection target. On Export the source and cut must match discovery.
func currentBackup(base string, data []byte, changes, versioned bool) bool {
	return validateBackup(base, data, changes, versioned, false)
}
func validateBackup(base string, data []byte, changes, versioned, partial bool) bool {
	supplied := base == ""
	if len(data) == 0 || data[len(data)-1] != '\n' {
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
			if supplied {
				base = str(row["scope"])
				// A backup scope is an identity, never a destination to dial.
				u, err := url.Parse(base)
				if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || strings.ContainsAny(base, "?#") {
					return false
				}
				_, changes = row["changeEpoch"]
			}
			if supplied {
				partial = row["kind"] == "data-export-begin"
			}
			if partial {
				requirements, ok := row["requirements"].([]any)
				if row["kind"] != "data-export-begin" || !ok || len(requirements) != 0 {
					return false
				}
			} else if row["kind"] != "export-begin" {
				return false
			}
			if row["scope"] != base || row["history"] == true || str(row["cursor"]) == "" || !validCut(row, changes) {
				return false
			}
		case len(lines) - 1:
			if row["kind"] != "export-end" || row["count"] != json.Number(strconv.Itoa(i-1)) {
				return false
			}
		default:
			if partial {
				if _, present := row["authority"]; present || protected(row) {
					return false
				}
			}
			id := rowID(row)
			if class, explicit := row["storageClass"]; explicit && class != "durable" {
				return false
			}
			if _, _, e := target("", []string{"show", id}); e != nil {
				return false
			}
			if supplied {
				_, versioned = obj(row["id"])["rev"]
			}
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
	epoch        string
	after, limit uint64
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
	// Retain source CRLF and never manufacture the final frame delimiter.
	scanner.Split(func(data []byte, eof bool) (int, []byte, error) {
		if n := bytes.IndexByte(data, '\n'); n >= 0 {
			return n + 1, data[:n+1], nil
		}
		if eof && len(data) != 0 {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, nil
	})
	var frame, data bytes.Buffer
	var id string
	var count uint64
	after := f.after
	for scanner.Scan() {
		line := strings.TrimSuffix(strings.TrimSuffix(scanner.Text(), "\n"), "\r")
		// Bare CR is also a delimiter to SSE readers. Never relay an
		// unparsed line inside a comment or field, even before a valid ID.
		if strings.ContainsRune(line, '\r') || !utf8.ValidString(line) || frame.Len()+len(scanner.Bytes()) > bound {
			return invalidReply
		}
		frame.Write(scanner.Bytes())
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

// ChangeRead is a single specialized GET. An absent position and "0"
// intentionally produce different requests.
type ChangeRead struct {
	path, media string
	followOptions
}

func PlanChanges(epoch, after, limit string, live bool) (ChangeRead, error) {
	f := ChangeRead{path: "-/changes", media: "application/jsonl", followOptions: followOptions{epoch: epoch}}
	if live {
		f.media = eventMedia
	}
	var q []string
	if epoch != "" {
		if !validEpoch.MatchString(epoch) {
			return ChangeRead{}, usage81
		}
		q = append(q, "epoch="+epoch)
	}
	if after != "" {
		n, err := strconv.ParseUint(after, 10, 64)
		if err != nil || n > 0 && epoch == "" {
			return ChangeRead{}, usage81
		}
		f.after = n
		q = append(q, "after="+strconv.FormatUint(n, 10))
	}
	if limit != "" {
		n, err := strconv.ParseUint(limit, 10, 64)
		if err != nil || n == 0 {
			return ChangeRead{}, usage81
		}
		f.limit = n
		q = append(q, "limit="+strconv.FormatUint(n, 10))
	}
	if len(q) > 0 {
		f.path += "?" + strings.Join(q, "&")
	}
	return f, nil
}

// Read buffers a complete finite response. A live read publishes each
// validated frame once. A broken tail cannot retract previous output.
func (f ChangeRead) Read(ctx context.Context, c *http.Client, base string, raw []byte, fields RequestMetadata, out io.Writer) (int, error) {
	var caps readCapabilities
	policy, err := DiscoveryPolicy(raw)
	if err != nil || !ValidCapabilities(raw) || json.Unmarshal(raw, &caps) != nil {
		return 5, invalidReply
	}
	offer := caps.Intrinsics["changes"]
	if offer == nil || f.media == eventMedia && string(offer["sse"]) != "true" {
		return 3, fmt.Errorf("requested Changes delivery unavailable")
	}
	headers, err := policy.Headers(fields)
	if err != nil {
		return 1, err
	}
	for _, decl := range policy.request {
		if decl.required && headers.Get("BDP-Meta-"+decl.name) == "" {
			return 1, fmt.Errorf("missing required metadata %s", decl.name)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+f.path, nil)
	if err != nil {
		return 5, err
	}
	req.Header = headers
	headers.Set("BDP-Version", wire813)
	headers.Set("Accept", f.media)
	headers.Set("Accept-Encoding", "identity")
	client := *c
	var admission *time.Timer
	if f.media == eventMedia {
		// Bound connection and admission, but allow an idle log to wait.
		if client.Timeout > 0 {
			pending, cancel := context.WithCancel(ctx)
			defer cancel()
			timer := time.AfterFunc(client.Timeout, cancel)
			defer timer.Stop()
			req = req.WithContext(pending)
			admission = timer
		}
		client.Timeout = 0
	}
	// #nosec G704 -- only the saved base and a fixed intrinsic path, redirects disabled.
	res, err := client.Do(req)
	if err != nil {
		return 5, err
	}
	defer func() { _ = res.Body.Close() }()
	h := res.Header
	mt, p, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || len(h.Values("Content-Type")) != 1 || p["bdp"] != "" || len(h.Values("BDP-Version")) != 1 || h.Get("BDP-Version") != wire813 {
		return 5, invalidReply
	}
	versioned := caps.Scope.RevisionModel == "versioned"
	if res.StatusCode == http.StatusOK {
		if mt != f.media || policy.CheckReply(h) != nil || !finalLinks(h.Values("Link")) {
			return 5, invalidReply
		}
		if f.media == eventMedia {
			if admission != nil {
				admission.Stop()
			}
			if err := f.consume(base, res, out, versioned); err != nil {
				return 5, err
			}
			return 0, nil
		}
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, (16<<20)+1))
	if err != nil || len(body) > 16<<20 {
		return 5, invalidReply
	}
	if res.StatusCode != http.StatusOK {
		if mt != "application/problem+json" || !ValidDiscoveryProblem(body, res.StatusCode) {
			return 5, invalidReply
		}
	} else if !checkChanges(base, res, body, f.epoch, f.after, versioned) || f.limit != 0 && uint64(bytes.Count(body, []byte("\n"))) > f.limit {
		return 5, invalidReply
	}
	if _, err := out.Write(body); err != nil {
		return 5, err
	}
	return statusExit(res.StatusCode), nil
}

// A partial file needs its own directional offer even at zero records.
// validateBackup only admits an empty installation requirements array.
func withinDataOffer(data []byte, offer map[string]json.RawMessage) bool {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	if unpack(first)["kind"] != "data-export-begin" {
		return true
	}
	if string(offer["dataOnly"]) != "true" {
		return false
	}
	limits := unpack(offer["dataOnlyLimits"])
	for key, size := range map[string]int{"maxBytes": len(data), "maxRecords": bytes.Count(data, []byte("\n")) - 2} {
		if raw, present := limits[key]; present {
			n, ok := raw.(json.Number)
			max, err := strconv.ParseUint(string(n), 10, 64)
			if !ok || err != nil || max == 0 || size < 0 || uint64(size) > max {
				return false
			}
		}
	}
	return true
}
