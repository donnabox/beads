package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
)

// This file is bd show's answer on a native BDP service: the selector that
// asks for the resource's relationships with it, and how they print.
//
// The two selector clauses and the answer's `outbound` and `inbound`
// members are the sketch on gastownhall/bdp#770. They are not Core. bd
// sends them only to a service that advertises bdproute.CapRelationships.

// routedShowSelector is the selector of a show's get, or nil when the get
// carries none.
func routedShowSelector(req bdproute.Request) json.RawMessage {
	sel := map[string]any{}
	if len(req.Expand) > 0 {
		sel["expand"] = req.Expand
	}
	if req.Outbound != nil {
		sel["outbound"] = req.Outbound
	}
	if req.Inbound != nil {
		sel["inbound"] = req.Inbound
	}
	if len(sel) == 0 {
		return nil
	}
	raw, _ := json.Marshal(sel)
	return raw
}

// routedEdges is one direction of a resource's relationships, as the
// service returned it: the edges, and how many there are in all.
type routedEdges struct {
	Total int          `json:"total"`
	Items []routedEdge `json:"items"`
}

// routedEdge is one relationship: its type path, its own id, a reference
// to the resource at the far end and, where the service returned one, a
// summary of that resource.
type routedEdge struct {
	Type string `json:"type"`
	ID   struct {
		ID string `json:"id"`
	} `json:"id"`
	Far struct {
		ID string `json:"id"`
	} `json:"far"`
	Rep *struct {
		Type string `json:"type"`
		Body struct {
			Title    string `json:"title"`
			Status   string `json:"status"`
			Priority *int   `json:"priority"`
		} `json:"body"`
	} `json:"rep"`
}

// lastSegment is the last segment of a type path: rel/dependency/blocks is
// blocks, issue/bug is bug.
func lastSegment(typePath string) string {
	return typePath[strings.LastIndex(typePath, "/")+1:]
}

// routedPrintShow prints a show's answer. In the JSON modes that is the
// answer as the service gave it, relationships included. In text it is the
// resource's property view, then its relationships in the sections native
// bd show prints. When bd show left relationships out without being asked
// to, it says so: on out in text, on errw in the JSON modes, where out
// holds only the answer.
func routedPrintShow(out, errw io.Writer, mode string, req bdproute.Request, rep json.RawMessage) error {
	if mode != "text" {
		if err := bdpPrint(out, mode, rep, false); err != nil {
			return err
		}
		if req.NotShown != "" {
			fmt.Fprintf(errw, "Note: relationships are not shown: %s.\n", req.NotShown)
		}
		return nil
	}

	// The relationships print as sections, not as two more properties.
	props, err := bdpObjectProperties(rep)
	if err != nil {
		return fmt.Errorf("the answer is not an object: %v", err)
	}
	returned := map[string]*routedEdges{}
	var resource bytes.Buffer
	resource.WriteByte('{')
	for _, p := range props {
		if p.key == "outbound" || p.key == "inbound" {
			var edges routedEdges
			if err := json.Unmarshal(p.value, &edges); err != nil {
				return fmt.Errorf("the answer's %s relationships are not in a form bd reads: %v", p.key, err)
			}
			returned[p.key] = &edges
			continue
		}
		if resource.Len() > 1 {
			resource.WriteByte(',')
		}
		key, _ := json.Marshal(p.key)
		resource.Write(key)
		resource.WriteByte(':')
		resource.Write(p.value)
	}
	resource.WriteByte('}')
	if err := bdpPrintPropertyView(out, resource.Bytes()); err != nil {
		return err
	}

	// bare holds the edges whose far end came back as a reference only.
	// plain holds those whose far end has a summary but is not an issue:
	// it has no status and no priority, so it prints without them.
	bare := map[*types.IssueWithDependencyMetadata]bool{}
	plain := map[*types.IssueWithDependencyMetadata]bool{}
	asked := map[string]*bdproute.EdgeSelect{"outbound": req.Outbound, "inbound": req.Inbound}
	deps := func(direction string) []*types.IssueWithDependencyMetadata {
		edges := returned[direction]
		if asked[direction] == nil || edges == nil {
			return nil
		}
		list := make([]*types.IssueWithDependencyMetadata, 0, len(edges.Items))
		for _, e := range edges.Items {
			dep := &types.IssueWithDependencyMetadata{DependencyType: types.DependencyType(lastSegment(e.Type))}
			dep.ID = e.Far.ID
			if e.Rep == nil {
				bare[dep] = true
			} else {
				dep.Title = e.Rep.Body.Title
				dep.Status = types.Status(e.Rep.Body.Status)
				dep.IssueType = types.IssueType(lastSegment(e.Rep.Type))
				if e.Rep.Body.Priority != nil {
					dep.Priority = *e.Rep.Body.Priority
				}
				plain[dep] = e.Rep.Body.Status == "" && e.Rep.Body.Priority == nil
			}
			list = append(list, dep)
		}
		return list
	}
	line := func(glyph string, dep *types.IssueWithDependencyMetadata, direction string) string {
		switch {
		case plain[dep] && dep.Title != "":
			return fmt.Sprintf("  %s %s: %s", glyph, dep.ID, dep.Title)
		case plain[dep]:
			return fmt.Sprintf("  %s %s", glyph, dep.ID)
		case !bare[dep]:
			return formatDependencyLine(glyph, dep)
		case asked[direction].Far != nil:
			// bd asked for a summary and got none: the far end is
			// retired, or the service will not show it.
			return fmt.Sprintf("  %s %s %s", glyph, dep.ID, ui.RenderMuted("(cannot be read)"))
		}
		return fmt.Sprintf("  %s %s", glyph, dep.ID)
	}

	// One RELATED section for both directions, as in native bd show: the
	// relationship reads the same from either end.
	related := map[string]*types.IssueWithDependencyMetadata{}
	relatedFrom := map[string]string{}
	for _, direction := range []string{"outbound", "inbound"} {
		list := deps(direction)
		for _, dep := range list {
			if dep.DependencyType == types.DepRelated || dep.DependencyType == types.DepRelatesTo {
				relatedFrom[dep.ID] = direction
			}
		}
		for _, sec := range groupDepSections(list, direction == "outbound", related) {
			fmt.Fprintf(out, "\n%s\n", ui.RenderBold(sec.Heading))
			for _, dep := range sec.Deps {
				fmt.Fprintln(out, line(sec.Glyph, dep, direction))
			}
		}
	}
	if len(related) > 0 {
		ids := make([]string, 0, len(related))
		for id := range related {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		fmt.Fprintf(out, "\n%s\n", ui.RenderBold("RELATED"))
		for _, id := range ids {
			fmt.Fprintln(out, line("↔", related[id], relatedFrom[id]))
		}
	}

	// What is not on the page is said, never left to be read as "none".
	var notes []string
	for _, direction := range []string{"outbound", "inbound"} {
		edges := returned[direction]
		switch {
		case asked[direction] == nil:
		case edges == nil:
			notes = append(notes, fmt.Sprintf("%s: not shown: the service did not return them", direction))
		case edges.Total > len(edges.Items):
			notes = append(notes, fmt.Sprintf("%s: %d of %d shown", direction, len(edges.Items), edges.Total))
		}
	}
	if req.NotShown != "" {
		notes = append(notes, "not shown: "+req.NotShown)
	}
	if len(notes) > 0 {
		fmt.Fprintf(out, "\n%s\n", ui.RenderBold("RELATIONSHIPS"))
		for _, n := range notes {
			fmt.Fprintf(out, "  %s\n", ui.RenderMuted(n))
		}
	}
	return nil
}
