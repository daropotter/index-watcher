// Package ipc implements the query/control protocol between the CLI and the
// indexer over a Unix stream socket (docs/DESIGN.md §11.4).
//
// The client sends exactly one request line
//
//	{"request": {...engine.Request...}}
//
// and the server answers with JSON lines, each one of
//
//	{"row": {...}}
//	{"summary": {...}}   (last line on success)
//	{"error": "...", "kind": "usage"}   (last line on failure; kind is
//	                                    present only for errors caused by
//	                                    the request itself, exit code 2)
//
// The server takes the caller's identity from SO_PEERCRED and its
// supplementary groups from /proc/<pid>/status, read at accept time.
//
// A client must keep its write side open until it has read the final line:
// end-of-file on the server's read side is interpreted as "the client went
// away" and cancels the request.
package ipc

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/daropotter/index-watcher/internal/engine"
)

// MaxRequestSize is the largest accepted request line, in bytes.
const MaxRequestSize = 1 << 20

// MaxResponseLine is the largest response line the client accepts. Rows that
// carry thumbnails are the biggest ones.
const MaxResponseLine = 256 << 20

// requestMsg is the request line.
type requestMsg struct {
	Request *engine.Request `json:"request"`
}

// rowMsg, summaryMsg and errorMsg are the response lines.
type rowMsg struct {
	Row engine.Row `json:"row"`
}

type summaryMsg struct {
	Summary engine.Summary `json:"summary"`
}

type errorMsg struct {
	Error string `json:"error"`
	// Kind classifies the error; "usage" marks an *engine.UsageError (the
	// request itself is wrong). Older daemons never send it.
	Kind string `json:"kind,omitempty"`
}

// KindUsage is the errorMsg kind of errors caused by the request itself.
const KindUsage = "usage"

// responseMsg is used by the client to decode any response line.
type responseMsg struct {
	Row     map[string]any  `json:"row"`
	Summary *engine.Summary `json:"summary"`
	Error   *string         `json:"error"`
	Kind    string          `json:"kind"`
}

// RemoteError is an error reported by the daemon.
type RemoteError struct {
	Message string
	// Usage is set when the daemon reported the error as caused by the
	// request itself (an *engine.UsageError on its side).
	Usage bool
}

func (e *RemoteError) Error() string { return e.Message }

// normalize converts json.Number values (decoded with UseNumber) into int64
// when they are integral and fit, otherwise float64, recursively. This keeps
// times (unix nanoseconds) and sizes exact.
func normalize(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				return i
			}
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return s
		}
		return f
	case map[string]any:
		for k, e := range x {
			x[k] = normalize(e)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = normalize(e)
		}
		return x
	}
	return v
}
