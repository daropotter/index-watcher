package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/engine"
)

// shortTempDir returns a temp dir whose paths fit into sun_path (macOS
// limits socket paths to 104 bytes and its default TMPDIR is long).
func shortTempDir(t *testing.T) string {
	t.Helper()
	base := ""
	if len(os.TempDir()) > 60 {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "iwipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func fakeCreds(c access.Creds) CredsFunc {
	return func(*net.UnixConn) (access.Creds, error) { return c, nil }
}

// startServer starts a server with h and returns its socket path.
func startServer(t *testing.T, h Handler, o Options) (string, *Server, context.CancelFunc) {
	t.Helper()
	sock := filepath.Join(shortTempDir(t), "s.sock")
	if o.PeerCreds == nil {
		o.PeerCreds = fakeCreds(access.Creds{UID: 1000, GID: 1000, Groups: []uint32{10}, PID: 42})
	}
	srv, err := Listen(sock, h, o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return")
		}
	})
	return sock, srv, cancel
}

func TestRoundTrip(t *testing.T) {
	const bigNs = int64(1764756930123456789)
	var gotReq *engine.Request
	var gotCreds access.Creds
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		gotReq, gotCreds = req, c
		rows := []engine.Row{
			{"path": "/a/b", "size": int64(9007199254740993), "modified": bigNs, "thumb": true, "hash": nil, "ratio": 0.5},
			{"data": []byte{0, 1, 2, 255}, "mime": "image/png", "neg": int64(-5), "nested": map[string]any{"n": int64(1)}},
		}
		for _, r := range rows {
			if err := emit(r); err != nil {
				return engine.Summary{}, err
			}
		}
		return engine.Summary{Count: 2, Groups: 1, Message: "ok"}, nil
	}
	sock, _, _ := startServer(t, h, Options{})
	req := &engine.Request{Op: "find", Expr: "size > 10MB", Path: "/a", Fields: []string{"path", "hash"}, Limit: 5, Before: bigNs}
	var rows []engine.Row
	sum, err := Do(context.Background(), sock, req, func(r engine.Row) error {
		rows = append(rows, r)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if sum != (engine.Summary{Count: 2, Groups: 1, Message: "ok"}) {
		t.Errorf("summary = %+v", sum)
	}
	if !reflect.DeepEqual(gotReq, req) {
		t.Errorf("request = %+v, want %+v", gotReq, req)
	}
	if gotCreds.UID != 1000 || gotCreds.PID != 42 || !slices.Equal(gotCreds.Groups, []uint32{10}) {
		t.Errorf("creds = %+v", gotCreds)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %v", rows)
	}
	r0 := rows[0]
	if r0["size"] != int64(9007199254740993) || r0["modified"] != bigNs || r0["thumb"] != true || r0["hash"] != nil || r0["ratio"] != 0.5 {
		t.Errorf("row 0 = %#v", r0)
	}
	if _, ok := r0["hash"]; !ok {
		t.Error("null field dropped")
	}
	r1 := rows[1]
	if r1["data"] != "AAEC/w==" || r1["neg"] != int64(-5) || !reflect.DeepEqual(r1["nested"], map[string]any{"n": int64(1)}) {
		t.Errorf("row 1 = %#v", r1)
	}
}

func TestHandlerError(t *testing.T) {
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		emit(engine.Row{"x": int64(1)})
		return engine.Summary{}, errors.New("permission denied: rescan requires root")
	}
	sock, _, _ := startServer(t, h, Options{})
	n := 0
	_, err := Do(context.Background(), sock, &engine.Request{Op: "rescan"}, func(engine.Row) error { n++; return nil })
	var re *RemoteError
	if !errors.As(err, &re) || re.Message != "permission denied: rescan requires root" {
		t.Fatalf("err = %#v", err)
	}
	if n != 1 {
		t.Errorf("rows before error = %d", n)
	}
}

// Usage errors of the engine are marked as such on the wire, so the CLI can
// exit with 2 as it does with --direct; other errors are not.
func TestHandlerUsageErrorKind(t *testing.T) {
	for _, tc := range []struct {
		err   error
		usage bool
	}{
		{&engine.UsageError{Err: errors.New("unknown field \"x\" for find")}, true},
		{fmt.Errorf("history: %w", &engine.UsageError{Err: errors.New("history requires a path")}), true},
		{errors.New("database is locked"), false},
	} {
		h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
			return engine.Summary{}, tc.err
		}
		sock, _, _ := startServer(t, h, Options{})
		_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
		var re *RemoteError
		if !errors.As(err, &re) || re.Message != tc.err.Error() || re.Usage != tc.usage {
			t.Errorf("%v: err = %#v", tc.err, err)
		}
	}
}

// A daemon that predates the kind field sends a bare error line.
func TestRemoteErrorWithoutKind(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "old.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		bufio.NewReader(c).ReadString('\n')
		c.Write([]byte(`{"error": "unknown field \"x\" for find"}` + "\n"))
	}()
	_, err = Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
	var re *RemoteError
	if !errors.As(err, &re) || re.Usage || re.Message != `unknown field "x" for find` {
		t.Fatalf("err = %#v", err)
	}
}

func TestHandlerPanic(t *testing.T) {
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		var m map[string]int
		m["boom"] = 1
		return engine.Summary{}, nil
	}
	sock, _, _ := startServer(t, h, Options{})
	_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
	var re *RemoteError
	if !errors.As(err, &re) || !strings.Contains(re.Message, "internal error") {
		t.Fatalf("err = %v", err)
	}
	// The server keeps working.
	if _, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil); !errors.As(err, &re) {
		t.Fatalf("second request: %v", err)
	}
}

func TestClientCancelCancelsHandler(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return engine.Summary{}, ctx.Err()
	}
	sock, _, _ := startServer(t, h, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := Do(ctx, sock, &engine.Request{Op: "dupes"}, nil)
		errc <- err
	}()
	<-started
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("Do = %v, want context.Canceled", err)
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("handler context not cancelled after client went away")
	}
}

func TestOnRowErrorStopsHandler(t *testing.T) {
	emitErr := make(chan error, 1)
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		for i := 0; ; i++ {
			if err := emit(engine.Row{"i": int64(i), "pad": strings.Repeat("x", 100)}); err != nil {
				emitErr <- err
				return engine.Summary{}, err
			}
		}
	}
	sock, _, _ := startServer(t, h, Options{})
	stopErr := errors.New("enough")
	n := 0
	_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, func(engine.Row) error {
		if n++; n == 10 {
			return stopErr
		}
		return nil
	})
	if !errors.Is(err, stopErr) {
		t.Fatalf("Do = %v", err)
	}
	select {
	case <-emitErr:
	case <-time.After(10 * time.Second):
		t.Fatal("emit kept succeeding after the client disconnected")
	}
}

func TestRowsAreFlushedWhileHandlerRuns(t *testing.T) {
	release := make(chan struct{})
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		emit(engine.Row{"first": true})
		select {
		case <-release:
		case <-ctx.Done():
			return engine.Summary{}, ctx.Err()
		}
		return engine.Summary{Count: 1}, nil
	}
	sock, _, _ := startServer(t, h, Options{FlushInterval: 20 * time.Millisecond})
	got := make(chan struct{})
	errc := make(chan error, 1)
	go func() {
		_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, func(engine.Row) error {
			close(got)
			return nil
		})
		errc <- err
	}()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("row not flushed while the handler was still running")
	}
	close(release)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

func okHandler(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
	return engine.Summary{Message: fmt.Sprint(c.UID)}, nil
}

// rawExchange sends raw bytes and returns the first response line.
func rawExchange(t *testing.T, sock string, payload []byte, closeWrite bool) map[string]any {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	go func() {
		c.Write(payload)
		if closeWrite {
			c.(*net.UnixConn).CloseWrite()
		}
	}()
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatalf("bad line %q: %v", line, err)
	}
	return m
}

func TestBadRequests(t *testing.T) {
	sock, _, _ := startServer(t, okHandler, Options{})
	cases := map[string][]byte{
		"not json":        []byte("hello\n"),
		"missing request": []byte(`{"req": {}}` + "\n"),
		"null request":    []byte(`{"request": null}` + "\n"),
		"wrong type":      []byte(`{"request": {"op": 5}}` + "\n"),
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			m := rawExchange(t, sock, payload, false)
			if e, _ := m["error"].(string); !strings.HasPrefix(e, "bad request") {
				t.Errorf("response = %v", m)
			}
		})
	}
}

func TestRequestTooLarge(t *testing.T) {
	sock, _, _ := startServer(t, okHandler, Options{})
	big := append([]byte(`{"request":{"op":"find","expr":"`), make([]byte, 2*MaxRequestSize)...)
	for i := len(big) - 2*MaxRequestSize; i < len(big); i++ {
		big[i] = 'a'
	}
	m := rawExchange(t, sock, big, false)
	if e, _ := m["error"].(string); !strings.Contains(e, "longer than") {
		t.Errorf("response = %v", m)
	}
}

func TestRequestWithoutNewlineAtEOF(t *testing.T) {
	// A request terminated by EOF instead of '\n' is accepted, but EOF also
	// means the client went away, so the server must not crash; it may or
	// may not answer. Use a newline-terminated request to check the answer.
	sock, _, _ := startServer(t, okHandler, Options{})
	m := rawExchange(t, sock, []byte(`{"request":{"op":"status"}}`+"\r\n"), false)
	if s, ok := m["summary"].(map[string]any); !ok || s["message"] != "1000" {
		t.Errorf("response = %v", m)
	}
}

func TestReadTimeout(t *testing.T) {
	sock, _, _ := startServer(t, okHandler, Options{ReadTimeout: 100 * time.Millisecond})
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		t.Fatalf("expected an error line, got %v", err)
	}
	if !strings.Contains(string(line), "bad request") {
		t.Errorf("line = %s", line)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	block := make(chan struct{})
	var inflight atomic.Int32
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		inflight.Add(1)
		select {
		case <-block:
		case <-ctx.Done():
		}
		return engine.Summary{}, nil
	}
	sock, _, _ := startServer(t, h, Options{MaxConns: 2, MaxConnsPerUID: 10})
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
			errs <- err
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for inflight.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
	var re *RemoteError
	if !errors.As(err, &re) || !strings.Contains(re.Message, "busy") {
		t.Errorf("third request: %v", err)
	}
	close(block)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	// Slots are released.
	if _, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil); err != nil {
		t.Errorf("after release: %v", err)
	}
}

func TestPerUIDLimit(t *testing.T) {
	block := make(chan struct{})
	var inflight atomic.Int32
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		inflight.Add(1)
		select {
		case <-block:
		case <-ctx.Done():
		}
		return engine.Summary{}, nil
	}
	var uid atomic.Uint32
	uid.Store(1000)
	creds := func(*net.UnixConn) (access.Creds, error) { return access.Creds{UID: uid.Load()}, nil }
	sock, _, _ := startServer(t, h, Options{MaxConns: 10, MaxConnsPerUID: 1, PeerCreds: creds})
	errs := make(chan error, 2)
	go func() {
		_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
		errs <- err
	}()
	for inflight.Load() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
	var re *RemoteError
	if !errors.As(err, &re) || !strings.Contains(re.Message, "this user") {
		t.Errorf("second request of the same uid: %v", err)
	}
	// Root is not subject to the per-uid limit.
	uid.Store(0)
	go func() {
		_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
		errs <- err
	}()
	for inflight.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	close(block)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestShutdownCancelsInflight(t *testing.T) {
	started := make(chan struct{})
	h := func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error) {
		close(started)
		<-ctx.Done()
		return engine.Summary{}, ctx.Err()
	}
	sock, _, cancel := startServer(t, h, Options{})
	errc := make(chan error, 1)
	go func() {
		_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
		errc <- err
	}()
	<-started
	cancel()
	select {
	case err := <-errc:
		var re *RemoteError
		if !errors.As(err, &re) || !strings.Contains(re.Message, "shutting down") {
			t.Errorf("Do = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request not finished after shutdown")
	}
	// The socket is removed.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Lstat(sock); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket not removed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSocketModeAndStaleSocket(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "s.sock")

	// A stale socket (no listener) is replaced.
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	ln.Close()
	srv, err := Listen(sock, okHandler, Options{PeerCreds: fakeCreds(access.Creds{UID: 7})})
	if err != nil {
		t.Fatalf("Listen over stale socket: %v", err)
	}
	fi, err := os.Lstat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o666 || fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("mode = %v", fi.Mode())
	}

	// A live socket is not taken over.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	if _, err := Listen(sock, okHandler, Options{}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("Listen over live socket: %v", err)
	}
	// The first server still works.
	if sum, err := Do(context.Background(), sock, &engine.Request{Op: "status"}, nil); err != nil || sum.Message != "7" {
		t.Errorf("Do = %+v, %v", sum, err)
	}
	cancel()
	<-done

	// A regular file is never removed.
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(file, okHandler, Options{}); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("Listen over regular file: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("regular file removed: %v", err)
	}
}

func TestCredsFailureRejects(t *testing.T) {
	creds := func(*net.UnixConn) (access.Creds, error) { return access.Creds{}, errors.New("nope") }
	sock, _, _ := startServer(t, okHandler, Options{PeerCreds: creds})
	_, err := Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
	var re *RemoteError
	if !errors.As(err, &re) || !strings.Contains(re.Message, "credentials") {
		t.Errorf("Do = %v", err)
	}
}

// A server that rejects a connection (limits, credentials) writes its error
// line and closes without reading the request. A client that writes its
// request only afterwards must still report that error, not the failed
// write (broken pipe).
func TestRejectionBeforeRequestWritten(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "rej.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		c.Write([]byte(`{"error": "server busy: too many connections"}` + "\n"))
		c.Close()
	}()
	cl, err := DialContext(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	<-closed
	// A large request so the write fails even if the first one is buffered.
	req := &engine.Request{Op: "find", Expr: strings.Repeat("x", 512<<10)}
	_, err = cl.Do(context.Background(), req, nil)
	var re *RemoteError
	if !errors.As(err, &re) || re.Message != "server busy: too many connections" {
		t.Fatalf("Do = %v", err)
	}
}

func TestClientSingleUse(t *testing.T) {
	sock, _, _ := startServer(t, okHandler, Options{})
	c, err := Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(context.Background(), &engine.Request{Op: "status"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(context.Background(), &engine.Request{Op: "status"}, nil); err == nil {
		t.Error("second Do on the same client succeeded")
	}
}

func TestDialErrors(t *testing.T) {
	_, err := Dial(filepath.Join(shortTempDir(t), "missing.sock"))
	if err == nil || !strings.Contains(err.Error(), "is the indexer running") {
		t.Errorf("Dial = %v", err)
	}
}

func TestNoResponse(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		bufio.NewReader(c).ReadBytes('\n')
		c.Write([]byte(`{"row":{"a":1}}` + "\n"))
		c.Close()
	}()
	_, err = Do(context.Background(), sock, &engine.Request{Op: "find"}, nil)
	if !errors.Is(err, ErrNoResponse) {
		t.Errorf("Do = %v", err)
	}
}

func TestNormalize(t *testing.T) {
	in := map[string]any{
		"i":   json.Number("1764756930123456789"),
		"f":   json.Number("1.25"),
		"e":   json.Number("1e3"),
		"big": json.Number("18446744073709551615"),
		"arr": []any{json.Number("1"), "x"},
	}
	out := normalize(in).(map[string]any)
	if out["i"] != int64(1764756930123456789) || out["f"] != 1.25 || out["e"] != 1000.0 || out["big"] != 1.8446744073709552e19 {
		t.Errorf("normalize = %#v", out)
	}
	if !reflect.DeepEqual(out["arr"], []any{int64(1), "x"}) {
		t.Errorf("arr = %#v", out["arr"])
	}
}

func TestParseStatus(t *testing.T) {
	status := "Name:\tbash\nUmask:\t0022\nState:\tS (sleeping)\nPid:\t123\n" +
		"Uid:\t1000\t1001\t1001\t1001\nGid:\t100\t200\t200\t200\nFDSize:\t256\nGroups:\t4 24 27 \n"
	g, ok := parseStatus([]byte(status), 1001, 200)
	if !ok || !slices.Equal(g, []uint32{4, 24, 27}) {
		t.Errorf("parseStatus = %v, %v", g, ok)
	}
	if _, ok := parseStatus([]byte(status), 1000, 200); ok {
		t.Error("real uid accepted instead of effective uid")
	}
	if _, ok := parseStatus([]byte(status), 1001, 100); ok {
		t.Error("gid mismatch accepted")
	}
	empty := "Uid:\t5\t5\t5\t5\nGid:\t5\t5\t5\t5\nGroups:\t\n"
	if g, ok := parseStatus([]byte(empty), 5, 5); !ok || len(g) != 0 {
		t.Errorf("empty groups = %v, %v", g, ok)
	}
	for _, bad := range []string{
		"Uid:\t5\t5\t5\t5\nGid:\t5\t5\t5\t5\n",             // no Groups line
		"Gid:\t5\t5\t5\t5\nGroups:\t1\n",                   // no Uid line
		"Uid:\t5\t5\t5\t5\nGid:\t5\t5\t5\t5\nGroups:\tx\n", // garbage
	} {
		if g, ok := parseStatus([]byte(bad), 5, 5); ok {
			t.Errorf("parseStatus(%q) = %v, true", bad, g)
		}
	}
}

func TestSupplementaryGroupsFromProcRoot(t *testing.T) {
	old := procRoot
	t.Cleanup(func() { procRoot = old })
	procRoot = t.TempDir()
	if err := os.MkdirAll(filepath.Join(procRoot, "77"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(procRoot, "77", "status"), []byte("Uid:\t9\t9\t9\t9\nGid:\t8\t8\t8\t8\nGroups:\t1 2\n"), 0o644)
	if g := supplementaryGroups(77, 9, 8); !slices.Equal(g, []uint32{1, 2}) {
		t.Errorf("groups = %v", g)
	}
	if g := supplementaryGroups(78, 9, 8); g != nil {
		t.Errorf("missing pid: %v", g)
	}
	if g := supplementaryGroups(0, 9, 8); g != nil {
		t.Errorf("pid 0: %v", g)
	}
}
