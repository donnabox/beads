package bdpreflect

import (
	"encoding/csv"
	"fmt"
	"strings"
)

// BindArgv binds an ordinary command's remaining argv after global controls
// have been separated. It returns raw tokens under the installed keys, not
// typed wire values. It never opens a source, applies a default or dispatches.
func (cmd Command) BindArgv(args []string, reserved ...string) (map[string][]string, error) {
	plan, err := cmd.Parameters(reserved...)
	if err != nil {
		return nil, err
	}
	return bindTokens(plan, args, reserved, nil, false)
}

func bindTokens(plan []Parameter, args, reserved []string, sources map[string]string, stdin bool) (map[string][]string, error) {
	options := make(map[string]Parameter)
	slots := make(map[int]Parameter)
	controls := reservedOptions(reserved)
	for _, p := range plan {
		if p.Position >= 0 {
			slots[p.Position] = p
		}
		for _, flag := range p.Flags {
			options["--"+flag] = p
		}
		if p.Short != "" {
			options["-"+p.Short] = p
		}

		if p.File != "" {
			if sources != nil {
				options["--"+p.File] = p
			} else {
				controls["--"+p.File] = true
			}
		}
	}
	result := map[string][]string{}
	// Reserve the sole declared stdin slot before accepting inline values.
	if stdin {
		for _, p := range plan {
			if p.Stdin {
				sources[p.Name] = ""
				result[p.Name] = nil
				break
			}
		}
		if len(sources) == 0 {
			return nil, fmt.Errorf("stdin is unavailable")
		}
	}
	var operands []string
	for len(args) > 0 {
		token := args[0]
		args = args[1:]
		if token == "--" {
			operands = append(operands, args...)
			break
		}
		if token == "-" || !strings.HasPrefix(token, "-") {
			operands = append(operands, token)
			continue
		}
		key, value, assigned := strings.Cut(token, "=")
		p, known := options[key]
		if !known {
			return nil, fmt.Errorf("unknown or unsupported option %q", key)
		}
		if !assigned {
			if len(args) == 0 {
				return nil, fmt.Errorf("missing value for %s", key)
			}
			next, _, _ := strings.Cut(args[0], "=")
			if _, recognized := options[next]; recognized || controls[next] || args[0] == "--" {
				return nil, fmt.Errorf("missing value for %s", key)
			}
			value, args = args[0], args[1:]
		}
		if p.File != "" && key == "--"+p.File {
			if _, exists := result[p.Name]; exists || value == "" {
				return nil, fmt.Errorf("empty or duplicate source for %q", p.Name)
			}
			sources[p.Name] = value
			result[p.Name] = nil
			continue
		}
		if p.Array {
			if _, exists := sources[p.Name]; exists {
				return nil, fmt.Errorf("duplicate argument %q", p.Name)
			}
			fields, err := arrayFields(value)
			if err != nil {
				return nil, fmt.Errorf("invalid CSV for %s", key)
			}
			result[p.Name] = append(result[p.Name], fields...)
		} else {
			if _, exists := result[p.Name]; exists {
				return nil, fmt.Errorf("duplicate argument %q", p.Name)
			}
			result[p.Name] = []string{value}
		}
	}
	for i := 0; i < len(operands); i++ {
		p, found := slots[i]
		if !found {
			return nil, fmt.Errorf("unexpected positional argument")
		}
		if _, exists := result[p.Name]; exists {
			return nil, fmt.Errorf("duplicate argument %q", p.Name)
		}
		if p.Rest {
			result[p.Name] = operands[i:]
			break
		}
		result[p.Name] = []string{operands[i]}
	}
	for _, p := range plan {
		if _, supplied := result[p.Name]; !supplied && p.Required {
			return nil, fmt.Errorf("missing required input %q", p.Name)
		}
	}
	return result, nil
}

// One flag occurrence is one CSV record. Do not let encoding/csv silently
// discard leading blank lines or accept a second record.
func arrayFields(value string) ([]string, error) {
	if value == "" {
		return []string{""}, nil
	}
	if strings.HasPrefix(value, "\n") || strings.HasPrefix(value, "\r\n") {
		return nil, fmt.Errorf("unexpected blank record")
	}
	// csv.Reader removes one CR before each LF, including within quotes.
	// Protect internal CRs, leaving the record terminator alone. An
	// explicit terminator also prevents loss of a bare CR at EOF.
	body, terminated := strings.CutSuffix(value, "\r\n")
	value = strings.ReplaceAll(body, "\r\n", "\r\r\n")
	if terminated || strings.HasSuffix(value, "\r") {
		value += "\r\n"
	}
	r := csv.NewReader(strings.NewReader(value))
	fields, err := r.Read()
	if err != nil || r.InputOffset() != int64(len(value)) {
		return nil, fmt.Errorf("expected a single CSV record")
	}
	return fields, nil
}
