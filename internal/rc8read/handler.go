// Package rc8read serves the anonymous JSON prerequisite on a dedicated
// loopback workspace. It never publishes the physical Issue key or metadata.
package rc8read

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/httpapi"
	"golang.org/x/mod/semver"
)

const Version = "0.2.3-rc.8.1"
const pageMedia = "application/json;bdp=page"

type object = map[string]any

type position struct {
	after         string
	left, size    int
	includeSystem bool
}

type handler struct {
	store             *bdpbead.Workspace
	base, mount, host string
	visible           func(bdpbead.Bead) bool
	mu                sync.Mutex
	tokens            map[position]string
	pages             map[string]position
}

// New binds links to the actual listener, never to a caller-supplied Host.
// A separate handler per mount keeps page capabilities local to that mount.
func New(addr net.Addr, mount string, store *bdpbead.Workspace, visible func(bdpbead.Bead) bool) (http.Handler, error) {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp == nil || (mount != "/" && mount != "/v-bdp/") || store == nil || visible == nil {
		return nil, errors.New("expected loopback listener, supported mount and scoped reader")
	}
	if _, err := httpapi.ValidateBindAddr(tcp.String(), false); err != nil {
		return nil, err
	}
	return &handler{store: store, mount: mount, host: addr.String(), base: "http://" + addr.String() + mount, visible: visible, tokens: make(map[position]string), pages: make(map[string]position)}, nil
}

func send(w http.ResponseWriter, status int, media string, val any) {
	w.Header().Set("Content-Type", media)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(val)
}

func problem(w http.ResponseWriter, status int, code string) {
	retry := "never"
	switch status {
	case 404:
		retry = "after-state-change"
	case 503:
		retry = "after-delay"
	}
	send(w, status, "application/problem+json", object{"type": "tag:bdp.dev,2026:problem/" + code, "code": code, "title": code, "status": status, "retry": retry})
}
func invalid(w http.ResponseWriter) { problem(w, 400, "invalid-parameter") }
func missing(w http.ResponseWriter) { problem(w, 404, "resource-not-found") }

func resource(b bdpbead.Bead) object {
	return object{"id": object{"id": b.ID}, "type": b.Type, "authority": b.Authority, "body": b.Body}
}

// This anonymous profile has no declared scalar fields.
func validMetadata(header http.Header) bool {
	for name := range header {
		if strings.HasPrefix(strings.ToLower(name), "bdp-meta-") {
			return false
		}
	}
	values := header.Values("BDP-Request-Metadata")
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	for _, r := range values[0] {
		if r > 127 {
			return false
		}
	}
	fields := decodeObject(values[0])
	if fields == nil {
		return false
	}
	for key := range fields {
		if strings.EqualFold(key, "outputMode") {
			return false
		}
	}
	return true
}

func decodeObject(text string) map[string]json.RawMessage {
	raw := []byte(text)
	var fields map[string]json.RawMessage
	if !bdpbead.UniqueJSON(raw) || json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}

var localName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
var pointer = regexp.MustCompile(`^(/([^~]|~[01])*)*$`)

// Recognize unsupported expansion only after checking the entire selector.
func requestsExpansion(q url.Values) bool {
	if len(q) != 1 || len(q["select"]) != 1 {
		return false
	}
	fields := decodeObject(q.Get("select"))
	for key, raw := range fields {
		pattern := pointer
		switch key {
		case "expand":
			pattern = localName
		case "include", "omit":
		default:
			return false
		}
		var values []*string
		if json.Unmarshal(raw, &values) != nil || values == nil {
			return false
		}
		for _, value := range values {
			if value == nil || !pattern.MatchString(*value) {
				return false
			}
		}
	}
	return fields["expand"] != nil
}

const maxLimit = 1000

func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && s != "-" && !strings.ContainsAny(s, "@/\r\n\x00")
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "Accept, BDP-Version")
	w.Header().Set("Cache-Control", "no-store")
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), h.mount)
	if !ok || r.Host != h.host {
		missing(w)
		return
	}
	token, resume := strings.CutPrefix(path, "-/pages/")
	if vs := r.Header.Values("BDP-Version"); len(vs) > 0 {
		v := "v" + vs[0]
		if len(vs) != 1 || !semver.IsValid(v) || semver.Canonical(v)+semver.Build(v) != v {
			invalid(w)
			return
		}
		if vs[0] != Version {
			if resume {
				invalid(w)
			} else {
				problem(w, 406, "unsupported-version")
			}
			return
		}
	}
	w.Header().Set("BDP-Version", Version)
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		problem(w, 405, "method-not-allowed")
		return
	}
	if !validMetadata(r.Header) {
		invalid(w)
		return
	}
	media := strings.ToLower(r.Header.Get("Accept"))
	paged := media == pageMedia
	if len(r.Header.Values("Accept")) > 1 || (!paged && media != "" && media != "application/json" && media != "*/*") {
		problem(w, 406, "not-acceptable")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		invalid(w)
		return
	}
	if resume {
		if len(q) != 0 {
			invalid(w)
			return
		}
		h.mu.Lock()
		p, found := h.pages[token]
		h.mu.Unlock()
		if !found {
			missing(w)
			return
		}
		h.list(w, r, p)
		return
	}
	index := path == "-/types" || path == "-/operations"
	if index || path == "-/list" {
		p := position{}
		if paged {
			p.size = 100
		}
		for name, values := range q {
			if len(values) != 1 {
				invalid(w)
				return
			}
			if name == "includeSystem" && !index {
				if values[0] != "true" && values[0] != "false" {
					invalid(w)
					return
				}
				p.includeSystem = values[0] == "true"
				continue
			}
			n, err := strconv.ParseUint(values[0], 10, 32)
			if err != nil {
				invalid(w)
				return
			}
			switch {
			case name == "limit" && !index:
				if n > maxLimit {
					invalid(w)
					return
				}
				p.left = int(n)
			case name == "bdp-page-size" && paged && n > 0:
				p.size = int(min(n, 100))
			default:
				invalid(w)
				return
			}
		}
		if index {
			if paged {
				send(w, 200, pageMedia, object{"items": []object{}})
			} else {
				send(w, 200, "application/json", []object{})
			}
			return
		}
		h.list(w, r, p)
		return
	}
	if len(q) != 0 {
		if path != "" && !strings.Contains("/"+path+"/", "/-/") && requestsExpansion(q) {
			problem(w, 501, "capability-not-supported")
			return
		}
		invalid(w)
		return
	}
	if paged {
		problem(w, 406, "not-acceptable")
		return
	}
	if path == "" {
		send(w, 200, "application/json", object{"version": Version})
		return
	}
	var result object
	if path == "-/capabilities" {
		result = object{"scope": object{"storageClasses": []string{"durable"}, "revisionModel": "unversioned", "idModel": "reusable", "provenance": false}, "intrinsics": object{"show": object{}, "list": object{"maxLimit": maxLimit}, "types": object{}, "operations": object{}}, "pages": object{"maxPageSize": 100, "minLifetimeSeconds": 300}}
	} else {
		if strings.Contains("/"+path+"/", "/-/") {
			missing(w)
			return
		}
		for segment := range strings.SplitSeq(path, "/") {
			part, err := url.PathUnescape(segment)
			if err != nil || !validSegment(part) {
				invalid(w)
				return
			}
		}
		b, err := h.store.Read(r.Context(), strings.TrimPrefix(r.URL.Path, h.mount))
		if errors.Is(err, bdpbead.ErrMissing) {
			missing(w)
			return
		}
		if err != nil {
			problem(w, 503, "temporarily-unavailable")
			return
		}
		if !h.visible(b) {
			missing(w)
			return
		}
		result = resource(b)
	}
	w.Header().Set("Link", "<"+h.base+">; rel=\"service\"")
	send(w, 200, "application/json", result)
}

func (h *handler) list(w http.ResponseWriter, r *http.Request, p position) {
	// Zero requests all matches. Read one extra row to detect overflow.
	n := p.left
	if n == 0 {
		n = maxLimit + 1
	}
	if p.size > 0 {
		n = min(n, p.size+1)
	}
	rows, err := h.store.List(r.Context(), p.after, n, func(b bdpbead.Bead) bool {
		return (p.includeSystem || !strings.HasPrefix(b.ID, "sys/")) && h.visible(b)
	})
	if err != nil {
		problem(w, 503, "temporarily-unavailable")
		return
	}
	if p.size == 0 && len(rows) > maxLimit {
		problem(w, 422, "limit-exceeded")
		return
	}
	items := make([]object, 0, len(rows))
	for _, row := range rows {
		items = append(items, resource(row))
	}
	if p.size == 0 {
		send(w, 200, "application/json", items)
		return
	}
	page := object{"items": items}
	if len(rows) > p.size {
		next := p
		next.after = rows[p.size-1].ID
		next.left = max(0, p.left-p.size)
		h.mu.Lock()
		token := h.tokens[next]
		if token == "" && len(h.pages) < 4096 {
			token = rand.Text()
			h.tokens[next] = token
			h.pages[token] = next
		}
		h.mu.Unlock()
		if token == "" {
			problem(w, 503, "temporarily-unavailable")
			return
		}
		page["items"] = items[:p.size]
		page["next"] = h.base + "-/pages/" + token
	}
	send(w, 200, pageMedia, page)
}
