package bdpreflect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// CallPolicy is supplied by the caller. AllowQuery requires an affirmative
// disclosure decision beyond the descriptor. QueryBudget is the remaining
// byte allowance for the argument field, after all other URL components.
type CallPolicy struct {
	AllowQuery                              bool
	QueryBudget                             int
	Sensitive, Provenance, Parent, RetryKey bool
}

// CallPlan carries either a GET argument field or POST Request.arguments.
// It does not classify a target, negotiate output or authorize dispatch.
type CallPlan struct {
	Method, Query string
	Arguments     json.RawMessage
}

// PlanCall is for an unchanged Prepare result and an ordinary Call only.
// Never retry a refusal using another plan.
func (p Prepared) PlanCall(policy CallPolicy) (*CallPlan, error) {
	params, err := p.Command.Parameters()
	if err != nil {
		return nil, err
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(p.Command.Binding.Operation))
	if err != nil {
		return nil, err
	}
	row, _ := value.(map[string]any)
	body, _ := row["body"].(map[string]any)
	if body["signature"] == nil || p.Arguments == nil {
		return nil, fmt.Errorf("missing Call signature or arguments")
	}
	query := body["safe"] == true && policy.AllowQuery && !policy.Sensitive && !policy.Provenance && !policy.Parent && !policy.RetryKey
	matched := 0
	for _, param := range params {
		_, present := p.Arguments[param.Name]
		if !present {
			// A CLI hint must become a typed value before planning. It cannot
			// authorize omission, even if the service also has a default.
			if param.wireRequired || param.cliDefault {
				return nil, fmt.Errorf("unresolved Call input %q", param.Name)
			}
			continue
		}
		matched++
		if param.sensitive || !queryInput(param.schema) {
			query = false
		}
	}
	if matched != len(p.Arguments) {
		return nil, fmt.Errorf("undeclared Call argument")
	}
	raw, err := json.Marshal(p.Arguments)
	if err != nil {
		return nil, fmt.Errorf("invalid Call arguments")
	}
	const prefix = "bdp-args="
	if query && policy.QueryBudget >= len(prefix) && fitsForm(raw, policy.QueryBudget-len(prefix)) {
		return &CallPlan{Method: "GET", Query: prefix + url.QueryEscape(string(raw))}, nil
	}
	return &CallPlan{Method: "POST", Arguments: raw}, nil
}

// Stay conservative for unresolved names, sequences and streams.
func queryInput(schema map[string]any) bool {
	if schema["kind"] == "array" {
		schema, _ = schema["element"].(map[string]any)
	}
	return schema["kind"] == "scalar" || schema["kind"] == "ref"
}

// Count encoded bytes before constructing any query. QueryEscape uses
// one byte for spaces and unreserved bytes, three for everything else.
func fitsForm(raw []byte, remaining int) bool {
	for _, c := range raw {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == ' ', c == '-', c == '_', c == '.', c == '~':
			remaining--
		default:
			remaining -= 3
		}
		if remaining < 0 {
			return false
		}
	}
	return true
}
