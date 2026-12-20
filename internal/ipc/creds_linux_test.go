//go:build linux

package ipc

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/engine"
)

func whoamiHandler(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
	g := slices.Clone(c.Groups)
	slices.Sort(g)
	return engine.Summary{Message: fmt.Sprintf("%d %d %d %v", c.UID, c.GID, c.PID, g)}, nil
}

func TestPeerCredsSelf(t *testing.T) {
	var got access.Creds
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		got = c
		return engine.Summary{}, nil
	}
	sock, _, _ := startServer(t, h, Options{PeerCreds: PeerCreds})
	if _, err := Do(context.Background(), sock, &engine.Request{Op: "whoami"}, nil); err != nil {
		t.Fatal(err)
	}
	if got.UID != uint32(os.Geteuid()) || got.GID != uint32(os.Getegid()) || got.PID != int32(os.Getpid()) {
		t.Errorf("creds = %+v", got)
	}
	want, _ := os.Getgroups()
	var wantU []uint32
	for _, g := range want {
		wantU = append(wantU, uint32(g))
	}
	slices.Sort(wantU)
	gotG := slices.Clone(got.Groups)
	slices.Sort(gotG)
	if !slices.Equal(gotG, wantU) {
		t.Errorf("groups = %v, want %v", gotG, wantU)
	}
}

func TestPeerCredsOtherUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to switch users")
	}
	dir := shortTempDir(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "s.sock")
	srv, err := Listen(sock, whoamiHandler, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	defer func() { cancel(); <-done }()

	// Copy the test binary somewhere the unprivileged user can execute it.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "child")
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.OpenFile(bin, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	src.Close()
	dst.Close()

	cases := []struct {
		uid, gid uint32
		groups   []uint32
		want     string
	}{
		{4242, 4343, []uint32{5002, 5001}, "4242 4343 %d [5001 5002]"},
		{4244, 4244, nil, "4244 4244 %d []"},
	}
	for _, tc := range cases {
		cmd := exec.Command(bin, "-test.run=^$")
		cmd.Env = append(os.Environ(), childSocketEnv+"="+sock)
		cmd.Dir = dir
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: tc.uid, Gid: tc.gid, Groups: tc.groups}}
		var stderr []byte
		out, err := cmd.Output()
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		if err != nil {
			t.Fatalf("child as %d: %v: %s", tc.uid, err, stderr)
		}
		want := fmt.Sprintf(tc.want, cmd.Process.Pid)
		if string(out) != want {
			t.Errorf("child as %d: server saw %q, want %q", tc.uid, out, want)
		}
	}
}
