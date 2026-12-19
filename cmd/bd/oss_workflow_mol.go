package main

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

// Preview in a read unit, apply in a single write unit. In both cases resolve
// only local stored IDs. An HTTP argument must never load a formula from disk
// or open another workspace via prefix routing.
func (w ossWorkflow) molecule(ctx context.Context, dry bool, msg string, run func(context.Context, molWriter) (any, error)) (any, error) {
	if dry {
		return uow.RunTxRead(ctx, w.provider, func(ctx context.Context, uw uow.UnitOfWork) (any, error) { return run(ctx, newUOWMolWriter(uw)) })
	}
	return uow.RunTxResult(ctx, w.provider, func(ctx context.Context, uw uow.UnitOfWork) (any, string, error) {
		result, err := run(ctx, newUOWMolWriter(uw))
		return result, msg, err
	})
}

func ossWorkflowOperand(ctx context.Context, r molReader, id string) (*TemplateSubgraph, error) {
	if strings.TrimSpace(id) == "" {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	issue, err := resolveServedMolBondIssue(ctx, r, id)
	if err != nil {
		return nil, err
	}
	if issue == nil || issue.IssueType == "bdp" {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	operand, err := materializeServedMolBondOperand(ctx, r, &molBondDiscovery{issue: issue}, nil)
	if err != nil {
		return nil, err
	}
	for _, i := range operand.subgraph.Issues {
		if i == nil || i.IssueType == "bdp" {
			return nil, httpapi.ErrOSSWorkflowInput
		}
	}
	return operand.subgraph, nil
}

func validOSSBondType(kind string) bool {
	return kind == types.BondTypeSequential || kind == types.BondTypeParallel || kind == types.BondTypeConditional
}

func (w ossWorkflow) bond(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
	in := struct {
		A, B, Alias, Type, Ref  string
		DryRun, Ephemeral, Pour bool
		Variables               []string
	}{Type: types.BondTypeSequential}
	if json.Unmarshal(raw, &in) != nil || !validOSSBondType(in.Type) || in.Pour && in.Ephemeral || refuseConditionalRefArm(in.Type, in.Ref) != nil {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	vars, err := parseVarFlags(in.Variables)
	if err != nil {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	return w.molecule(ctx, in.DryRun, "bd: mol bond", func(ctx context.Context, m molWriter) (any, error) {
		a, err := ossWorkflowOperand(ctx, m, in.A)
		if err != nil {
			return nil, err
		}
		b, err := ossWorkflowOperand(ctx, m, in.B)
		if err != nil {
			return nil, err
		}
		if a.Root.ID == b.Root.ID {
			return nil, httpapi.ErrOSSWorkflowInput
		}
		if in.DryRun {
			return map[string]any{"dry_run": true, "a": a.Root.ID, "b": b.Root.ID, "bond_type": in.Type}, nil
		}
		switch {
		case isProto(a.Root) && isProto(b.Root):
			return bondProtoProtoInto(ctx, m, a.Root, b.Root, in.Type, in.Alias, actor)
		case isProto(a.Root):
			return bondProtoMolAttachInto(ctx, m, a, a.Root, b.Root, in.Type, vars, in.Ref, actor, in.Ephemeral, in.Pour)
		case isProto(b.Root):
			return bondProtoMolAttachInto(ctx, m, b, b.Root, a.Root, in.Type, vars, in.Ref, actor, in.Ephemeral, in.Pour)
		default:
			return bondMolMolInto(ctx, m, a.Root, b.Root, in.Type, actor)
		}
	})
}

func (w ossWorkflow) spawn(wisp bool) httpapi.OSSWorkflowOp {
	return func(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
		in := struct {
			ProtoID, Assignee, AttachType string
			DryRun, RootOnly              bool
			Variables, Attach             []string
		}{AttachType: types.BondTypeSequential}
		if json.Unmarshal(raw, &in) != nil || !validOSSBondType(in.AttachType) {
			return nil, httpapi.ErrOSSWorkflowInput
		}
		flags, err := parseVarFlags(in.Variables)
		if err != nil {
			return nil, httpapi.ErrOSSWorkflowInput
		}
		phase, prefix, msg := "liquid", types.IDPrefixMol, "bd: mol pour"
		if wisp {
			phase, prefix, msg = "vapor", types.IDPrefixWisp, "bd: wisp create"
		}
		return w.molecule(ctx, in.DryRun, msg, func(ctx context.Context, m molWriter) (any, error) {
			root, err := ossWorkflowOperand(ctx, m, in.ProtoID)
			if err != nil {
				return nil, err
			}
			if !isProto(root.Root) {
				return nil, httpapi.ErrOSSWorkflowInput
			}
			var attachments []*TemplateSubgraph
			for _, id := range in.Attach {
				sg, err := ossWorkflowOperand(ctx, m, id)
				if err != nil {
					return nil, err
				}
				if !isProto(sg.Root) {
					return nil, httpapi.ErrOSSWorkflowInput
				}
				attachments = append(attachments, sg)
			}
			vars := applyVariableDefaults(flags, root)
			if checkPourVars(root, attachments, vars) != nil {
				return nil, httpapi.ErrOSSWorkflowInput
			}
			if in.DryRun {
				titles := []string{}
				for _, sg := range append([]*TemplateSubgraph{root}, attachments...) {
					for _, i := range sg.Issues {
						if !in.RootOnly || i.ID == root.Root.ID {
							titles = append(titles, substituteVariables(i.Title, vars))
						}
					}
				}
				return map[string]any{"titles": titles, "dry_run": true}, nil
			}
			result, err := cloneSubgraphInto(ctx, m, root, CloneOptions{Vars: vars, Assignee: in.Assignee, Actor: actor, Prefix: prefix, Ephemeral: wisp, RootOnly: in.RootOnly})
			if err != nil {
				return nil, err
			}
			out := map[string]any{"phase": phase, "new_epic_id": result.NewEpicID, "id_mapping": result.IDMapping, "created": result.Created}
			if !wisp {
				total := 0
				if len(attachments) > 0 {
					mol, err := m.GetIssue(ctx, result.NewEpicID)
					if err != nil {
						return nil, err
					}
					for _, sg := range attachments {
						bond, err := bondProtoMolAttachInto(ctx, m, sg, sg.Root, mol, in.AttachType, vars, "", actor, false, true)
						if err != nil {
							return nil, err
						}
						total += bond.Spawned
					}
				}
				out["attached"] = total
			}
			return out, nil
		})
	}
}

func (w ossWorkflow) gc(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
	in := struct {
		Age                        string
		All, Closed, DryRun, Force bool
		ExcludeType                []types.IssueType
	}{Age: "1h"}
	if json.Unmarshal(raw, &in) != nil {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	age, err := time.ParseDuration(in.Age)
	if err != nil || age < 0 {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	preview := in.DryRun || (in.Closed && !in.Force)
	return uow.RunTxResult(ctx, w.provider, func(ctx context.Context, uw uow.UnitOfWork) (any, string, error) {
		r := uowMolReader{uw: uw}
		var issues []*types.Issue
		var err error
		if in.Closed {
			issues, err = r.SearchIssues(ctx, "", workapi.BuildOSSClosedWispFilter(in.ExcludeType, wispPurgeScanLimit))
		} else {
			issues, err = findAbandonedWisps(ctx, r, in.All, age, in.ExcludeType)
		}
		if err != nil {
			return nil, "", err
		}
		ids := []string{}
		for _, i := range issues {
			if i == nil || i.IssueType == "bdp" || i.Pinned {
				continue
			}
			infra, err := uw.ConfigUseCase().IsInfraTypeCtx(ctx, i.IssueType)
			if err != nil {
				return nil, "", err
			}
			if infra {
				continue
			}
			ids = append(ids, i.ID)
		}
		if preview || len(ids) == 0 {
			if in.Closed {
				if preview {
					return map[string]any{"candidates": len(ids), "dry_run": true}, "", nil
				}
				return map[string]any{"deleted_count": 0}, "", nil
			}
			return WispGCResult{CleanedIDs: ids, Candidates: len(ids), DryRun: preview}, "", nil
		}
		// Never cascade here: the native selection already protects blocked,
		// in-progress, pinned and young dependents.
		res, err := uw.IssueUseCase().DeleteIssues(ctx, domain.DeleteIssuesParams{IDs: ids, Cascade: false, UpdateTextReferences: true}, actor)
		if err != nil {
			return nil, "", err
		}
		return map[string]any{"deleted_count": res.DeletedCount, "deleted": ids}, "bd: mol wisp gc", nil
	})
}
