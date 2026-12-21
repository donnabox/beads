// Linked only by bd_for_tests. Ordinary bd never imports this catalog.
package main

import (
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog/proposed"
)

func init() { bdpcatalog.RegisterProposedFixture(proposed.Files) }
