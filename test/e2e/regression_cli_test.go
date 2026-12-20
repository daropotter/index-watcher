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
