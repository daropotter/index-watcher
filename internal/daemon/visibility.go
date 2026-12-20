package daemon

import (
	"github.com/daropotter/index-watcher/internal/access"
)

// newVisibility returns a function reporting whether caller c may see that
// a path exists, judged by the live filesystem (used for tree roots, whose
// ancestors lie outside every tree; docs/DESIGN.md §10).
func newVisibility(c access.Creds) func(string) bool {
	if c.IsRoot() {
		return func(string) bool { return true }
	}
	k := access.NewChecker(c, livePerm)
	return k.Visible
}
