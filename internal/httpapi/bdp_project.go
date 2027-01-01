package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

// Keep the candidate separate from the RC4 bridge. In particular no Call
// or mutation can fall through to an asbuilt operation.
const (
	projectMount    = BDPMountPath + "/"
	projectVersion  = "0.2.3-rc.8.1.3"
	projectRevision = "db8d9f78f0b7dd55ae11afba614b3c210d430424"
	semNumber       = "(0|[1-9][0-9]*)"
	semPre          = "(" + semNumber + "|[0-9]*[A-Za-z-][0-9A-Za-z-]*)"
)

var projectImportKey = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("^[A-Za-z0-9_-]+$") })

var projectLocalName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile("^[A-Za-z][A-Za-z0-9_-]*$") })

var projectSemVer = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("^" + semNumber + "[.]" + semNumber + "[.]" + semNumber + "(-" + semPre + "([.]" + semPre + ")*)?([+][0-9A-Za-z-]+([.][0-9A-Za-z-]+)*)?$")
})

type projectScope struct {
	server *Server
	walks  *projectWalks
}

// projectHandler stages the read-only replacement for the RC4 mount. Only
// tests opt in until the coordinated pin and client change. Dispatch before
// ServeMux cleans paths so invalid IDs cannot redirect to another resource.
func (s *Server) projectHandler(dir string) (http.Handler, error) {
	current := s.handler()
	if !s.cfg.Protocol.servesBDP() {
		return current, nil
	}
	walks, err := openProjectWalks(dir)
	if err != nil {
		return nil, err
	}
	scope := s.withRequestContext(s.checkHost(&projectScope{server: s, walks: walks}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == BDPMountPath || strings.HasPrefix(r.URL.Path, projectMount) {
			scope.ServeHTTP(w, r)
			return
		}
		current.ServeHTTP(w, r)
	}), nil
}

func projectFail(w http.ResponseWriter, r *http.Request, status int, code string) {
	w.Header().Set("Cache-Control", "no-store")
	retry := "never"
	switch status {
	case 401, 404:
		retry = "after-state-change"
	case 429, 503:
		retry = "after-delay"
		w.Header().Set("Retry-After", "1")
	}
	requestInfo(r.Context()).code = Code(code)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(bdpProblem{Type: bdpProblemTypePrefix + code, Title: http.StatusText(status), Status: status, Code: code, Retry: retry})
}

func projectSelect(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Add("Vary", "Accept, BDP-Version")
	values := r.Header.Values("BDP-Version")
	if len(values) > 1 || len(values) == 1 && !projectSemVer().MatchString(values[0]) {
		projectFail(w, r, 400, "invalid-parameter")
		return false
	}
	if len(values) == 1 && values[0] != projectVersion {
		if strings.HasPrefix(r.URL.Path, projectMount+"-/pages/") {
			projectFail(w, r, 400, "invalid-parameter")
			return false
		}
		projectFail(w, r, 406, "unsupported-version")
		return false
	}
	w.Header().Set("BDP-Version", projectVersion)
	return true
}

func (p *projectScope) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), requestDeadline)
	defer cancel()
	r = r.WithContext(ctx)
	rec := requestInfo(ctx)
	rec.op = "bdpProject"
	w.Header().Set("Cache-Control", "private, no-store")
	if !projectSelect(w, r) {
		return
	}
	if !validProjectTarget(r.URL) {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, BDPMountPath), "/")
	if (path != "" || r.Method != http.MethodGet) && p.server.authenticating() {
		res := p.server.credentialAccepted(r, rec)
		if res.verdict != authAccepted {
			setChallenges(w, challengeValues(p.server.authenticators(), res, r))
			if res.verdict == authAmbiguous {
				projectFail(w, r, 400, "malformed-request")
			} else {
				projectFail(w, r, 401, "unauthenticated")
			}
			return
		}
	}
	// Classify the first action fence before looking at methods or keys.
	// This project offers no Call endpoints, so it cannot advertise Allow
	// on a Call target, even when the request uses an unsupported method.
	target, action, fenced := strings.Cut("/"+path, "/-/")
	allow := "GET"
	unavailable := false
	if fenced {
		name, token, hasToken := strings.Cut(action, "/")
		singleToken := hasToken && token != "" && !strings.Contains(token, "/")
		switch {
		case target != "" && action == "call":
			projectFail(w, r, 501, "capability-not-supported")
			return
		case target != "" && action == "revisions":
			unavailable = true
		case target == "" && (action == "import" || name == "imports" && singleToken):
			allow = "POST"
			unavailable = true
		case target == "" && (action == "changes" || action == "export"):
			unavailable = true
		case target == "" && (action == "capabilities" || action == "list" || action == "operations" || action == "types" || name == "pages" && singleToken):
			// Supported read.
		default:
			projectFail(w, r, 404, "resource-not-found")
			return
		}
	}
	if r.Method != allow {
		w.Header().Set("Allow", allow)
		projectFail(w, r, 405, "method-not-allowed")
		return
	}
	if !projectMetadata(r.Header) {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	// Intrinsic arguments use literal plus, unlike form-encoded GET Call.
	q, err := url.ParseQuery(strings.NewReplacer("+", "%2B", ";", "%3B").Replace(r.URL.RawQuery))
	if err != nil || !utf8.ValidString(path) || strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") || strings.Contains(path, "\\") {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	for k, v := range q {
		if len(v) != 1 || !utf8.ValidString(k) || !utf8.ValidString(v[0]) {
			projectFail(w, r, 400, "invalid-parameter")
			return
		}
	}
	keys := r.Header.Values("BDP-Import-Key")
	initial := path == "-/import" && r.Method == http.MethodPost && q.Get("segmented") == "true"
	if initial && (len(keys) != 1 || len(keys[0]) > 256 || !projectImportKey().MatchString(keys[0])) || !initial && len(keys) != 0 {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	if r.Method == http.MethodPost && q.Has("bdp-format") {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	if unavailable {
		projectFail(w, r, 501, "capability-not-supported")
		return
	}
	if token, ok := strings.CutPrefix(path, "-/pages/"); ok {
		p.walks.resume(w, r, token, q)
		return
	}
	index := path == "-/types" || path == "-/operations"
	list := path == "-/list"
	media, size := projectMedia(w, r, q, index || list, "")
	if media == "" {
		return
	}
	q.Del("bdp-format")
	q.Del("bdp-page-size")
	if !list && len(q) != 0 && (path == "" || strings.HasPrefix(path, "-/") || len(q) != 1 || len(q["select"]) != 1) {
		projectFail(w, r, 400, "invalid-parameter")
		return
	}
	switch {
	case path == "":
		doc := map[string]any{"version": projectVersion, "revision": projectRevision}
		if p.server.authenticating() {
			doc["authentication"] = map[string]any{"methods": []map[string]string{{"scheme": "Bearer", "flow": "manual"}}}
		}
		projectRender(w, r, path, media, doc, nil, "")
	case path == "-/capabilities":
		w.Header().Set("Link", "<"+projectMount+">; rel=\"service\"")
		caps := map[string]any{
			"scope":      map[string]any{"storageClasses": []string{"durable", "ephemeral"}, "revisionModel": "unversioned", "idModel": "reusable", "provenance": false, "adHoc": false},
			"intrinsics": map[string]any{"show": struct{}{}, "list": struct{}{}, "types": struct{}{}, "operations": struct{}{}},
			"pages":      map[string]int{"maxPageSize": projectMaxPage, "minLifetimeSeconds": projectLifetime},
		}
		projectRender(w, r, path, media, caps, nil, "")
	case index:
		rows := []bdpProjectIssue{}
		if media == projectPage || size > 0 {
			projectRender(w, r, path, media, projectWindow{Items: rows}, rows, "")
		} else {
			projectRender(w, r, path, media, rows, rows, "")
		}
	case list:
		release, err := p.server.acquire(ctx, rec)
		if err != nil {
			projectFail(w, r, 503, "temporarily-unavailable")
			return
		}
		defer release()
		p.list(w, r, q, media, size)
	default:
		p.show(w, r, path, media, q)
	}
}

func (p *projectScope) show(w http.ResponseWriter, r *http.Request, id, media string, q url.Values) {
	var sel projectSelection
	if q.Has("select") {
		var ok bool
		sel, ok = parseProjectSelector(q.Get("select"))
		if !ok {
			projectFail(w, r, 400, "invalid-parameter")
			return
		}
		if len(sel["expand"]) > 0 {
			projectFail(w, r, 501, "capability-not-supported")
			return
		}
	}
	is, err := p.server.readProjectIssue(r, id)
	if err != nil {
		projectFail(w, r, 503, "temporarily-unavailable")
		return
	}
	if is == nil {
		projectFail(w, r, 404, "resource-not-found")
		return
	}
	var value any = projectIssue(is)
	if sel != nil || media == projectMD {
		value, err = sel.apply(projectIssue(is))
		if err != nil {
			projectFail(w, r, 503, "temporarily-unavailable")
			return
		}
	}
	w.Header().Set("Link", "<"+projectMount+">; rel=\"service\"")
	projectRender(w, r, id, media, value, nil, "")
}

// ServeMux redirects dot and empty segments before a handler can reject
// them. Validate the original target after Host checks and before routing.
func validProjectTarget(u *url.URL) bool {
	if u.Path == BDPMountPath {
		return u.EscapedPath() == BDPMountPath
	}
	raw, ok := strings.CutPrefix(u.EscapedPath(), projectMount)
	if !ok {
		return false
	}
	if raw == "" {
		return true
	}
	for _, part := range strings.Split(raw, "/") {
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || decoded == "-" && part != "-" || strings.ContainsAny(decoded, "/@\\") || !utf8.ValidString(decoded) || strings.ContainsFunc(decoded, isControlChar) {
			return false
		}
	}
	return true
}

func projectMetadata(h http.Header) bool {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "bdp-meta-") {
			return false
		}
	}
	values := h.Values("BDP-Request-Metadata")
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	raw := strings.TrimSpace(values[0])
	if !strings.HasPrefix(raw, "{") || strings.IndexFunc(raw, func(c rune) bool { return c > 127 }) >= 0 || !json.Valid([]byte(raw)) {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	return projectMetadataValue(dec, true)
}

// Token decoding preserves repeated names, including JSON escape aliases.
func projectMetadataValue(dec *json.Decoder, top bool) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if tok != json.Delim('{') && tok != json.Delim('[') {
		return true
	}
	seen := map[string]bool{}
	for dec.More() {
		if tok == json.Delim('{') {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] || top && strings.EqualFold(name, "outputMode") {
				return false
			}
			seen[name] = true
		}
		if !projectMetadataValue(dec, false) {
			return false
		}
	}
	_, err = dec.Token()
	return err == nil
}
