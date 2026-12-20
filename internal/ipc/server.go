package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/daropotter/index-watcher/internal/access"
	"github.com/daropotter/index-watcher/internal/engine"
)

// Handler executes one request for the caller c, streaming rows through
// emit. emit fails once the client is gone; ctx is cancelled at the same
// time.
type Handler func(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error) (engine.Summary, error)

// CredsFunc determines the identity of the peer of a connection.
type CredsFunc func(c *net.UnixConn) (access.Creds, error)

// Options tune the server. Zero values select the defaults.
type Options struct {
	Logger         *slog.Logger
	MaxConns       int           // concurrent connections, default 32
	MaxConnsPerUID int           // concurrent connections per non-root uid, default MaxConns/4
	ReadTimeout    time.Duration // for the request line, default 30s
	WriteTimeout   time.Duration // per write, default 30s
	FlushInterval  time.Duration // how often buffered rows are flushed, default 100ms
	SocketMode     os.FileMode   // default 0666
	// RootReserve connections of MaxConns are never given to non-root
	// callers, so that root can always connect (default MaxConns/8; a
	// negative value disables the reserve). The engine likewise keeps part
	// of the database read pool free for root (docs/DESIGN.md §11.4).
	RootReserve int
	// PeerCreds overrides the credential lookup (tests). Default:
	// SO_PEERCRED plus supplementary groups from /proc/<pid>/status.
	PeerCreds CredsFunc
}

func (o *Options) setDefaults() {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.MaxConns <= 0 {
		o.MaxConns = 32
	}
	if o.MaxConnsPerUID <= 0 {
		o.MaxConnsPerUID = max(1, o.MaxConns/4)
	}
	switch {
	case o.RootReserve == 0:
		o.RootReserve = o.MaxConns / 8
	case o.RootReserve < 0:
		o.RootReserve = 0
	}
	o.RootReserve = min(o.RootReserve, o.MaxConns-1)
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = 30 * time.Second
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 30 * time.Second
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = 100 * time.Millisecond
	}
	if o.SocketMode == 0 {
		o.SocketMode = 0o666
	}
	if o.PeerCreds == nil {
		o.PeerCreds = PeerCreds
	}
}

// Server serves the socket protocol.
type Server struct {
	path    string
	ln      *net.UnixListener
	handler Handler
	opt     Options
	log     *slog.Logger

	sem chan struct{}

	mu      sync.Mutex
	perUID  map[uint32]int
	nonRoot int // connections of non-root callers
	conns   map[*net.UnixConn]context.CancelFunc
	closed  bool
	wg      sync.WaitGroup
	closeMu sync.Once
}

// Listen creates the socket at path. A stale socket left by a previous
// process is removed; a live one (another server answers) or a non-socket
// file at path is an error. The socket is made world-accessible (mode 0666
// by default): access control happens per request based on the peer's
// credentials.
func Listen(path string, h Handler, o Options) (*Server, error) {
	o.setDefaults()
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	ln.SetUnlinkOnClose(true)
	if err := os.Chmod(path, o.SocketMode); err != nil {
		ln.Close()
		return nil, fmt.Errorf("chmod %s: %w", path, err)
	}
	return &Server{
		path:    path,
		ln:      ln,
		handler: h,
		opt:     o,
		log:     o.Logger,
		sem:     make(chan struct{}, o.MaxConns),
		perUID:  map[uint32]int{},
		conns:   map[*net.UnixConn]context.CancelFunc{},
	}, nil
}

func removeStaleSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket; refusing to remove it", path)
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		c.Close()
		return fmt.Errorf("socket %s is in use by another process", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket %s: %w", path, err)
	}
	return nil
}

// Path returns the socket path.
func (s *Server) Path() string { return s.path }

// Serve accepts connections until ctx is done or Close is called. It then
// cancels all in-flight requests, waits for their handlers to return and
// returns nil. Other accept failures are returned.
func (s *Server) Serve(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { s.Close() })
	defer stop()
	defer s.wg.Wait()

	var backoff time.Duration
	for {
		conn, err := s.ln.AcceptUnix()
		if err != nil {
			if s.isClosed() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || isTemporary(err) {
				backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
				s.log.Warn("accept failed; retrying", "err", err, "backoff", backoff)
				time.Sleep(backoff)
				continue
			}
			s.Close()
			return fmt.Errorf("accept on %s: %w", s.path, err)
		}
		backoff = 0
		select {
		case s.sem <- struct{}{}:
		default:
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.reject(conn, "server busy: too many concurrent requests, try again later")
			}()
			continue
		}
		cctx, cancel := context.WithCancel(ctx)
		if !s.track(conn, cancel) {
			cancel()
			<-s.sem
			conn.Close()
			return nil
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { <-s.sem }()
			defer s.untrack(conn)
			defer cancel()
			s.serveConn(cctx, conn)
		}()
	}
}

func isTemporary(err error) bool {
	var t interface{ Temporary() bool }
	return errors.As(err, &t) && t.Temporary()
}

func (s *Server) track(c *net.UnixConn, cancel context.CancelFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[c] = cancel
	return true
}

func (s *Server) untrack(c *net.UnixConn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Close stops accepting, removes the socket and cancels in-flight requests.
// It does not wait for handlers; Serve does.
func (s *Server) Close() error {
	var err error
	s.closeMu.Do(func() {
		s.mu.Lock()
		s.closed = true
		for _, cancel := range s.conns {
			cancel()
		}
		s.mu.Unlock()
		err = s.ln.Close()
	})
	return err
}

// reject answers a connection with an error line and closes it.
func (s *Server) reject(conn *net.UnixConn, msg string) {
	defer conn.Close()
	conn.SetWriteDeadline(time.Now().Add(time.Second))
	b, _ := json.Marshal(errorMsg{Error: msg})
	conn.Write(append(b, '\n'))
}

// acquireUID takes a connection slot of a non-root uid. It returns a
// rejection message when the uid or all non-root callers together are at
// their limit.
func (s *Server) acquireUID(uid uint32) string {
	if uid == 0 {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.perUID[uid] >= s.opt.MaxConnsPerUID:
		return "too many concurrent requests from this user, try again later"
	case s.nonRoot >= s.opt.MaxConns-s.opt.RootReserve:
		return "server busy: too many concurrent requests, try again later"
	}
	s.perUID[uid]++
	s.nonRoot++
	return ""
}

func (s *Server) releaseUID(uid uint32) {
	if uid == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nonRoot--
	if s.perUID[uid]--; s.perUID[uid] <= 0 {
		delete(s.perUID, uid)
	}
}

func (s *Server) serveConn(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	// Identity first: groups are read from /proc right at accept time.
	creds, err := s.opt.PeerCreds(conn)
	if err != nil {
		s.log.Warn("cannot determine peer credentials", "err", err)
		s.reject(conn, "cannot determine peer credentials")
		return
	}
	log := s.log.With("uid", creds.UID, "pid", creds.PID)
	if msg := s.acquireUID(creds.UID); msg != "" {
		log.Warn("request rejected", "reason", msg)
		s.reject(conn, msg)
		return
	}
	defer s.releaseUID(creds.UID)

	br := bufio.NewReaderSize(conn, 64<<10)
	conn.SetReadDeadline(time.Now().Add(s.opt.ReadTimeout))
	line, err := readLine(br, MaxRequestSize)
	if err != nil {
		if !errors.Is(err, io.EOF) {
			log.Debug("bad request", "err", err)
			s.reject(conn, "bad request: "+err.Error())
		}
		return
	}
	var msg requestMsg
	dec := json.NewDecoder(bytes.NewReader(line))
	if err := dec.Decode(&msg); err != nil || msg.Request == nil {
		if err == nil {
			err = errors.New(`missing "request"`)
		}
		s.reject(conn, "bad request: "+err.Error())
		return
	}
	conn.SetReadDeadline(time.Time{})

	// The client sends nothing after the request; EOF or an error on the
	// read side means it went away.
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var clientGone atomic.Bool
	go func() {
		io.Copy(io.Discard, br)
		clientGone.Store(true)
		cancel()
	}()

	w := newRespWriter(conn, s.opt.WriteTimeout)
	stopFlusher := w.startFlusher(s.opt.FlushInterval)
	emit := func(r engine.Row) error {
		if err := reqCtx.Err(); err != nil {
			return err
		}
		return w.write(rowMsg{Row: r})
	}

	start := time.Now()
	op := msg.Request.Op
	sum, herr := s.call(reqCtx, msg.Request, creds, emit, log)
	stopFlusher()
	if clientGone.Load() {
		log.Debug("client went away", "op", op, "took", time.Since(start))
		return
	}
	switch {
	case herr != nil && ctx.Err() != nil:
		w.write(errorMsg{Error: "the daemon is shutting down"})
	case herr != nil:
		em := errorMsg{Error: herr.Error()}
		var ue *engine.UsageError
		if errors.As(herr, &ue) {
			em.Kind = KindUsage
		}
		w.write(em)
	default:
		w.write(summaryMsg{Summary: sum})
	}
	if err := w.flush(); err != nil {
		log.Debug("writing response failed", "op", op, "err", err)
		return
	}
	log.Debug("request done", "op", op, "count", sum.Count, "err", herr, "took", time.Since(start))
}

// call runs the handler, converting panics into errors.
func (s *Server) call(ctx context.Context, req *engine.Request, c access.Creds, emit func(engine.Row) error, log *slog.Logger) (sum engine.Summary, err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("request handler panicked", "op", req.Op, "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("internal error while handling %q request", req.Op)
		}
	}()
	return s.handler(ctx, req, c, emit)
}

// readLine reads one '\n'-terminated line of at most limit bytes (without
// the newline). A final line without a newline is accepted at EOF.
func readLine(br *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		buf = append(buf, chunk...)
		n := len(buf)
		if err == nil {
			n-- // the newline
		}
		if n > limit {
			return nil, fmt.Errorf("line longer than %d bytes", limit)
		}
		switch {
		case err == nil:
			return bytes.TrimRight(buf, "\r\n"), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(bytes.TrimSpace(buf)) > 0:
			return bytes.TrimRight(buf, "\r\n"), nil
		default:
			return nil, err
		}
	}
}

// respWriter serializes response lines into a buffered writer that is shared
// between the handler goroutine and the periodic flusher.
type respWriter struct {
	mu    sync.Mutex
	bw    *bufio.Writer
	err   error // sticky write error
	dirty bool
}

// deadlineWriter sets a fresh write deadline before every write.
type deadlineWriter struct {
	c       net.Conn
	timeout time.Duration
}

func (d deadlineWriter) Write(p []byte) (int, error) {
	d.c.SetWriteDeadline(time.Now().Add(d.timeout))
	return d.c.Write(p)
}

func newRespWriter(c net.Conn, timeout time.Duration) *respWriter {
	return &respWriter{bw: bufio.NewWriterSize(deadlineWriter{c, timeout}, 64<<10)}
}

func (w *respWriter) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if _, err := w.bw.Write(b); err != nil {
		w.err = err
		return err
	}
	if err := w.bw.WriteByte('\n'); err != nil {
		w.err = err
		return err
	}
	w.dirty = true
	return nil
}

func (w *respWriter) flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if !w.dirty {
		return nil
	}
	if err := w.bw.Flush(); err != nil {
		w.err = err
		return err
	}
	w.dirty = false
	return nil
}

func (w *respWriter) failed() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// startFlusher flushes buffered rows every interval until the returned stop
// function is called (stop waits for the flusher to exit).
func (w *respWriter) startFlusher(interval time.Duration) (stop func()) {
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if w.flush() != nil {
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		<-exited
	}
}
