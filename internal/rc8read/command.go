package rc8read

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/bdpbead"
)

type wireCommand struct {
	follow                                                  *followOptions
	op, mapping, digest, path, media, method, content, call string
	args                                                    []string
	payload                                                 []byte
	safe                                                    bool
}

// planWorkspace parses all user input before discovery. It neither connects
// to a store nor chooses an installed binding.
func planWorkspace(base, op, format string, args []string, safe bool, in io.Reader) (wireCommand, error) {
	path, media, method, content := "", "application/json", "GET", "application/json"
	var payload []byte
	call := ""
	if safe && op != "core-list" && op != "core-show" {
		return wireCommand{}, usage81
	}
	switch op {
	case "core-types", "core-operations":
		if len(args) != 0 {
			return wireCommand{}, usage81
		}
		path = "-/" + strings.TrimPrefix(op, "core-")
	case "core-revisions", "revisions":
		if len(args) != 1 || strings.HasPrefix(args[0], "--") {
			return wireCommand{}, usage81
		}
		p, _, e := target(base, []string{"show", args[0]})
		if e != nil {
			return wireCommand{}, e
		}
		path = p + "/-/revisions"
	case "core-changes", "changes":
		if format == "sse" || len(args) > 0 && args[0] == "--follow" {
			return planFollow(op, format, args)
		}
		path = "-/changes"
		media = "application/jsonl"
		if len(args) == 4 && args[0] == "--epoch" && args[2] == "--after" {
			if !validEpoch.MatchString(args[1]) {
				return wireCommand{}, usage81
			}
			if _, err := strconv.ParseUint(args[3], 10, 64); err != nil {
				return wireCommand{}, usage81
			}
			path += "?epoch=" + args[1] + "&after=" + args[3]
		} else if len(args) != 0 {
			return wireCommand{}, usage81
		}
	case "core-export", "export":
		if len(args) != 0 {
			return wireCommand{}, usage81
		}
		path = "-/export"
		media = "application/jsonl"
	case "core-import", "import":
		if len(args) == 3 && args[1] == "--conflict" && (args[2] == "fail" || args[2] == "skip" || args[2] == "replace") {
			path = "&conflict=" + args[2]
			args = args[:1]
		}
		if len(args) != 1 || args[0] != "--commit" && args[0] != "--dry-run" {
			return wireCommand{}, usage81
		}
		path = "-/import?dryRun=" + strconv.FormatBool(args[0] != "--commit") + path
		method = "POST"
		content = "application/jsonl"
		var err error
		payload, err = io.ReadAll(io.LimitReader(in, (8<<20)+1))
		if err != nil || len(payload) > 8<<20 {
			return wireCommand{}, usage81
		}
	case "core-invoke":
		if len(args) != 2 || strings.HasPrefix(args[0], "--") || args[1] != "--confirm" {
			return wireCommand{}, usage81
		}
		if _, _, err := target(base, []string{"show", args[0]}); err != nil {
			return wireCommand{}, usage81
		}
		var err error
		payload, err = io.ReadAll(io.LimitReader(in, (8<<20)+1))
		if err != nil || len(payload) > 8<<20 || !bdpbead.UniqueJSON(payload) || !conforms("Request", unpack(payload)) {
			return wireCommand{}, usage81
		}
		if mode, ok := unpack(payload)["outputFormat"]; ok && mode != "json" {
			return wireCommand{}, usage81
		}
		method = "POST"
		call = "invoke"
	case "core-show":
		if len(args) == 2 && args[0] == "--target" {
			args = args[1:]
		}
		if len(args) != 1 || strings.HasPrefix(args[0], "--") {
			return wireCommand{}, usage81
		}
		id, rev, pin := strings.Cut(args[0], "@")
		if _, _, err := target(base, []string{"show", id}); err != nil || pin && rev == "" {
			return wireCommand{}, usage81
		}
		path = "?target=" + url.QueryEscape(args[0])
		call = "show"
	case "core-create", "core-update", "core-delete", "core-list":
		call = strings.TrimPrefix(op, "core-")
		method = "POST"
		a := object{}
		confirmed := false
		seen := map[string]bool{}
		if (call == "update" || call == "delete") && len(args) > 0 && !strings.HasPrefix(args[0], "--") {
			args = append([]string{"--target"}, args...)
		}
		for len(args) > 0 {
			k := args[0]
			args = args[1:]
			if seen[k] {
				return wireCommand{}, usage81
			}
			seen[k] = true
			if k == "--confirm" {
				confirmed = true
				continue
			}
			if k == "--dry-run=true" || k == "--dry-run=false" {
				if _, ok := a["dryRun"]; ok || call != "delete" {
					return wireCommand{}, usage81
				}
				a["dryRun"] = k == "--dry-run=true"
				continue
			}
			if k == "--include-system" && call == "list" {
				a["includeSystem"] = true
				continue
			}
			if len(args) == 0 || strings.HasPrefix(args[0], "--") {
				return wireCommand{}, usage81
			}
			v := args[0]
			args = args[1:]
			switch k {
			case "--page-size":
				n, e := strconv.Atoi(v)
				if e != nil || n < 1 || call != "list" {
					return wireCommand{}, usage81
				}
				media = pageMedia
				path = "?bdp-page-size=" + strconv.Itoa(n)
			case "--body", "--metadata", "--where", "--precondition", "--sort", "--select":
				if !bdpbead.UniqueJSON([]byte(v)) || !json.Valid([]byte(v)) {
					return wireCommand{}, usage81
				}
				a[k[2:]] = json.RawMessage(v)
			case "--authority":
				if v == "null" {
					a["authority"] = nil
				} else {
					a["authority"] = v
				}
			case "--type":
				a["type"] = v
			case "--id":
				if !writableID(v) {
					return wireCommand{}, usage81
				}
				a["requestedId"] = object{"kind": "exact", "value": v}
			case "--target":
				if !writableID(v) {
					return wireCommand{}, usage81
				}
				a["target"] = object{"id": v}
			case "--if-revision":
				if v == "" {
					return wireCommand{}, usage81
				}
				a["ifRevision"] = v
			case "--limit":
				n, e := strconv.Atoi(v)
				if e != nil || n < 0 {
					return wireCommand{}, usage81
				}
				a["limit"] = n
			default:
				return wireCommand{}, usage81
			}
		}
		if call == "delete" {
			if _, ok := a["dryRun"]; !ok {
				a["dryRun"] = true
			}
		}
		if !hasOnly(a, map[string]string{"list": "limit includeSystem where select sort", "create": "type authority body metadata requestedId", "update": "target body metadata ifRevision precondition", "delete": "target dryRun ifRevision precondition"}[call]) || call == "create" && a["type"] == nil || (call == "update" || call == "delete") && a["target"] == nil {
			return wireCommand{}, usage81
		}
		if call != "list" && a["dryRun"] != true && !confirmed {
			return wireCommand{}, errors.New("write requires --confirm")
		}
		if !conforms(call+".arguments", unpack(encode(a))) || confirmed && call == "list" {
			return wireCommand{}, usage81
		}
		req := object{"arguments": a}
		if media == pageMedia {
			req["outputFormat"] = "page"
		} else if format != "" {
			req["outputFormat"] = format
		}
		if safe {
			if media != jsonMedia || !hasOnly(a, "limit includeSystem") || confirmed {
				return wireCommand{}, usage81
			}
			method = "GET"
			params := url.Values{}
			for k, v := range a {
				params.Set(k, fmt.Sprint(v))
			}
			if len(params) > 0 {
				path = "?" + params.Encode()
			}
		} else {
			payload = encode(req)
		}
	default:
		return wireCommand{}, usage81
	}
	return wireCommand{op: op, args: args, path: path, media: media, method: method, content: content, call: call, payload: payload, safe: safe}, nil
}

// parseSelection keeps explicit empty arrays distinct from omitted fields.
// A structured selector is a single alternative to repeated component flags.
func parseSelection(args []string) ([]string, object, error) {
	var operands []string
	var sel object
	whole := false
	for len(args) > 0 {
		k := args[0]
		args = args[1:]
		switch k {
		case "--include", "--omit", "--expand", "--select":
			if whole || len(args) == 0 || strings.HasPrefix(args[0], "--") {
				return nil, nil, usage81
			}
			v := args[0]
			args = args[1:]
			if k == "--select" {
				if sel != nil || !json.Valid([]byte(v)) || !bdpbead.UniqueJSON([]byte(v)) {
					return nil, nil, usage81
				}
				sel = unpack([]byte(v))
				whole = true
				if sel == nil {
					return nil, nil, usage81
				}
			} else {
				if sel == nil {
					sel = object{}
				}
				list, _ := sel[k[2:]].([]any)
				sel[k[2:]] = append(list, v)
			}
		default:
			operands = append(operands, k)
		}
	}
	if sel != nil {
		if _, err := selector(sel); err != nil {
			return nil, nil, usage81
		}
	}
	return operands, sel, nil
}
