package bdpreflect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Parameter records spellings for an ordinary reflected input. Name is
// always the exact argument key. Position -1 means flag-only.
type Parameter struct {
	defaultValue                         any
	schema                               map[string]any
	sensitive, wireRequired, cliDefault  bool
	Name, About, Short, File             string
	Flags                                []string
	Position                             int
	Hidden, Required, Stdin, Array, Rest bool
}

func inputRequired(p, hints map[string]any) bool {
	_, serviceDefault := p["default"]
	_, cliDefault := hints["default"]
	return p["required"] != false && !serviceDefault && !cliDefault
}

var longOption = regexp.MustCompile("^[a-z0-9][a-z0-9-]*$")
var shortOption = regexp.MustCompile("^[A-Za-z]$")

// Parameters requires a checked ordinary Operation. Callers reserve
// additional applicable flags using their exact argv spelling. Core
// selectors, filter expansion and mode hosts need separate planning.
func (cmd Command) Parameters(reserved ...string) ([]Parameter, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(cmd.Binding.Operation))
	if err != nil {
		return nil, err
	}
	row, _ := value.(map[string]any)
	body, _ := row["body"].(map[string]any)
	sig, _ := body["signature"].(map[string]any)
	inputs, _ := sig["parameters"].([]any)
	seen := reservedOptions(reserved)
	names := map[string]bool{}
	slots := map[int]bool{}
	stdin := false
	var result []Parameter
	for i, v := range inputs {
		p, _ := v.(map[string]any)
		param, err := parseParameter(p, len(inputs))
		if err != nil {
			return nil, fmt.Errorf("parameter %d: %w", i+1, err)
		}
		if names[param.Name] || param.Name == "" {
			return nil, fmt.Errorf("missing or duplicate parameter name")
		}
		names[param.Name] = true
		if param.Position >= 0 {
			if slots[param.Position] {
				return nil, fmt.Errorf("duplicate positional slot")
			}
			slots[param.Position] = true
		}
		if param.Stdin && stdin {
			return nil, fmt.Errorf("multiple stdin inputs")
		}
		stdin = stdin || param.Stdin
		if param.Short != "" {
			if seen["-"+param.Short] {
				return nil, fmt.Errorf("duplicate or reserved short flag -%s", param.Short)
			}
			seen["-"+param.Short] = true
		}
		for _, flag := range append(param.Flags, param.File) {
			if flag == "" {
				continue
			}
			if seen["--"+flag] {
				return nil, fmt.Errorf("duplicate or reserved flag --%s", flag)
			}
			seen["--"+flag] = true
		}
		result = append(result, param)
	}
	for i, p := range result {
		if p.Position >= len(slots) {
			return nil, fmt.Errorf("noncontiguous positional slots")
		}
		result[i].Rest = p.Array && p.Position >= 0 && p.Position == len(slots)-1
	}
	return result, nil
}

func parseParameter(p map[string]any, count int) (Parameter, error) {
	name, _ := p["name"].(string)
	md, _ := p["metadata"].(map[string]any)
	hints, ok := md["extern.cli"].(map[string]any)
	if _, set := md["extern.cli"]; set && !ok {
		return Parameter{}, fmt.Errorf("invalid extern.cli")
	}
	schema, _ := p["type"].(map[string]any)
	q := Parameter{schema: schema, Name: name, About: helpLine(p["about"]), Required: inputRequired(p, hints), Position: -1, Array: schema["kind"] == "array"}
	q.wireRequired = inputRequired(p, nil)
	q.defaultValue, q.cliDefault = hints["default"]
	if v, present := md["sensitive"]; present {
		if q.sensitive, ok = v.(bool); !ok {
			return Parameter{}, fmt.Errorf("invalid sensitive marker")
		}
	}
	for key, v := range hints {
		switch key {
		case "default", "flag", "aliases":
		case "hidden":
			if q.Hidden, ok = v.(bool); !ok {
				return Parameter{}, fmt.Errorf("invalid hidden")
			}
		case "short":
			q.Short, _ = v.(string)
			if !shortOption.MatchString(q.Short) {
				return Parameter{}, fmt.Errorf("invalid short flag")
			}
		case "positional":
			n, _ := v.(json.Number)
			pos, valid := new(big.Rat).SetString(n.String())
			if !valid || !pos.IsInt() || !pos.Num().IsInt64() || pos.Sign() < 0 || pos.Num().Int64() >= int64(count) {
				return Parameter{}, fmt.Errorf("invalid positional slot")
			}
			q.Position = int(pos.Num().Int64())
		case "source":
			source, ok := v.(map[string]any)
			if !ok {
				return Parameter{}, fmt.Errorf("invalid source")
			}
			for field, val := range source {
				switch field {
				case "stdin":
					if q.Stdin, ok = val.(bool); !ok {
						return Parameter{}, fmt.Errorf("invalid stdin")
					}
				case "file":
					q.File, _ = val.(string)
					if !longOption.MatchString(q.File) {
						return Parameter{}, fmt.Errorf("invalid file flag")
					}
				default:
					return Parameter{}, fmt.Errorf("unsupported source")
				}
			}
		default:
			return Parameter{}, fmt.Errorf("unsupported parameter hint %q", key)
		}
	}
	if raw, set := hints["flag"]; set {
		flag, _ := raw.(string)
		q.Flags = []string{flag}
	} else if _, source := hints["source"]; !source && q.Position < 0 {
		q.Flags = []string{dashed(name)}
	}
	if raw, set := hints["aliases"]; set {
		aliases, ok := raw.([]any)
		if !ok {
			return Parameter{}, fmt.Errorf("invalid aliases")
		}
		for _, v := range aliases {
			flag, _ := v.(string)
			q.Flags = append(q.Flags, flag)
		}
	}
	for _, flag := range q.Flags {
		if !longOption.MatchString(flag) {
			return Parameter{}, fmt.Errorf("invalid long flag")
		}
	}
	return q, nil
}

func reservedOptions(reserved []string) map[string]bool {
	seen := map[string]bool{"--help": true, "-h": true, "--output-mode": true, "--output-format": true, "--request-metadata": true, "--actor": true, "--actor-id": true, "--provenance": true}
	for _, flag := range reserved {
		seen[flag] = true
	}
	return seen
}
