package bdpreflect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Placement describes one independently named Operation before cross-command
// collision checks. Target always comes from the installed resource ID.
type Placement struct {
	Target string
	Hidden bool
	Paths  []CommandPath
}

type CommandPath struct {
	Words   []string
	Outside bool
}

func validWord(word string) bool {
	return word != "" && !strings.HasPrefix(word, "-") && !strings.Contains(word, "/") && !strings.ContainsFunc(word, unicode.IsSpace)
}

func dashed(s string) string {
	var b strings.Builder
	var prev rune
	for _, r := range s {
		if (unicode.IsLower(prev) || unicode.IsDigit(prev)) && unicode.IsUpper(r) {
			b.WriteByte('-')
		}
		b.WriteRune(unicode.ToLower(r))
		prev = r
	}
	return b.String()
}

type placementRow struct {
	target, name, member string
	metadata             map[string]any
}

// Use the inventory decoder so unrelated metadata never needs to fit float64.
func decodePlacement(raw json.RawMessage) (placementRow, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return placementRow{}, err
	}
	row, _ := value.(map[string]any)
	ref, _ := row["id"].(map[string]any)
	body, _ := row["body"].(map[string]any)
	var result placementRow
	result.target, _ = ref["id"].(string)
	result.member, _ = body["memberName"].(string)
	result.name, _ = body["name"].(string)
	result.metadata, _ = row["metadata"].(map[string]any)
	return result, nil
}

func (row placementRow) hints() (map[string]any, error) {
	raw, exists := row.metadata["extern.cli"]
	hints, ok := raw.(map[string]any)
	if exists && !ok {
		return nil, fmt.Errorf("invalid extern.cli")
	}
	return hints, nil
}

// Placement consumes a checked ReadBindings result. Mode flags belong on
// their host and must never acquire an independent spelling.
func (b Binding) Placement() (Placement, error) {
	if b.Err != nil {
		return Placement{}, b.Err
	}
	op, err := decodePlacement(b.Operation)
	if err != nil {
		return Placement{}, err
	}
	hints, err := op.hints()
	if err != nil {
		return Placement{}, err
	}
	if _, mode := hints["modeOf"]; mode {
		return Placement{}, fmt.Errorf("mode requires a host")
	}
	p := Placement{Target: op.target}
	if raw, set := hints["hidden"]; set {
		hidden, ok := raw.(bool)
		if !ok {
			return Placement{}, fmt.Errorf("invalid hidden hint")
		}
		p.Hidden = hidden
	}
	if raw, set := op.metadata["bdp.cli.paths"]; set {
		p.Paths = explicitPaths(raw)
		if p.Paths == nil {
			return Placement{}, fmt.Errorf("invalid bdp.cli.paths")
		}
		return p, nil
	}
	p.Paths, err = derivePaths(b.Package, op.member, hints)
	if err != nil {
		return Placement{}, err
	}
	return p, nil
}

func derivePaths(raw json.RawMessage, member string, hints map[string]any) ([]CommandPath, error) {
	pkg, err := decodePlacement(raw)
	if err != nil {
		return nil, err
	}
	binding, err := pkg.hints()
	if err != nil {
		return nil, err
	}
	root := []string{pkg.name}
	if v, set := binding["mount"]; set {
		mount, _ := v.(string)
		path, absolute := strings.CutPrefix(mount, "/")
		if !absolute {
			return nil, fmt.Errorf("expected an absolute mount")
		}
		root = nil
		if path != "" {
			root = strings.Split(path, "/")
		}
	}
	relative := strings.Split(member, "/")
	if v, set := hints["name"]; set {
		name, _ := v.(string)
		relative = strings.Split(name, " ")
	} else {
		for i, s := range relative {
			relative[i] = dashed(s)
		}
	}
	paths := []CommandPath{{Words: slices.Concat(root, relative)}}
	if v, set := hints["aliases"]; set {
		aliases, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("invalid aliases")
		}
		for _, a := range aliases {
			alias, _ := a.(string)
			path, absolute := strings.CutPrefix(alias, "/")
			words := strings.Split(path, "/")
			if !absolute {
				words = slices.Concat(root, words)
			}
			outside := len(words) < len(root) || !slices.Equal(root, words[:len(root)])
			paths = append(paths, CommandPath{Words: words, Outside: outside})
		}
	}
	for _, path := range paths {
		for _, word := range path.Words {
			if !validWord(word) {
				return nil, fmt.Errorf("invalid command word %q", word)
			}
		}
	}
	return paths, nil
}

func explicitPaths(raw any) []CommandPath {
	paths, _ := raw.([]any)
	if len(paths) == 0 {
		return nil
	}
	result := make([]CommandPath, 0, len(paths))
	var root []string
	for _, p := range paths {
		entry, _ := p.(map[string]any)
		words, _ := entry["words"].([]any)
		outside, ok := entry["outside"].(bool)
		if !ok || len(words) == 0 {
			return nil
		}
		spelling := make([]string, 0, len(words))
		for _, v := range words {
			word, _ := v.(string)
			if !validWord(word) {
				return nil
			}
			spelling = append(spelling, word)
		}
		// A primary always contributes at least one word below its mount.
		// Keep the longest possible mount shared by every inside path.
		if len(result) == 0 {
			if outside {
				return nil
			}
			root = spelling[:len(spelling)-1]
		} else if !outside {
			n := 0
			for n < len(root) && n < len(spelling) && root[n] == spelling[n] {
				n++
			}
			root = root[:n]
		}
		result = append(result, CommandPath{Words: spelling, Outside: outside})
	}
	// An outside path under this prefix would also be inside every
	// shorter candidate. Check after all aliases, independent of order.
	for _, path := range result {
		if path.Outside && len(path.Words) >= len(root) && slices.Equal(root, path.Words[:len(root)]) {
			return nil
		}
	}
	return result
}
