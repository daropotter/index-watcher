package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/daropotter/index-watcher/internal/engine"
)

// ErrNoResponse means the daemon closed the connection without a summary
// or an error line.
var ErrNoResponse = errors.New("the daemon closed the connection without a complete response")

// Client is one connection to the daemon. The protocol carries one request
// per connection, so a Client can be used for a single Do call.
type Client struct {
	conn   *net.UnixConn
	socket string

	mu   sync.Mutex
	used bool
}

// Dial connects to the daemon socket.
func Dial(socket string) (*Client, error) {
	return DialContext(context.Background(), socket)
}

// DialContext connects to the daemon socket, honouring ctx.
func DialContext(ctx context.Context, socket string) (*Client, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, dialError(socket, err)
	}
	return &Client{conn: c.(*net.UnixConn), socket: socket}, nil
}

func dialError(socket string, err error) error {
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("cannot connect to the index-watcher daemon at %s (is the indexer running?): %w", socket, err)
	case errors.Is(err, syscall.EACCES):
		return fmt.Errorf("cannot connect to the index-watcher daemon at %s: permission denied", socket)
	}
	return fmt.Errorf("cannot connect to the index-watcher daemon at %s: %w", socket, err)
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// Do sends req and calls onRow for every row until the daemon sends the
// summary (returned) or an error (returned as *RemoteError). If onRow
// returns an error, the connection is closed (the daemon cancels the
// request) and that error is returned. Cancelling ctx aborts the request.
// Numbers in rows are int64 when integral, otherwise float64.
func (c *Client) Do(ctx context.Context, req *engine.Request, onRow func(engine.Row) error) (engine.Summary, error) {
	c.mu.Lock()
	if c.used {
		c.mu.Unlock()
		return engine.Summary{}, errors.New("ipc: client already used; dial again for another request")
	}
	c.used = true
	c.mu.Unlock()
	defer c.conn.Close()

	if req == nil {
		return engine.Summary{}, errors.New("ipc: nil request")
	}
	// Unblock any pending read/write when ctx is cancelled.
	stop := context.AfterFunc(ctx, func() { c.conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	fail := func(err error) (engine.Summary, error) {
		if ctx.Err() != nil {
			return engine.Summary{}, ctx.Err()
		}
		return engine.Summary{}, err
	}

	b, err := json.Marshal(requestMsg{Request: req})
	if err != nil {
		return engine.Summary{}, fmt.Errorf("encode request: %w", err)
	}
	if len(b) > MaxRequestSize {
		return engine.Summary{}, fmt.Errorf("request too large (%d bytes)", len(b))
	}
	if _, err := c.conn.Write(append(b, '\n')); err != nil {
		// The server may have rejected the connection (limits, peer
		// credentials) and closed it before the request was written; its
		// error line is still readable and says why.
		if re := c.rejection(); re != nil && ctx.Err() == nil {
			return engine.Summary{}, re
		}
		return fail(fmt.Errorf("send request to %s: %w", c.socket, err))
	}

	br := bufio.NewReaderSize(c.conn, 64<<10)
	for {
		line, err := readLine(br, MaxResponseLine)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return fail(ErrNoResponse)
			}
			return fail(fmt.Errorf("read response from %s: %w", c.socket, err))
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var msg responseMsg
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&msg); err != nil {
			return fail(fmt.Errorf("decode response: %w", err))
		}
		switch {
		case msg.Error != nil:
			return engine.Summary{}, &RemoteError{Message: *msg.Error, Usage: msg.Kind == KindUsage}
		case msg.Summary != nil:
			return *msg.Summary, nil
		case msg.Row != nil:
			normalize(msg.Row)
			if onRow != nil {
				if err := onRow(engine.Row(msg.Row)); err != nil {
					return engine.Summary{}, err
				}
			}
		default:
			return fail(fmt.Errorf("unexpected response line: %.200s", line))
		}
	}
}

// Do dials socket, executes one request and closes the connection.
func Do(ctx context.Context, socket string, req *engine.Request, onRow func(engine.Row) error) (engine.Summary, error) {
	c, err := DialContext(ctx, socket)
	if err != nil {
		return engine.Summary{}, err
	}
	return c.Do(ctx, req, onRow)
}

// rejectionTimeout bounds the read of a rejection after a failed write.
const rejectionTimeout = time.Second

// rejection reads the error line a server sent when it rejected the
// connection without reading the request. It returns nil if there is none.
func (c *Client) rejection() *RemoteError {
	c.conn.SetReadDeadline(time.Now().Add(rejectionTimeout))
	line, err := readLine(bufio.NewReader(c.conn), MaxResponseLine)
	if err != nil && len(line) == 0 {
		return nil
	}
	var msg responseMsg
	if json.Unmarshal(line, &msg) != nil || msg.Error == nil {
		return nil
	}
	return &RemoteError{Message: *msg.Error, Usage: msg.Kind == KindUsage}
}
