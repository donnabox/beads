package bdpreflect

import (
	"bytes"
	"strings"
	"unicode"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// OperationHelp is display text only. Never use it to bind arguments or
// evaluate it as a template. About retains the complete legacy description.
type OperationHelp struct {
	About, LongHelp string
	Parameters      []ParameterHelp
}

type ParameterHelp struct {
	Name, About string
	Required    bool
}

// Listing pairs an exact lookup word with a one-line description.
type Listing struct {
	Word, Summary string
}

func helpText(raw any) string {
	s, _ := raw.(string)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return ' '
		}
		return r
	}, s))
}

func helpLine(raw any) string {
	return strings.Join(strings.Fields(helpText(raw)), " ")
}

// Description splits the original text before folding whitespace so that
// detailed help can continue exactly where the listing summary ended.
func (h OperationHelp) Description() (short, rest string) {
	text := strings.TrimSpace(h.About)
	if text == "" {
		return "Installed operation", ""
	}
	for i, r := range text {
		if unicode.IsSpace(r) && i > 0 && strings.ContainsRune(".!?", rune(text[i-1])) {
			return helpLine(text[:i]), strings.TrimSpace(text[i:])
		}
	}
	return helpLine(text), ""
}

// Help reads only the checked descriptor. No application request or
// argument codec is needed to explain an installed operation.
func (cmd Command) Help() OperationHelp {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(cmd.Binding.Operation))
	if err != nil {
		return OperationHelp{}
	}
	row, _ := value.(map[string]any)
	body, _ := row["body"].(map[string]any)
	md, _ := row["metadata"].(map[string]any)
	cli, _ := md["extern.cli"].(map[string]any)
	result := OperationHelp{About: helpText(body["about"]), LongHelp: helpText(cli["longHelp"])}
	sig, _ := body["signature"].(map[string]any)
	params, _ := sig["parameters"].([]any)
	for _, v := range params {
		param, _ := v.(map[string]any)
		metadata, _ := param["metadata"].(map[string]any)
		hints, _ := metadata["extern.cli"].(map[string]any)
		if hints["hidden"] == true {
			continue
		}
		required := inputRequired(param, hints)
		result.Parameters = append(result.Parameters, ParameterHelp{
			Name: helpLine(param["name"]), About: helpLine(param["about"]), Required: required,
		})
	}
	return result
}

// Listings never borrow a hidden parent's description for a visible
// subtree. Decode an operation once even when several aliases are listed.
func (tree *CommandTree) Listings(prefix ...string) []Listing {
	node := tree.find(prefix)
	if node == nil {
		return nil
	}
	var entries []Listing
	summaries := map[string]string{}
	for _, word := range node.Children() {
		child := node.children[word]
		cmd := child.command
		var text string
		if cmd != nil && !cmd.Hidden {
			var ok bool
			text, ok = summaries[cmd.Target]
			if !ok {
				text, _ = cmd.Help().Description()
				summaries[cmd.Target] = text
			}
		}
		if text == "" {
			text = "Commands under " + helpLine(word)
		}
		entries = append(entries, Listing{Word: word, Summary: text})
	}
	return entries
}
