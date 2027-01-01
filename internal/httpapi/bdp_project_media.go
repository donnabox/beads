package httpapi

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/httpapi/bdpmedia"
)

const (
	projectJSON    = "application/json"
	projectLines   = "application/jsonl"
	projectMD      = "text/markdown"
	projectPage    = "application/json;bdp=page"
	projectMaxPage = 100
)

func projectMedia(w http.ResponseWriter, r *http.Request, q url.Values, collection bool, previous string) (string, int) {
	offers := []string{projectMD, projectJSON}
	if previous != "" {
		offers = []string{previous, projectPage, projectMD}
	} else if collection {
		offers = []string{projectPage, projectMD, projectJSON, projectLines}
	}
	media := projectMD
	if previous != "" {
		media = previous
	}
	choice := bdpmedia.Offers{Media: offers, Default: media, Continuation: previous != ""}
	media, status := choice.Select(r.Method, r.Header.Values("Accept"), q, "")
	if status != http.StatusOK {
		code := "not-acceptable"
		if status == 400 {
			code = "invalid-parameter"
		}
		projectFail(w, r, status, code)
		return "", 0
	}
	size := 0
	if q.Has("bdp-page-size") {
		for _, c := range q.Get("bdp-page-size") {
			if c < '0' || c > '9' {
				size = 0
				break
			}
			size = min(projectMaxPage, size*10+int(c-'0'))
		}
		if size == 0 || len(q["bdp-page-size"]) != 1 || previous != "" || !collection || media != projectPage && media != projectMD {
			projectFail(w, r, 400, "invalid-parameter")
			return "", 0
		}
	}
	return media, size
}

func projectFront(row projectDocument) any {
	env := maps.Clone(row)
	delete(env, "type")
	delete(env, "body")
	front := map[string]any{"type": row["type"], "$bdp": env}
	fields, present := row["body"].(map[string]any)
	if !present {
		env["bodyOmitted"] = true
	}
	escaped := map[string]any{}
	for k, v := range fields {
		if k == "type" || k == "$bdp" {
			escaped[k] = v
		} else {
			front[k] = v
		}
	}
	if len(escaped) > 0 {
		env["fields"] = escaped
	}
	return front
}

func projectRender(w http.ResponseWriter, r *http.Request, path, media string, value any, rows []bdpProjectIssue, next string) {
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	var err error
	switch media {
	case projectLines:
		for _, row := range rows {
			if err = enc.Encode(row); err != nil {
				break
			}
		}
	case projectMD:
		if row, ok := value.(projectDocument); ok {
			value = projectFront(row)
		}
		data.WriteString("---\n")
		enc.SetIndent("", "  ")
		if err == nil {
			err = enc.Encode(value)
		}
		data.WriteString("---\n")
		switch path {
		case "":
			data.WriteString("# Beads project\n\n[Capabilities](<" + projectMount + "-/capabilities>) · [Resources](<" + projectMount + "-/list>) · [Types](<" + projectMount + "-/types>) · [Operations](<" + projectMount + "-/operations>)\n")
		case "-/types":
			data.WriteString("# Types\n\nNo installed types.\n")
		case "-/operations":
			data.WriteString("# Operations\n\nNo installed operations.\n")
		case "-/capabilities":
			data.WriteString("# Capabilities\n\nDurable and ephemeral resources with reusable IDs, unversioned, without provenance. Admission of new ad hoc resources is disabled.\n\n## Intrinsics\n\n- Show\n- List\n- Types\n- Operations\n- Pages (up to 100 items, links valid for at least 300 seconds)\n")
		case "-/list":
			data.WriteString("# Resources\n\n")
			if len(rows) == 0 {
				data.WriteString("End of results.\n")
			}
			for _, row := range rows {
				parts := strings.Split(row.ID.ID, "/")
				for i, part := range parts {
					parts[i] = url.PathEscape(part)
				}
				label := strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "\n", " ", "\r", " ").Replace(row.ID.ID)
				data.WriteString("- [" + label + "](<" + projectMount + strings.Join(parts, "/") + ">)\n")
			}
			if next != "" {
				data.WriteString("\n[Next page](<" + next + ">)\n")
			}
		}
	default:
		err = enc.Encode(value)
	}
	if err != nil {
		projectFail(w, r, 503, "temporarily-unavailable")
		return
	}
	w.Header().Set("Content-Type", media)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data.Bytes())
}

// Selector paths are RFC 6901 strings, evaluated against the original
// document. Arrays are compacted only after both sets of pointers apply.
type projectSelection map[string]map[string]bool

func parseProjectSelector(raw string) (projectSelection, bool) {
	if strings.ToValidUTF8(raw, "") != raw || !json.Valid([]byte(raw)) {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil, false
	}
	sel := projectSelection{}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if !ok || err != nil || sel[name] != nil || name != "include" && name != "omit" && name != "expand" {
			return nil, false
		}
		var values []*string
		if dec.Decode(&values) != nil || values == nil {
			return nil, false
		}
		sel[name] = map[string]bool{}
		for _, ptr := range values {
			if ptr == nil {
				return nil, false
			}
			if name == "expand" {
				if !projectLocalName().MatchString(*ptr) {
					return nil, false
				}
			} else if !validProjectPointer(*ptr) {
				return nil, false
			}
			sel[name][*ptr] = true
		}
	}
	return sel, true
}

func validProjectPointer(path string) bool {
	if path != "" && !strings.HasPrefix(path, "/") {
		return false
	}
	for i := 0; i < len(path); i++ {
		if path[i] == '~' {
			i++
			if i == len(path) || path[i] != '0' && path[i] != '1' {
				return false
			}
		}
	}
	return true
}

func (s projectSelection) pick(v any, path string, selected bool) (any, bool) {
	if s["omit"][path] {
		return nil, false
	}
	selected = selected || s["include"][path]
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, child := range x {
			key := strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
			if val, keep := s.pick(child, path+"/"+key, selected); keep {
				out[k] = val
			}
		}
		return out, selected || len(out) > 0
	case []any:
		out := []any{}
		for i, child := range x {
			if val, keep := s.pick(child, path+"/"+strconv.Itoa(i), selected); keep {
				out = append(out, val)
			}
		}
		return out, selected || len(out) > 0
	default:
		return v, selected
	}
}

type projectDocument map[string]any

func (s projectSelection) apply(row bdpProjectIssue) (projectDocument, error) {
	data, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err = dec.Decode(&doc); err != nil {
		return nil, err
	}
	picked, _ := s.pick(doc, "", s["include"] == nil)
	result, ok := picked.(map[string]any)
	if !ok {
		result = map[string]any{}
	}
	result["id"] = doc["id"]
	result["type"] = doc["type"]
	return result, nil
}
