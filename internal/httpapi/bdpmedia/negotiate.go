// Package bdpmedia chooses a BDP response representation before dispatch.
// It does not render output or change an operation's available formats.
package bdpmedia

import (
	"maps"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	JSON     = "application/json"
	Markdown = "text/markdown"
	Page     = "application/json;bdp=page"
	JSONL    = "application/jsonl"
	SSE      = "text/event-stream"
)

var formats = map[string]string{"json": JSON, "markdown": Markdown, "page": Page, "jsonl": JSONL, "sse": SSE}

// Offers lists supported media in tie order. Default is used only without
// Accept. A continuation may select Page through a non-explicit range.
type Offers struct {
	Media        []string
	Default      string
	Continuation bool
}

// Select returns the media and HTTP status. outputFormat is the validated
// optional POST Call preference. The caller handles request media, page
// size validation and Problem responses before invoking the operation.
func (o Offers) Select(method string, accept []string, query url.Values, outputFormat string) (string, int) {
	if values, ok := query["bdp-format"]; ok {
		if method != http.MethodGet || len(values) != 1 || values[0] == "" {
			return "", 400
		}
		return o.offered(formats[values[0]])
	}
	// Ignore empty list members, but preserve the distinction between an
	// absent header and a present header with no acceptable ranges.
	var ranges []string
	for _, field := range accept {
		for _, part := range splitOutsideQuotes(field, ',') {
			if v := strings.TrimSpace(part); v != "" {
				ranges = append(ranges, v)
			}
		}
	}
	if outputFormat != "" {
		if method != http.MethodPost {
			return "", 400
		}
		media := formats[outputFormat]
		if media != "" && len(accept) > 0 && !(len(ranges) == 1 && ranges[0] == "*/*") {
			q, explicit := quality(ranges, media)
			if q == 0 || media == Page && !explicit {
				return "", 400
			}
		}
		return o.offered(media)
	}
	if len(accept) == 0 {
		if o.Default == "" && len(o.Media) > 0 {
			return o.offered(o.Media[0])
		}
		return o.offered(o.Default)
	}
	best, chosen := 0.0, ""
	for _, media := range o.Media {
		q, explicit := quality(ranges, media)
		initialPage := media == Page && !o.Continuation
		if q == 0 || initialPage && !explicit {
			continue
		}
		if q > best || q == best && initialPage {
			best, chosen = q, media
		}
	}
	return o.offered(chosen)
}

func (o Offers) offered(media string) (string, int) {
	if media == "" || !slices.Contains(o.Media, media) {
		return "", 406
	}
	return media, 200
}

// Split only outside quoted media parameters.
func splitOutsideQuotes(line string, sep byte) []string {
	var result []string
	start := 0
	quoted := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case sep:
			if !quoted {
				result = append(result, line[start:i])
				start = i + 1
			}
		}
	}
	return append(result, line[start:])
}

// HTTP weights have at most three decimal places (RFC 9110 section 12.4.2).
var weight = regexp.MustCompile(`^(0([.][0-9]{0,3})?|1([.]0{0,3})?)$`)

// MIME decodes extended parameters such as bdp*0=page into bdp=page.
// HTTP matches literal parameter names. None of our offers has a parameter
// containing '*', so such ranges cannot match an offer.
func extendedParameter(part string) bool {
	for _, param := range splitOutsideQuotes(part, ';')[1:] {
		key, _, _ := strings.Cut(param, "=")
		if strings.Contains(key, "*") {
			return true
		}
	}
	return false
}

// Use the most specific applicable range, then the largest quality among duplicates.
func quality(values []string, media string) (float64, bool) {
	mt, params, _ := mime.ParseMediaType(media)
	major, _, _ := strings.Cut(mt, "/")
	best, result := -1, 0.0
	for _, part := range values {
		if extendedParameter(part) {
			continue
		}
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
			if !weight.MatchString(raw) {
				return 0, false
			}
			q, _ = strconv.ParseFloat(raw, 64)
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
	return result, best >= 4 && (media != Page || best == 5)
}
