package cli

import (
	"strings"
	"testing"

	"github.com/daropotter/index-watcher/internal/ipc"
)

// An error the daemon marks as a usage error exits with 2, as the same
// error does with --direct; other daemon errors exit with 1. Errors of
// daemons that predate the marking still exit with 2 for expressions.
func TestRemoteUsageErrorExitCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *ipc.RemoteError
		args []string
		code int
	}{
		{"usage", &ipc.RemoteError{Message: `unknown field "x" for dupes`, Usage: true}, []string{"dupes", "/t"}, ExitUsage},
		{"usage admin", &ipc.RemoteError{Message: "/x is not inside a configured tree", Usage: true}, []string{"rescan", "/x"}, ExitUsage},
		{"other", &ipc.RemoteError{Message: "database is locked"}, []string{"dupes", "/t"}, ExitError},
		{"old daemon expression", &ipc.RemoteError{Message: "expression: column 8: unknown value"}, []string{"find", "/t", "--where", "kind = x"}, ExitUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeBackend{err: tc.err}
			r := runCLI(t, fb, 0, tc.args...)
			if r.code != tc.code {
				t.Fatalf("exit %d, want %d (stderr %q)", r.code, tc.code, r.stderr)
			}
			if !strings.Contains(r.stderr, tc.err.Message) {
				t.Errorf("stderr %q lacks the daemon's message", r.stderr)
			}
		})
	}
}
