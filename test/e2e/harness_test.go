//go:build e2e && linux

package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Test users (created in /etc/passwd of the container).
const (
	aliceUID  = 1001
	bobUID    = 1002
	sharedGID = 1003 // group "shared": alice and bob are members
)

// who runs a CLI command; nil means root.
type who struct {
	name   string
	uid    uint32
	gid    uint32
	groups []uint32
}

var (
	alice = &who{name: "alice", uid: aliceUID, gid: aliceUID, groups: []uint32{sharedGID}}
	bob   = &who{name: "bob", uid: bobUID, gid: bobUID, groups: []uint32{sharedGID}}
)

// env is the shared test environment: one binary, one config, one daemon.
type env struct {
	base       string // world-traversable root of all test files
	bin        string
	cfgPath    string
	dataDir    string
	socket     string
	plain      string // tree on the container filesystem
	tmpfs      string // tree that is a bind mount of tmpfsStore
	tmpfsStore string // tmpfs mount backing the tmpfs tree
	home       string // tree for permission tests
	logPath    string

	daemon     *exec.Cmd
	daemonDone chan error
}

var theEnv *env

func TestMain(m *testing.M) {
	if os.Geteuid() != 0 {
		fmt.Println("e2e: skipped (must run as root in a privileged Linux container; see test/e2e/run.sh)")
		os.Exit(0)
	}
	e, err := setup()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e setup:", err)
		if e != nil {
			e.dumpLog(os.Stderr, 200)
			e.teardown()
		}
		os.Exit(1)
	}
	theEnv = e
	code := m.Run()
	if err := e.stopDaemon(20 * time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "e2e: stopping the daemon:", err)
		if code == 0 {
			code = 1
		}
	}
	if code != 0 || os.Getenv("IW_E2E_LOG") != "" {
		e.dumpLog(os.Stderr, 300)
	}
	e.teardown()
	os.Exit(code)
}

func setup() (*env, error) {
	base, err := os.MkdirTemp("", "iw-e2e-")
	if err != nil {
		return nil, err
	}
	e := &env{base: base}
	if err := os.Chmod(base, 0o755); err != nil {
		return e, err
	}
	e.bin = filepath.Join(base, "bin", "index-watcher")
	e.cfgPath = filepath.Join(base, "etc", "config.toml")
	e.dataDir = filepath.Join(base, "data")
	e.socket = filepath.Join(base, "run", "iw.sock")
	e.plain = filepath.Join(base, "plain")
	e.tmpfs = filepath.Join(base, "tmpfs")
	e.tmpfsStore = filepath.Join(base, "tmpfs-store")
	e.home = filepath.Join(base, "home")
	e.logPath = filepath.Join(base, "daemon.log")
	for _, d := range []string{filepath.Dir(e.bin), filepath.Dir(e.cfgPath), filepath.Dir(e.socket), e.plain, e.tmpfs, e.tmpfsStore, e.home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return e, err
		}
		if err := os.Chmod(d, 0o755); err != nil {
			return e, err
		}
	}
	if err := createUsers(); err != nil {
		return e, fmt.Errorf("create users: %w", err)
	}

	build := exec.Command("go", "build", "-buildvcs=false", "-o", e.bin, "github.com/daropotter/index-watcher/cmd/index-watcher")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		return e, fmt.Errorf("go build: %v\n%s", err, out)
	}
	if err := os.Chmod(e.bin, 0o755); err != nil {
		return e, err
	}

	// The tmpfs tree must be mounted before the daemon first sees it, so
	// that the recorded mount identity is the tmpfs one.
	if err := unix.Mount("tmpfs", e.tmpfsStore, "tmpfs", 0, "size=32m,mode=0755"); err != nil {
		return e, fmt.Errorf("mount tmpfs: %w", err)
	}
	if err := e.bindTmpfs(); err != nil {
		return e, err
	}

	// Files that exist before the daemon starts are found by the startup scan.
	if err := os.WriteFile(filepath.Join(e.plain, "preexisting.txt"), []byte("was here before\n"), 0o644); err != nil {
		return e, err
	}

	cfg := fmt.Sprintf(`data_dir = %q
socket = %q
node_id = 7
events = ["create", "modify", "attrib", "delete", "move"]
ignore = ["*.swp"]

[hash]
algorithm = "xxh3-128"

[thumbnails]
enabled = true
size = 32
format = "jpeg"
quality = 85

[scan]
on_startup = true
network_interval = "15m"
local_interval = "0"

[[tree]]
path = %q

[[tree]]
path = %q

[[tree]]
path = %q
`, e.dataDir, e.socket, e.plain, e.tmpfs, e.home)
	if err := os.WriteFile(e.cfgPath, []byte(cfg), 0o600); err != nil {
		return e, err
	}
	if err := e.startDaemon(); err != nil {
		return e, err
	}
	if err := e.waitReady(60 * time.Second); err != nil {
		return e, err
	}
	return e, nil
}

func (e *env) bindTmpfs() error {
	if err := unix.Mount(e.tmpfsStore, e.tmpfs, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind mount %s: %w", e.tmpfs, err)
	}
	return nil
}

func (e *env) unbindTmpfs() error {
	var err error
	for range 50 {
		if err = unix.Unmount(e.tmpfs, 0); err == nil || !errors.Is(err, unix.EBUSY) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if errors.Is(err, unix.EBUSY) {
		err = unix.Unmount(e.tmpfs, unix.MNT_DETACH)
	}
	if err != nil {
		return fmt.Errorf("unmount %s: %w", e.tmpfs, err)
	}
	return nil
}

func (e *env) teardown() {
	unix.Unmount(e.tmpfs, unix.MNT_DETACH)
	unix.Unmount(e.tmpfsStore, unix.MNT_DETACH)
	if os.Getenv("IW_E2E_KEEP") == "" {
		os.RemoveAll(e.base)
	} else {
		fmt.Fprintln(os.Stderr, "e2e: keeping", e.base)
	}
}

// createUsers adds alice, bob and the group "shared" to the container's
// user database (idempotent).
func createUsers() error {
	appendLines := func(path string, lines map[string]string) error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var add []string
		for name, line := range lines {
			if !bytes.Contains(b, []byte("\n"+name+":")) && !bytes.HasPrefix(b, []byte(name+":")) {
				add = append(add, line)
			}
		}
		if len(add) == 0 {
			return nil
		}
		slices.Sort(add)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if len(b) > 0 && b[len(b)-1] != '\n' {
			f.WriteString("\n")
		}
		_, err = f.WriteString(strings.Join(add, "\n") + "\n")
		return err
	}
	if err := appendLines("/etc/passwd", map[string]string{
		"alice": fmt.Sprintf("alice:x:%d:%d:Alice:/tmp:/bin/sh", aliceUID, aliceUID),
		"bob":   fmt.Sprintf("bob:x:%d:%d:Bob:/tmp:/bin/sh", bobUID, bobUID),
	}); err != nil {
		return err
	}
	return appendLines("/etc/group", map[string]string{
		"alice":  fmt.Sprintf("alice:x:%d:", aliceUID),
		"bob":    fmt.Sprintf("bob:x:%d:", bobUID),
		"shared": fmt.Sprintf("shared:x:%d:alice,bob", sharedGID),
	})
}

func (e *env) startDaemon() error {
	logf, err := os.OpenFile(e.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	cmd := exec.Command(e.bin, "daemon", "--config", e.cfgPath, "--log-level", "debug")
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Dir = e.base
	if err := cmd.Start(); err != nil {
		logf.Close()
		return fmt.Errorf("start daemon: %w", err)
	}
	e.daemon = cmd
	e.daemonDone = make(chan error, 1)
	go func() {
		err := cmd.Wait()
		logf.Close()
		e.daemonDone <- err
	}()
	return nil
}

func (e *env) stopDaemon(timeout time.Duration) error {
	if e.daemon == nil {
		return nil
	}
	select {
	case err := <-e.daemonDone:
		return fmt.Errorf("daemon exited early: %v", err)
	default:
	}
	e.daemon.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-e.daemonDone:
		if err != nil {
			return fmt.Errorf("daemon exit: %v", err)
		}
		return nil
	case <-time.After(timeout):
		e.daemon.Process.Kill()
		<-e.daemonDone
		return fmt.Errorf("daemon did not stop within %v after SIGTERM", timeout)
	}
}

// dumpLog prints the last lines of the daemon log.
func (e *env) dumpLog(w *os.File, lines int) {
	b, err := os.ReadFile(e.logPath)
	if err != nil {
		return
	}
	all := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	fmt.Fprintf(w, "---- daemon log (last %d lines) ----\n%s\n---- end of daemon log ----\n", len(all), strings.Join(all, "\n"))
}

// waitReady waits until the socket answers and every tree is online.
func (e *env) waitReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		select {
		case err := <-e.daemonDone:
			e.daemonDone <- err
			return fmt.Errorf("daemon exited during startup: %v", err)
		default:
		}
		rows, err := e.statusRows(nil)
		if err == nil {
			online := 0
			for _, r := range rows {
				if r["role"] == "tree" && r["state"] == "online" {
					online++
				}
			}
			if online == 3 {
				return nil
			}
			last = fmt.Sprintf("%d of 3 trees online: %v", online, rows)
		} else {
			last = err.Error()
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("daemon not ready after %v: %s", timeout, last)
}

// run executes the CLI as u (nil = root) and returns stdout, stderr and the
// exit code.
func (e *env) run(u *who, args ...string) (string, string, int) {
	full := append([]string{"--socket", e.socket}, args...)
	if u == nil {
		full = append([]string{"--config", e.cfgPath}, full...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.bin, full...)
	cmd.Dir = e.base
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/tmp", "TZ=UTC"}
	if u != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: u.uid, Gid: u.gid, Groups: u.groups}}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
			stderr.WriteString(err.Error())
		}
	}
	return stdout.String(), stderr.String(), code
}

// ok runs the CLI and fails the test on a non-zero exit.
func (e *env) ok(t *testing.T, u *who, args ...string) string {
	t.Helper()
	out, errOut, code := e.run(u, args...)
	if code != 0 {
		t.Fatalf("%s %v: exit %d\nstderr: %s\nstdout: %s", userName(u), args, code, errOut, out)
	}
	return out
}

func userName(u *who) string {
	if u == nil {
		return "root"
	}
	return u.name
}

// Row is one decoded JSON output row.
type Row map[string]any

// rows runs a query with -o json and decodes the result.
func (e *env) rows(t *testing.T, u *who, args ...string) []Row {
	t.Helper()
	out := e.ok(t, u, append(args, "-o", "json")...)
	var rows []Row
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("%s %v: invalid JSON output: %v\n%s", userName(u), args, err, out)
	}
	return rows
}

func (e *env) statusRows(u *who) ([]Row, error) {
	out, errOut, code := e.run(u, "status", "-o", "json")
	if code != 0 {
		return nil, fmt.Errorf("status: exit %d: %s", code, strings.TrimSpace(errOut))
	}
	var rows []Row
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, fmt.Errorf("status: %v: %s", err, out)
	}
	return rows, nil
}

func roleRow(rows []Row, role string) Row {
	for _, r := range rows {
		if r["role"] == role {
			return r
		}
	}
	return nil
}

func treeRow(rows []Row, path string) Row {
	for _, r := range rows {
		if r["role"] == "tree" && r["path"] == path {
			return r
		}
	}
	return nil
}

// waitIdle waits until the watcher has written no new jobs and the indexer
// has processed everything for several consecutive polls.
func (e *env) waitIdle(t *testing.T) {
	t.Helper()
	time.Sleep(300 * time.Millisecond) // let the watcher see and emit the events
	deadline := time.Now().Add(60 * time.Second)
	var prev string
	stable := 0
	for {
		rows, err := e.statusRows(nil)
		if err != nil {
			t.Fatalf("waitIdle: %v", err)
		}
		ix, w := roleRow(rows, "indexer"), roleRow(rows, "watcher")
		if ix == nil || w == nil {
			t.Fatalf("waitIdle: status lacks roles: %v", rows)
		}
		idle := num(ix["queue_len"]) == 0 && str(ix["scanning"]) == ""
		key := fmt.Sprintf("%v/%v", ix["jobs_processed"], w["jobs_written"])
		if idle && key == prev {
			stable++
			if stable >= 2 {
				return
			}
		} else {
			stable = 0
		}
		prev = key
		if time.Now().After(deadline) {
			t.Fatalf("waitIdle: not idle after 60s: indexer=%v watcher=%v", ix, w)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// waitTreeState polls status until the tree reaches state.
func (e *env) waitTreeState(t *testing.T, path, state string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last Row
	for time.Now().Before(deadline) {
		rows, err := e.statusRows(nil)
		if err != nil {
			t.Fatalf("waitTreeState: %v", err)
		}
		if last = treeRow(rows, path); last != nil && last["state"] == state {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("tree %s did not become %s: %v", path, state, last)
}

// ---- value helpers ----

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func num(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	}
	return -1
}

func paths(rows []Row) []string {
	var out []string
	for _, r := range rows {
		out = append(out, str(r["path"]))
	}
	slices.Sort(out)
	return out
}

func hasPath(rows []Row, p string) bool { return slices.Contains(paths(rows), p) }

func rowFor(rows []Row, p string) Row {
	for _, r := range rows {
		if str(r["path"]) == p {
			return r
		}
	}
	return nil
}

// ---- filesystem helpers ----

func writeFile(t *testing.T, path string, data []byte, mode os.FileMode, uid, gid int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(path, uid, gid); err != nil {
		t.Fatal(err)
	}
}

func mkdir(t *testing.T, path string, mode os.FileMode, uid, gid int) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(path, uid, gid); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 4), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// POSIX ACL xattr (system.posix_acl_access) encoding, version 2.
const (
	aclUserObj  = 0x01
	aclUser     = 0x02
	aclGroupObj = 0x04
	aclGroup    = 0x08
	aclMask     = 0x10
	aclOther    = 0x20
	aclNoID     = 0xffffffff
)

type aclEntry struct {
	tag  uint16
	perm uint16
	id   uint32
}

func aclBlob(entries ...aclEntry) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	return b
}
