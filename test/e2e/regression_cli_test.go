//go:build e2e && linux

package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 'config set socket' while the daemon runs: the daemon keeps its socket
// until it restarts, so the CLI must notify it on that socket, say that a
// restart is needed, and keep reaching it (the CLI relies on the
// configuration here, no --socket).
func TestCLIConfigSetSocketKeepsDaemonReachable(t *testing.T) {
	e := theEnv
	orig, err := os.ReadFile(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.WriteFile(e.cfgPath, orig, 0o600)
		os.Remove(filepath.Join(e.dataDir, "cli-active-socket"))
		time.Sleep(500 * time.Millisecond)
	})

	newSock := filepath.Join(filepath.Dir(e.socket), "other.sock")
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(e.bin, "--config", e.cfgPath, "config", "set", "socket", newSock)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("config set socket: %v\n%s%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "the daemon reloaded the configuration") || strings.Contains(stderr.String(), "not running") {
		t.Errorf("the running daemon was not notified on its socket:\n%s%s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "socket takes effect only when the daemons restart") {
		t.Errorf("no restart note:\n%s", stderr.String())
	}
	time.Sleep(500 * time.Millisecond)
	q := exec.Command(e.bin, "--config", e.cfgPath, "ls", "-f", "path")
	if out, err := q.CombinedOutput(); err != nil || !strings.Contains(string(out), e.plain) {
		t.Errorf("after 'config set socket' the CLI no longer reaches the running daemon: %v\n%s", err, out)
	}
}

// An ignore pattern the daemons cannot compile is rejected by 'config set'
// (usage error) and never saved; a comma inside a character class does not
// split the list.
func TestCLIConfigSetIgnoreValidated(t *testing.T) {
	e := theEnv
	orig, err := os.ReadFile(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.WriteFile(e.cfgPath, orig, 0o600); time.Sleep(500 * time.Millisecond) })

	if _, errOut, code := e.run(nil, "config", "set", "ignore", "*.tmp,[a"); code != 2 || !strings.Contains(errOut, `"[a"`) {
		t.Errorf("invalid pattern: exit %d, %s", code, errOut)
	}
	if now, _ := os.ReadFile(e.cfgPath); !bytes.Equal(now, orig) {
		t.Errorf("configuration changed by a rejected pattern:\n%s", now)
	}
	e.ok(t, nil, "config", "set", "ignore", "*.swp,[a,b]*.tmp")
	if got := strings.TrimSpace(e.ok(t, nil, "config", "get", "ignore")); got != "*.swp,[a,b]*.tmp" {
		t.Errorf("ignore = %q", got)
	}
	// The daemon is still alive and answering.
	e.ok(t, nil, "status")
}

// A request the engine rejects as a usage error exits with 2 whether the
// CLI goes through the daemon or reads the database with --direct; the
// daemon marks such errors on the wire (DESIGN §11.4). Every case here is
// checked by the engine only (the CLI has no local check that would exit
// with 2 before anything is sent) and its message lacks the "expression: "
// prefix the CLI also recognizes, so only the wire marking yields 2.
func TestCLIDaemonUsageErrorsExit2(t *testing.T) {
	e := theEnv
	outside := filepath.Join(e.base, "not-a-tree")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"rescan", outside}
	_, viaDaemon, code := e.run(nil, args...)
	_, viaDirect, codeDirect := e.run(nil, append([]string{"--direct"}, args...)...)
	if code != 2 || codeDirect != 2 || !strings.Contains(viaDaemon, "not inside a configured tree") {
		t.Errorf("%v: exit %d via the daemon (%q), %d with --direct (%q); want 2 for both",
			args, code, viaDaemon, codeDirect, viaDirect)
	}
	// Root-only ops from a non-root user, rejected by the daemon.
	for _, args := range [][]string{{"rescan"}, {"prune", "--before", "1d"}} {
		if _, errOut, code := e.run(bob, args...); code != 2 || !strings.Contains(errOut, "requires root") {
			t.Errorf("bob %v: exit %d %q", args, code, errOut)
		}
	}
	// A root-only command checked by the CLI itself exits with 2 as well.
	if _, errOut, code := e.run(bob, "tree", "add", outside); code != 2 || !strings.Contains(errOut, "requires root") {
		t.Errorf("bob tree add: exit %d %q", code, errOut)
	}
	// Other daemon errors still exit with 1, including a path the index
	// does not know (README: "reported ... with exit code 1"), both ways.
	missing := filepath.Join(e.plain, "no-such-file.png")
	for _, args := range [][]string{{"history", missing}, {"thumb", missing, "-o", "-"}} {
		_, errOut, code := e.run(nil, args...)
		_, errDirect, codeDirect := e.run(nil, append([]string{"--direct"}, args...)...)
		if code != 1 || codeDirect != 1 {
			t.Errorf("%v: exit %d via the daemon (%q), %d with --direct (%q); want 1 for both",
				args, code, errOut, codeDirect, errDirect)
		}
	}
}
