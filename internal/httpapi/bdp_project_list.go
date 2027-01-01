package httpapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type projectQuery struct {
	system     bool
	orderByID  bool
	afterID    string
	limit      uint64
	kind       string
	predicates map[string]any
}

func projectScalar(s string) (any, bool) {
	if !utf8.ValidString(s) {
		return nil, false
	}
	raw := strings.TrimSpace(s)
	if !json.Valid([]byte(raw)) {
		return s, raw == "" || !strings.ContainsRune("\"[{-0123456789", rune(raw[0]))
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	switch v.(type) {
	case nil, bool, string, json.Number:
		return v, true
	}
	return nil, false
}

func parseProjectQuery(q url.Values) (projectQuery, bool) {
	f := projectQuery{predicates: map[string]any{}}
	for name, vs := range q {
		if len(vs) != 1 {
			return f, false
		}
		v := vs[0]
		switch name {
		case "orderById":
			if v != "true" {
				return f, false
			}
			f.orderByID = true
		case "afterId":
			if q.Get("orderById") != "true" || strings.ContainsAny(v, "@\\") || strings.ContainsFunc(v, isControlChar) {
				return f, false
			}
			for _, part := range strings.Split(v, "/") {
				if part == "" || part == "." || part == ".." || part == "-" {
					return f, false
				}
			}
			f.afterID = v
		case "limit":
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return f, false
			}
			f.limit = n
		case "includeSystem":
			if v != "true" && v != "false" {
				return f, false
			}
			f.system = v == "true"
		case "type":
			if v == "" || strings.Contains(v, "//") || strings.Trim(v, "/") != v || !utf8.ValidString(v) {
				return f, false
			}
			f.kind = v
		default:
			field, ok := strings.CutPrefix(name, "body.")
			if !ok || field == "" || strings.ContainsAny(field, "./[]") || !utf8.ValidString(field) {
				return f, false
			}
			scalar, ok := projectScalar(v)
			if !ok {
				return f, false
			}
			f.predicates[field] = scalar
		}
	}
	return f, true
}

func projectEqual(v, want any) bool {
	n, ok := want.(json.Number)
	if !ok {
		return v == want
	}
	actual, ok := v.(json.Number)
	if !ok {
		return false
	}
	x, a := new(big.Rat).SetString(string(n))
	y, b := new(big.Rat).SetString(string(actual))
	return a && b && x.Cmp(y) == 0
}

func (f projectQuery) matches(row bdpProjectIssue) bool {
	if !f.system && strings.HasPrefix(row.ID.ID, "sys/") || f.kind != "" && f.kind != row.Type {
		return false
	}
	if len(f.predicates) == 0 {
		return true
	}
	data, err := json.Marshal(row.Body)
	if err != nil {
		return false
	}
	var fields map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&fields) != nil {
		return false
	}
	for key, want := range f.predicates {
		v, ok := fields[key]
		if !ok || !projectEqual(v, want) {
			return false
		}
	}
	return true
}

func (p *projectScope) list(w http.ResponseWriter, r *http.Request, q url.Values, media string, size int) {
	f, ok := parseProjectQuery(q)
	if !ok {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	reader, err := p.server.reader(r)
	if err != nil {
		projectFail(w, r, 503, "temporarily-unavailable")
		return
	}
	// One Reader.List call runs in one native read transaction. Apply BDP
	// predicates to that cut before either kind of limit.
	result, err := reader.List(r.Context(), projectReadRequest(0))
	if err != nil {
		projectFail(w, r, 503, "temporarily-unavailable")
		return
	}
	if result.HasMore {
		projectFail(w, r, 422, "limit-exceeded")
		return
	}
	rows := make([]bdpProjectIssue, 0)
	for _, item := range result.Items {
		if item == nil || item.Issue == nil {
			projectFail(w, r, 503, "temporarily-unavailable")
			return
		}
		row := projectIssue(item.Issue)
		if (!f.orderByID || row.ID.ID > f.afterID) && f.matches(row) {
			rows = append(rows, row)
		}
	}
	if f.orderByID {
		sort.Slice(rows, func(i, j int) bool { return rows[i].ID.ID < rows[j].ID.ID })
	}
	if f.limit > 0 && f.limit < uint64(len(rows)) {
		rows = rows[:f.limit]
	}
	if media != projectMD && media != projectPage {
		projectRender(w, r, "-/list", media, rows, rows, "")
		return
	}
	if size == 0 {
		size = projectMaxPage
	}
	p.walks.deliver(w, r, &projectWalk{rows: rows, size: size}, 0, media)
}

const projectLifetime = 300

type projectWindow struct {
	Items []bdpProjectIssue `json:"items"`
	Next  string            `json:"next,omitempty"`
}
type projectOwner struct{ host, method, subject string }

func projectOwnerOf(r *http.Request) projectOwner {
	rec := requestInfo(r.Context())
	return projectOwner{r.Host, rec.authMethod, rec.authSubject}
}

type projectWalk struct {
	bytes   int64
	id      string
	rows    []bdpProjectIssue
	size    int
	expires time.Time
	timer   *time.Timer
}

type projectPosition struct {
	offset int
	media  string
}

// Each scope has an exclusive private cache directory. Never share it between
// projects or listeners. Only the signing key outlives the page snapshots.
// A valid receipt for a discarded snapshot is distinct from a guessed token.
type projectWalks struct {
	capacity int64
	mu       sync.Mutex
	dir      string
	key      []byte
	bytes    int64
	active   map[string]*projectWalk
}

type projectSnapshot struct {
	Rows []bdpProjectIssue
	Size int
}

// Limit serialized snapshots per scope, independently of the walk count.
const projectCacheBytes = 64 << 20

const projectTTL = projectLifetime * time.Second

func openProjectWalks(dir string) (*projectWalks, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("expected private page cache directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	key, err := root.ReadFile("key")
	if errors.Is(err, os.ErrNotExist) && len(entries) == 0 {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		err = root.WriteFile("key", key, 0600)
	}
	if err != nil || len(key) != 32 {
		return nil, errors.New("cannot load page cache key")
	}
	c := &projectWalks{capacity: projectCacheBytes, dir: dir, key: key, active: make(map[string]*projectWalk)}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range entries {
		if entry.Name() == "key" {
			continue
		}
		id, ok := strings.CutPrefix(entry.Name(), "walk-")
		if !ok || !entry.Type().IsRegular() {
			return nil, errors.New("unexpected page cache entry")
		}
		stat, err := entry.Info()
		if err != nil {
			return nil, err
		}
		until := stat.ModTime().Add(projectTTL)
		path := filepath.Join(dir, entry.Name())
		if !time.Now().Before(until) {
			if err := os.Remove(path); err != nil {
				return nil, err
			}
			continue
		}
		if len(c.active) >= 32 || stat.Size() > c.capacity-c.bytes {
			return nil, errors.New("page cache exceeds capacity")
		}
		data, err := root.ReadFile(entry.Name())
		if err != nil {
			return nil, err
		}
		var snap projectSnapshot
		if json.Unmarshal(data, &snap) != nil || snap.Size < 1 || snap.Size > projectMaxPage || len(snap.Rows) <= snap.Size {
			// An interrupted initial write cannot have yielded a usable link.
			if err := os.Remove(path); err != nil {
				return nil, err
			}
			continue
		}
		c.active[id] = &projectWalk{id: id, rows: snap.Rows, size: snap.Size, expires: until, bytes: stat.Size()}
		c.bytes += stat.Size()
	}
	// Only start cleanup once the whole directory has been accepted.
	for _, walk := range c.active {
		c.retain(walk, walk.expires)
	}
	return c, nil
}

func (c *projectWalks) retain(walk *projectWalk, until time.Time) {
	walk.expires = until
	if walk.timer != nil {
		walk.timer.Reset(time.Until(until))
		return
	}
	c.active[walk.id] = walk
	walk.timer = time.AfterFunc(time.Until(until), func() { c.expire(walk) })
}

func (c *projectWalks) expire(walk *projectWalk) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active[walk.id] != walk {
		return
	}
	// A restored file deadline is wall time. A monotonic timer can wake
	// before it, or a new successor may have extended it during cleanup.
	if remaining := time.Until(walk.expires); remaining > 0 {
		walk.timer.Reset(remaining)
		return
	}
	if err := os.Remove(filepath.Join(c.dir, "walk-"+walk.id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		walk.timer.Reset(time.Minute)
		return
	}
	delete(c.active, walk.id)
	c.bytes -= walk.bytes
}

func (c *projectWalks) receipt(owner projectOwner, payload string) string {
	mac := hmac.New(sha256.New, c.key)
	for _, field := range []string{owner.host, owner.method, owner.subject, payload} {
		mac.Write([]byte(strconv.Quote(field)))
	}
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (c *projectWalks) lookup(owner projectOwner, token string) (*projectWalk, projectPosition, int) {
	var pos projectPosition
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || !hmac.Equal([]byte(c.receipt(owner, payload)), []byte(sig)) {
		return nil, pos, 404
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	parts := strings.SplitN(string(raw), ":", 3)
	if err != nil || len(parts) != 3 {
		return nil, pos, 404
	}
	pos.offset, err = strconv.Atoi(parts[1])
	pos.media = parts[2]
	c.mu.Lock()
	defer c.mu.Unlock()
	walk := c.active[parts[0]]
	if walk == nil || !time.Now().Before(walk.expires) || err != nil || pos.offset <= 0 || pos.offset >= len(walk.rows) {
		return nil, pos, 410
	}
	return walk, pos, 200
}

func (c *projectWalks) resume(w http.ResponseWriter, r *http.Request, token string, q url.Values) {
	if token == "" || strings.Contains(token, "/") || len(q) > 0 && (len(q) != 1 || !q.Has("bdp-format")) {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	walk, pos, status := c.lookup(projectOwnerOf(r), token)
	if status == 410 {
		projectFail(w, r, 410, "cursor-expired")
		return
	}
	if status != 200 {
		projectFail(w, r, 404, "resource-not-found")
		return
	}
	media, _ := projectMedia(w, r, q, true, pos.media)
	if media != "" {
		c.deliver(w, r, walk, pos.offset, media)
	}
}

func (c *projectWalks) issue(owner projectOwner, walk *projectWalk, pos projectPosition) (string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if walk.id == "" {
		if len(c.active) >= 32 {
			return "", 429
		}
		data, err := json.Marshal(projectSnapshot{walk.rows, walk.size})
		if err != nil {
			return "", 503
		}
		walk.bytes = int64(len(data))
		if walk.bytes > c.capacity {
			return "", 422
		}
		if walk.bytes > c.capacity-c.bytes {
			return "", 429
		}
		// The Reader can reuse its Issue pointers, including nested slices.
		// Serve even the first delivery from the same image used on restart.
		var frozen projectSnapshot
		if err := json.Unmarshal(data, &frozen); err != nil {
			return "", 503
		}
		walk.rows = frozen.Rows
		walk.id = rand.Text()
		path := filepath.Join(c.dir, "walk-"+walk.id)
		if err := os.WriteFile(path, data, 0600); err != nil {
			_ = os.Remove(path)
			return "", 503
		}
	} else if !time.Now().Before(walk.expires) {
		return "", 410
	}
	now := time.Now()
	if err := os.Chtimes(filepath.Join(c.dir, "walk-"+walk.id), now, now); err != nil {
		if walk.timer == nil {
			_ = os.Remove(filepath.Join(c.dir, "walk-"+walk.id))
		}
		return "", 503
	}
	if walk.timer == nil {
		c.bytes += walk.bytes
	}
	c.retain(walk, now.Add(projectTTL))
	payload := base64.RawURLEncoding.EncodeToString([]byte(walk.id + ":" + strconv.Itoa(pos.offset) + ":" + pos.media))
	return payload + "." + c.receipt(owner, payload), 200
}

func (c *projectWalks) deliver(w http.ResponseWriter, r *http.Request, walk *projectWalk, start int, media string) {
	end := min(start+walk.size, len(walk.rows))
	var page projectWindow
	if end < len(walk.rows) {
		token, status := c.issue(projectOwnerOf(r), walk, projectPosition{end, media})
		if status == 503 {
			projectFail(w, r, 503, "temporarily-unavailable")
			return
		}
		if status == 422 {
			projectFail(w, r, 422, "limit-exceeded")
			return
		}
		if status == 429 {
			projectFail(w, r, 429, "rate-limited")
			return
		}
		if status == 410 {
			projectFail(w, r, 410, "cursor-expired")
			return
		}
		page.Next = "http://" + r.Host + projectMount + "-/pages/" + token
		if format := r.URL.Query().Get("bdp-format"); format != "" {
			page.Next += "?bdp-format=" + format
		}
	}
	page.Items = walk.rows[start:end]
	projectRender(w, r, "-/list", media, page, page.Items, page.Next)
}
