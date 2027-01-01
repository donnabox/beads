package httpapi

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"math/big"
	"net/http"
	"net/url"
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
	p.walks.deliver(w, r, &projectWalk{rows: rows, size: size, owner: projectOwnerOf(r)}, 0, media)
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
	owner   projectOwner
	rows    []bdpProjectIssue
	size    int
	expires time.Time
	tokens  map[projectPosition]string
	timer   *time.Timer
}
type projectPosition struct {
	offset int
	media  string
}

type projectResume struct {
	walk     *projectWalk
	position projectPosition
}

// All token maps and expiry fields are under mu. The snapshot rows and
// owner never change. Never hold mu while encoding or writing a response.
type projectWalks struct {
	mu      sync.Mutex
	count   int
	tokens  map[string]projectResume
	expired map[string]projectOwner
}

func (c *projectWalks) expire(walk *projectWalk) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Now().Before(walk.expires) {
		return
	}
	// Release the entire snapshot even when no further requests arrive.
	// Retain recent tombstones to distinguish expiry from unknown URLs.
	for _, token := range walk.tokens {
		delete(c.tokens, token)
		if len(c.expired) >= 4096 {
			clear(c.expired)
		}
		c.expired[token] = walk.owner
	}
	c.count--
}

func (c *projectWalks) resume(w http.ResponseWriter, r *http.Request, token string, q url.Values) {
	if token == "" || strings.Contains(token, "/") || len(q) > 0 && (len(q) != 1 || !q.Has("bdp-format")) {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	owner := projectOwnerOf(r)
	c.mu.Lock()
	ref, found := c.tokens[token]
	old, expired := c.expired[token]
	if found && ref.walk.owner == owner && time.Now().After(ref.walk.expires) {
		old, expired = owner, true
	}
	c.mu.Unlock()
	if expired && old == owner {
		projectFail(w, r, 410, "cursor-expired")
		return
	}
	if !found || ref.walk.owner != owner {
		projectFail(w, r, 404, "resource-not-found")
		return
	}
	media, _ := projectMedia(w, r, q, true, ref.position.media)
	if media != "" {
		c.deliver(w, r, ref.walk, ref.position.offset, media)
	}
}

func (c *projectWalks) issue(walk *projectWalk, pos projectPosition) (string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if walk.tokens == nil {
		if c.count >= 32 {
			return "", 429
		}
		if c.tokens == nil {
			c.tokens = make(map[string]projectResume)
			c.expired = make(map[string]projectOwner)
		}
		c.count++
		walk.tokens = make(map[projectPosition]string)
	} else if time.Now().After(walk.expires) {
		return "", 410
	}
	if token := walk.tokens[pos]; token != "" {
		return token, 200
	}
	token := rand.Text()
	walk.tokens[pos] = token
	c.tokens[token] = projectResume{walk, pos}
	lifetime := projectLifetime * time.Second
	walk.expires = time.Now().Add(lifetime)
	if walk.timer == nil {
		walk.timer = time.AfterFunc(lifetime, func() { c.expire(walk) })
	} else {
		walk.timer.Reset(lifetime)
	}
	return token, 200
}

func (c *projectWalks) deliver(w http.ResponseWriter, r *http.Request, walk *projectWalk, start int, media string) {
	end := min(start+walk.size, len(walk.rows))
	page := projectWindow{Items: walk.rows[start:end]}
	if end < len(walk.rows) {
		token, status := c.issue(walk, projectPosition{end, media})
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
	projectRender(w, r, "-/list", media, page, page.Items, page.Next)
}
