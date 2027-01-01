package bdpreflect

import "slices"

// Command retains the installed descriptor for help and later resolution.
// A unique spelling alone does not authorize dispatch.
type Command struct {
	Binding         Binding
	Target          string
	Hidden, Outside bool
}

// CommandTree indexes exact command words for one discovery snapshot.
// A node can have children even if its own command is ambiguous.
type CommandTree struct {
	children  map[string]*CommandTree
	command   *Command
	ambiguous bool
	listed    bool
}

// NewCommandTree consumes the complete ReadBindings result. Reserve native
// commands and their aliases at the root before counting reflected claims.
func NewCommandTree(bindings []Binding, nativeRoots ...string) *CommandTree {
	reserved := make(map[string]bool, len(nativeRoots))
	for _, word := range nativeRoots {
		reserved[word] = true
	}
	root := &CommandTree{}
	nodes := []*CommandTree{root}
	for _, binding := range bindings {
		p, err := binding.Placement()
		if err != nil {
			continue
		}
		for _, path := range p.Paths {
			if reserved[path.Words[0]] {
				continue
			}
			node := root
			for _, word := range path.Words {
				if node.children == nil {
					node.children = make(map[string]*CommandTree)
				}
				if node.children[word] == nil {
					child := &CommandTree{}
					node.children[word] = child
					nodes = append(nodes, child)
				}
				node = node.children[word]
			}
			// Hidden aliases still claim their spelling. A repeated alias on
			// the same installed Operation adds no new claimant.
			if node.ambiguous {
				continue
			}
			if node.command != nil && node.command.Target != p.Target {
				node.ambiguous = true
				node.command = nil
				continue
			}
			node.command = &Command{Binding: binding, Target: p.Target, Hidden: p.Hidden, Outside: path.Outside}
		}
	}
	// Children were created after their parents. Compute visibility only
	// after all claims, without recursion on service-supplied paths.
	for i := len(nodes) - 1; i >= 0; i-- {
		node := nodes[i]
		node.listed = node.command != nil && !node.command.Hidden
		for _, child := range node.children {
			if child.listed {
				node.listed = true
				break
			}
		}
	}
	return root
}

func (tree *CommandTree) find(words []string) *CommandTree {
	for _, word := range words {
		tree = tree.children[word]
		if tree == nil {
			return nil
		}
	}
	return tree
}

// Lookup includes hidden commands for exact requests. Never fall back to
// a parent, an ambiguous command, or a different spelling.
func (tree *CommandTree) Lookup(words ...string) (Command, bool) {
	node := tree.find(words)
	if node == nil || node.command == nil {
		return Command{}, false
	}
	return *node.command, true
}

// Children returns distinct immediate words in stable listing order.
func (tree *CommandTree) Children(prefix ...string) []string {
	node := tree.find(prefix)
	if node == nil {
		return nil
	}
	var words []string
	for word, child := range node.children {
		if child.listed {
			words = append(words, word)
		}
	}
	slices.Sort(words)
	return words
}
