package rc8read

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// The dispatcher serializes updates to continuation state.
type presentation struct {
	base string
	next map[string]window
}
type window struct {
	path  string
	rows  []object
	step  int
	next  map[string]string
	media string
}

func number(q url.Values, k string, def int) int {
	if !q.Has(k) {
		return def
	}
	// Page sizes can exceed the machine integer range. Validate every
	// digit even once the result has saturated at the advertised ceiling.
	if k == "bdp-page-size" {
		raw := q.Get(k)
		if raw == "" || len(q[k]) != 1 {
			return -1
		}
		size := 0
		for _, c := range raw {
			if c < '0' || c > '9' {
				return -1
			}
			size = min(100, size*10+int(c-'0'))
		}
		return size
	}
	v, e := strconv.ParseUint(q.Get(k), 10, 31)
	if e != nil {
		return -1
	}
	return int(v)
}
func (h *presentation) page(path string, rows []object, n int, key string) object {
	if rows == nil {
		rows = []object{}
	}
	p := object{"items": rows[:min(n, len(rows))]}
	if len(rows) > n {
		p["next"] = pageLink{key, window{path: path, rows: rows[n:], step: n}}
	}
	return p
}

const (
	jsonMedia  = "application/json"
	mdMedia    = "text/markdown"
	linesMedia = "application/jsonl"
	eventMedia = "text/event-stream"
)

func offers(values []string, media string) bool {
	q, _ := quality(values, media)
	return q > 0
}

// Use the most specific applicable range, then the largest quality among duplicates.
func quality(values []string, media string) (float64, bool) {
	if len(values) == 0 {
		return 1, false
	}
	mt, params, _ := mime.ParseMediaType(media)
	major, _, _ := strings.Cut(mt, "/")
	best, result := -1, 0.0
	for _, part := range strings.Split(strings.Join(values, ","), ",") {
		name, p, e := mime.ParseMediaType(part)
		if e != nil {
			return 0, false
		}
		score := 0
		switch name {
		case mt:
			score = 4
		case major + "/*":
			score = 2
		case "*/*":
		default:
			continue
		}
		q := 1.0
		if raw, ok := p["q"]; ok {
			q, e = strconv.ParseFloat(raw, 64)
			if e != nil || !(q >= 0 && q <= 1) {
				return 0, false
			}
			delete(p, "q")
		}
		if len(p) > 0 {
			if !maps.Equal(p, params) {
				continue
			}
			score++
		}
		if score > best || score == best && q > result {
			best, result = score, q
		}
	}
	return result, best >= 4 && (media != pageMedia || best == 5)
}

func (h *presentation) negotiate(r *http.Request, path, op string, q url.Values, data []byte) (string, int) {
	continuation := strings.HasPrefix(path, "-/pages/")
	choices := []string{jsonMedia, mdMedia}
	def := mdMedia
	switch {
	case continuation:
		def = pageMedia
		if h.next[strings.TrimPrefix(path, "-/pages/")].media == mdMedia {
			def = mdMedia
		}
		choices = []string{def, pageMedia, mdMedia}
	case op == "surveyEcho":
		choices = []string{jsonMedia}
		def = jsonMedia
	case op == "list":
		choices = []string{pageMedia, jsonMedia, mdMedia, linesMedia, eventMedia}
		def = jsonMedia
	case op != "":
		def = jsonMedia
	case path == "-/changes":
		choices = []string{linesMedia, eventMedia}
		def = linesMedia
	case path == "-/export":
		choices = []string{linesMedia}
		def = linesMedia
	case path == "-/import":
		choices = []string{jsonMedia}
		def = jsonMedia
	case strings.HasSuffix(path, "/-/revisions"):
		choices = []string{jsonMedia, linesMedia}
		def = jsonMedia
	case path == "-/list" || path == "-/operations" || path == "-/types":
		choices = []string{pageMedia, mdMedia, jsonMedia, linesMedia}
	default:
		// Discovery and intrinsic Show prefer Markdown on equal quality.
		choices = []string{mdMedia, jsonMedia}
	}
	accept := r.Header.Values("Accept")
	format, override := q.Get("bdp-format"), q.Has("bdp-format")
	if override && (len(q["bdp-format"]) != 1 || r.Method != "GET" || format == "") {
		return "", 400
	}
	if r.Method == "POST" && op != "" {
		format = str(unpack(data)["outputFormat"])
	}
	media := ""
	switch {
	case format != "":
		media = map[string]string{"json": jsonMedia, "markdown": mdMedia, "jsonl": linesMedia, "sse": eventMedia, "page": pageMedia}[format]
		if !override && len(accept) > 0 && strings.TrimSpace(strings.Join(accept, ",")) != "*/*" && media != "" {
			weight, exact := quality(accept, media)
			if weight == 0 || media == pageMedia && !exact {
				return "", 400
			}
		}
		if !slices.Contains(choices, media) {
			return "", 406
		}
	case len(accept) == 0:
		media = def
	default:
		best := 0.0
		for _, candidate := range choices {
			weight, exact := quality(accept, candidate)
			if candidate == pageMedia && !continuation && !exact {
				continue
			}
			if weight > best {
				best, media = weight, candidate
			}
		}
		if media == "" {
			return "", 406
		}
	}
	if q.Has("bdp-page-size") {
		if continuation || !slices.Contains(choices, pageMedia) || media != mdMedia && media != pageMedia || number(q, "bdp-page-size", 0) <= 0 {
			return "", 400
		}
		if _, exact := quality(accept, mdMedia); op != "" && media == mdMedia && format == "" && !exact {
			return "", 400
		}
	} else if !continuation && (media == pageMedia || media == mdMedia && path == "-/list") {
		q.Set("bdp-page-size", "100")
	}
	return media, 200
}

// A continuation can be read in either format. Each branch keeps its own
// successor token so a later negotiation cannot change earlier links.
type pageLink struct {
	parent    string
	remaining window
}

func (h *presentation) linkPage(page object, media, override string) {
	link, ok := page["next"].(pageLink)
	if !ok {
		return
	}
	parent := h.next[link.parent]
	token := parent.next[media]
	if token == "" {
		token = rand.Text()
		link.remaining.media = media
		h.next[token] = link.remaining
		if link.parent != "" {
			if parent.next == nil {
				parent.next = map[string]string{}
			}
			parent.next[media] = token
			h.next[link.parent] = parent
		}
	}
	next := h.base + "-/pages/" + token
	if override != "" {
		next += "?bdp-format=" + override
	}
	page["next"] = next
}

func frontResource(row object) object {
	env := maps.Clone(row)
	delete(env, "body")
	delete(env, "type")
	front := object{"type": row["type"], "$bdp": env}
	body, present := row["body"]
	if !present {
		env["bodyOmitted"] = true
	} else if fields := obj(body); fields != nil {
		escaped := object{}
		for key, v := range fields {
			if key == "type" || key == "$bdp" {
				escaped[key] = v
			} else {
				front[key] = v
			}
		}
		if len(escaped) > 0 {
			env["fields"] = escaped
		}
	} else {
		env["body"] = body
	}
	return front
}

func (h *presentation) present(w http.ResponseWriter, path, op, media string, value any) {
	var buf bytes.Buffer
	rows, _ := value.([]object)
	switch {
	case media == mdMedia:
		if path == "" && op == "" {
			descriptor := maps.Clone(obj(value))
			if about, ok := descriptor["about"].(string); ok {
				delete(descriptor, "about")
				descriptor["$bdp"] = object{"bodyProperty": "about"}
				front, _ := json.MarshalIndent(descriptor, "", "  ")
				buf.WriteString("---\n")
				buf.Write(front)
				buf.WriteString("\n---\n")
				buf.WriteString(about)
				break
			}
		}
		if op == "show" || op == "create" || op == "update" || op == "" && path != "" && !strings.HasPrefix(path, "-/") {
			value = frontResource(obj(value))
		}
		front, _ := json.MarshalIndent(value, "", "  ")
		buf.WriteString("---\n")
		buf.Write(front)
		buf.WriteString("\n---\n")
		var next string
		if items, ok := obj(value)["items"].([]object); ok {
			rows = items
			next = str(obj(value)["next"])
		}
		// A continuation keeps its original collection kind. Only the
		// selected window is authorized for this response.
		collection := path
		if token, ok := strings.CutPrefix(path, "-/pages/"); ok {
			collection = h.next[token].path
		}
		switch {
		case op == "" && (collection == "-/types" || collection == "-/operations"):
			h.markdownIndex(&buf, collection, rows, next == "")
		case op == "delete":
			refs, _ := obj(value)["affected"].([]object)
			for _, ref := range refs {
				buf.WriteString("- " + h.markdownRef(ref) + "\n")
			}
		case op == "" && path == "-/capabilities":
			capabilitySummary(&buf, obj(value))
		default:
			for _, row := range rows {
				buf.WriteString("- " + h.markdownRef(obj(row["id"])) + "\n")
			}
		}
		if next != "" {
			buf.WriteString("\n[Next page](" + next + ")\n")
		}
	default:
		if raw, ok := value.([]byte); ok {
			buf.Write(raw)
		}
		for _, row := range rows {
			if media == eventMedia {
				buf.WriteString("data: ")
			}
			buf.Write(encode(row))
			buf.WriteByte('\n')
			if media == eventMedia {
				buf.WriteByte('\n')
			}
		}
	}
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	_, _ = w.Write(buf.Bytes())
}

// Keep the source descriptor intact in front matter. Treat member names
// and summaries as literal text even when the source contains Markdown.
func indexInline(text string, limit int) string {
	var out strings.Builder
	space := false
	for _, r := range text {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			space = out.Len() > 0
			continue
		}
		if limit == 0 {
			out.WriteRune('…')
			break
		}
		if space {
			out.WriteByte(' ')
			space = false
		}
		if strings.ContainsRune("\\`*_{}[]()<>#+!|~&:.@", r) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
		limit--
	}
	return out.String()
}

func (h *presentation) markdownIndex(buf *bytes.Buffer, path string, rows []object, final bool) {
	title, fallback := "Types", "Installed type"
	if path == "-/operations" {
		title, fallback = "Operations", "Installed operation"
	}
	buf.WriteString("# " + title + "\n\n")
	if len(rows) == 0 && final {
		buf.WriteString("No " + strings.ToLower(title) + " are visible.\n")
	}
	for _, row := range rows {
		body, id := obj(row["body"]), rowID(row)
		label := indexInline(str(body["memberName"]), -1)
		if label == "" {
			label = indexInline(id, -1)
		}
		summary := indexInline(str(body["about"]), 160)
		if summary == "" {
			summary = fallback
		}
		// Link the current point at the installed ID, never a revision
		// or a synthesized member address.
		dest := h.base + strings.ReplaceAll(escapedID(id), "&", "%26")
		buf.WriteString("- [" + label + "](" + dest + ") — " + summary + "\n")
	}
}

func (h *presentation) markdownRef(ref object) string {
	id := str(ref["id"])
	dest := h.base + escapedID(id)
	if rev := str(ref["rev"]); rev != "" {
		dest += "?revision=" + intrinsicScalar(rev)
	}
	label := strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "\n", " ", "\r", " ").Replace(id)
	return "[" + label + "](" + dest + ")"
}

func escapedID(id string) string {
	segments := strings.Split(id, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
		if s == "-" {
			segments[i] = "%2D"
		}
	}
	return strings.Join(segments, "/")
}

// The listener constructs these fields itself. Limits on intrinsic reads
// describe only those reads, never the operations available through Call.
func capabilitySummary(buf *bytes.Buffer, caps object) {
	scope := obj(caps["scope"])
	classes, _ := scope["storageClasses"].([]string)
	buf.WriteString("# Capabilities\n\n")
	buf.WriteString("- Storage: " + strings.Join(classes, ", ") + "\n")
	buf.WriteString("- Revisions: " + str(scope["revisionModel"]) + "\n")
	buf.WriteString("- IDs: " + str(scope["idModel"]) + "\n")
	buf.WriteString("- Provenance: " + string(encode(scope["provenance"])) + "\n\n## Intrinsics\n\n")
	offers := obj(caps["intrinsics"])
	for _, name := range []string{"Show", "List", "Types", "Operations", "Revisions", "Changes", "Call", "Export", "Import"} {
		offer, ok := offers[strings.ToLower(name)]
		if !ok {
			continue
		}
		var details []string
		for _, field := range [][2]string{{"maxLimit", "limit up to "}, {"maxResultSize", "result size up to "}, {"sse", "SSE: "}, {"tracing", "tracing: "}, {"history", "history: "}, {"continuation", "continuation: "}, {"atomic", "atomic: "}, {"maxBytes", "maximum bytes: "}} {
			if value, ok := obj(offer)[field[0]]; ok {
				details = append(details, field[1]+string(encode(value)))
			}
		}
		buf.WriteString("- " + name)
		if len(details) > 0 {
			buf.WriteString(" (" + strings.Join(details, ", ") + ")")
		}
		buf.WriteByte('\n')
	}
	if pages := obj(caps["pages"]); pages != nil {
		buf.WriteString("\n## Pages\n\n")
		if n, ok := pages["maxPageSize"]; ok {
			buf.WriteString("- Up to " + string(encode(n)) + " items per page\n")
		}
		if n, ok := pages["minLifetimeSeconds"]; ok {
			buf.WriteString("- Links remain valid for at least " + string(encode(n)) + " seconds\n")
		}
	}
}
