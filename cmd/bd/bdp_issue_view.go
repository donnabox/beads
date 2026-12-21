package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/steveyegge/beads/internal/bdpmd"
	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// Native presentation only. Core values remain intact, including references,
// exact JSON numbers, and ordering. Nothing here is sent back as a write.
type issueView struct {
	issue, annotation                           string
	page, comments, incoming, outbound, inbound bool
	explicitComments, explicitIncoming          bool
	cache                                       map[wire.Ref]json.RawMessage
}

func nativeIssueView(in bdproute.Input, mode string, list *coreRead) *issueView {
	if list == nil || list.Limits == nil || list.Limits.issueAuthority == "" {
		return nil
	}
	enabled := func(k string) bool { v, ok := in.Flags[k]; return ok && (len(v) == 0 || v[len(v)-1] != "false") }
	human := mode == "text" || mode == "markdown"
	relationships := !enabled("no-relationships")
	return &issueView{issue: list.Limits.issueAuthority, annotation: list.Limits.annotationAuthority,
		explicitComments: enabled("include-comments"), explicitIncoming: enabled("include-dependents"), page: in.Command == "list", comments: enabled("include-comments") || human && in.Command == "show",
		incoming: enabled("include-dependents") || human, outbound: relationships && !enabled("no-outbound"), inbound: relationships && !enabled("no-inbound"),
		cache: make(map[wire.Ref]json.RawMessage)}
}

type issueDetail struct {
	LabelNames      []string          `json:"labelNames,omitempty"`
	DependencyCount int               `json:"dependencyCount"`
	DependentCount  int               `json:"dependentCount"`
	CommentCount    int               `json:"commentCount"`
	CommentsOmitted bool              `json:"commentsOmitted"`
	Comments        []json.RawMessage `json:"comments,omitempty"`
	Dependencies    []issueNeighbor   `json:"dependencies,omitempty"`
	Dependents      []issueNeighbor   `json:"dependents,omitempty"`
}
type issueNeighbor struct {
	Kind  string          `json:"kind"`
	Issue json.RawMessage `json:"issue"`
}
type issueLinks struct {
	Parent       *graphRef
	Dependencies []struct {
		Kind   string
		Target graphRef
	}
	Dependents, Labels, Comments, Blocks []graphRef
}

func localViewRef(r graphRef) bool {
	return r.ID != "" && (r.Scope == nil || bytes.Equal(r.Scope, []byte("null")))
}

// Fetch each unique visible reference at most once per invocation. Never
// dereference another scope or substitute a local namesake for it.
func (v *issueView) load(ctx context.Context, c *httpclient.Conn, ref graphRef, owner, kind string) (json.RawMessage, error) {
	if !localViewRef(ref) {
		return nil, fmt.Errorf("expected a local %s reference", kind)
	}
	if _, err := wire.ParsePathID(ref.ID); err != nil {
		return nil, err
	}
	raw := v.cache[ref.Ref]
	if raw == nil {
		res, err := c.GetRef(ctx, ref.Ref)
		if err != nil {
			return nil, err
		}
		if res.Representation == nil {
			return nil, fmt.Errorf("cannot read %s %s (HTTP %d)", kind, ref.Ref, res.Status)
		}
		raw = res.Representation
	}
	var row struct {
		ID              graphRef
		Authority, Type string
		Body            struct{ Target graphRef }
	}
	if json.Unmarshal(raw, &row) != nil || !localViewRef(row.ID) || row.ID.ID != ref.ID || ref.Pinned() && row.ID.Rev != ref.Rev {
		return nil, fmt.Errorf("unexpected linked resource for %s", ref.Ref)
	}
	if kind == "Issue" {
		if row.Authority != v.issue {
			return nil, fmt.Errorf("expected Issue authority for %s", ref.Ref)
		}
	} else if v.annotation == "" || row.Authority != v.annotation || row.Type != kind || !localViewRef(row.Body.Target) || row.Body.Target.ID != owner || row.Body.Target.Pinned() {
		return nil, fmt.Errorf("expected %s on %s", kind, owner)
	}
	v.cache[ref.Ref] = raw
	return raw, nil
}

func (v *issueView) enrich(ctx context.Context, c *httpclient.Conn, raw json.RawMessage) (json.RawMessage, error) {
	var row struct {
		ID        graphRef
		Authority string
		Body      issueLinks
	}
	var header struct{ Authority string }
	if json.Unmarshal(raw, &header) != nil || header.Authority != v.issue {
		return raw, nil
	}
	if json.Unmarshal(raw, &row) != nil || !localViewRef(row.ID) {
		return nil, fmt.Errorf("invalid Issue representation")
	}
	b := row.Body
	if b.Parent == nil && len(b.Dependencies)+len(b.Dependents)+len(b.Labels)+len(b.Comments)+len(b.Blocks) == 0 {
		return raw, nil
	}
	d := issueDetail{CommentCount: len(b.Comments), CommentsOmitted: len(b.Comments) > 0 && !v.comments}
	for _, r := range b.Labels {
		label, err := v.load(ctx, c, r, row.ID.ID, "Label")
		if err != nil {
			return nil, err
		}
		var l struct{ Body struct{ Name string } }
		if json.Unmarshal(label, &l) != nil || l.Body.Name == "" {
			return nil, fmt.Errorf("invalid Label %s", r.Ref)
		}
		d.LabelNames = append(d.LabelNames, l.Body.Name)
	}
	slices.Sort(d.LabelNames)
	if v.comments {
		for _, r := range b.Comments {
			comment, err := v.load(ctx, c, r, row.ID.ID, "Comment")
			if err != nil {
				return nil, err
			}
			d.Comments = append(d.Comments, comment)
		}
	}
	if v.page {
		for _, e := range b.Dependencies {
			if e.Kind == "blocks" {
				d.DependencyCount++
			}
		}
		d.DependentCount = len(b.Blocks)
	} else {
		d.DependencyCount = len(b.Dependencies)
		if b.Parent != nil {
			d.DependencyCount++
		}
		d.DependentCount = len(b.Dependents)
		add := func(kind string, r graphRef) error {
			neighbor, err := v.load(ctx, c, r, row.ID.ID, "Issue")
			if err != nil {
				return err
			}
			d.Dependencies = append(d.Dependencies, issueNeighbor{kind, neighbor})
			return nil
		}
		if v.outbound {
			if b.Parent != nil {
				if err := add("parent-child", *b.Parent); err != nil {
					return nil, err
				}
			}
			for _, e := range b.Dependencies {
				if err := add(e.Kind, e.Target); err != nil {
					return nil, err
				}
			}
		}
		if v.inbound && v.incoming {
			for _, ref := range b.Dependents {
				neighbor, err := v.load(ctx, c, ref, row.ID.ID, "Issue")
				if err != nil {
					return nil, err
				}
				var n struct{ Body issueLinks }
				if err := json.Unmarshal(neighbor, &n); err != nil {
					return nil, err
				}
				kind := ""
				if p := n.Body.Parent; p != nil && localViewRef(*p) && p.ID == row.ID.ID {
					kind = "parent-child"
				}
				for _, e := range n.Body.Dependencies {
					if localViewRef(e.Target) && e.Target.ID == row.ID.ID {
						kind = e.Kind
					}
				}
				if kind == "" {
					return nil, fmt.Errorf("dependent %s no longer points to %s", ref.Ref, row.ID.ID)
				}
				d.Dependents = append(d.Dependents, issueNeighbor{kind, neighbor})
			}
		}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if _, ok := fields["issueDetails"]; ok {
		return nil, fmt.Errorf("unexpected issueDetails in provider response")
	}
	data, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	fields["issueDetails"] = data
	return json.Marshal(fields)
}

// Add human-readable sections only on the native command. The generic
// property printer must never interpret a user field named issueDetails.
func printIssueView(out io.Writer, mode string, raw json.RawMessage) error {
	if mode != "markdown" && mode != "text" {
		return bdpPrint(out, mode, raw, false)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	detail, ok := fields["issueDetails"]
	if !ok {
		return bdpPrint(out, mode, raw, false)
	}
	var d issueDetail
	if err := json.Unmarshal(detail, &d); err != nil {
		return err
	}
	delete(fields, "issueDetails")
	base, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	opts := bdpmd.Options{Scope: bdpAnswerScope}
	var sections []bdpmd.Section
	if len(d.LabelNames) > 0 {
		sections = append(sections, bdpmd.Section{Heading: "Labels", Body: issueViewLine(strings.Join(d.LabelNames, ", "))})
	}
	for _, g := range []struct {
		heading string
		edges   []issueNeighbor
	}{{"Dependencies", d.Dependencies}, {"Dependents", d.Dependents}} {
		if len(g.edges) == 0 {
			continue
		}
		var roles []string
		var rows []json.RawMessage
		for _, edge := range g.edges {
			roles = append(roles, edge.Kind)
			rows = append(rows, edge.Issue)
		}
		table, err := bdpmd.LabeledResourceTable("role", roles, rows, opts)
		if err != nil {
			return err
		}
		sections = append(sections, bdpmd.Section{Heading: g.heading, Body: table})
	}
	if len(d.Comments) > 0 {
		var comments []string
		for _, raw := range d.Comments {
			var note struct{ Body struct{ Author, Body string } }
			if err := json.Unmarshal(raw, &note); err != nil {
				return err
			}
			comments = append(comments, issueViewLine(note.Body.Author+" — "+note.Body.Body))
		}
		sections = append(sections, bdpmd.Section{Heading: "Comments", Body: bdpmd.Bullets(comments)})
	}
	md, err := bdpmd.RenderWith(base, opts, sections...)
	if err != nil {
		return err
	}
	return bdpWriteMarkdown(out, md)
}

func issueViewLine(s string) string {
	return strings.NewReplacer("\\", "\\\\", "*", "\\*", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "`", "\\`").Replace(strings.Join(strings.Fields(s), " "))
}
