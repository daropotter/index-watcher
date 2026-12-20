package watch

import (
	"errors"
	"log/slog"
	"time"

	"github.com/daropotter/index-watcher/internal/model"
)

// Backend names.
const (
	BackendAuto     = "auto"
	BackendFanotify = "fanotify"
	BackendInotify  = "inotify"
	BackendScan     = "scan"
)

// Backend is a source of kernel events for a set of trees (DESIGN §6.1).
// Implementations are safe for concurrent use.
type Backend interface {
	Name() string
	// Add starts observing the tree rooted at root. Events for paths inside
	// root are delivered to the sink passed to the constructor.
	Add(root string) error
	// Remove stops observing the tree rooted at root.
	Remove(root string) error
	// Close stops the backend and releases its resources.
	Close() error
}

// RawEvent is an event as reported by a backend, before filtering and
// coalescing.
type RawEvent struct {
	Type    model.JobType
	Path    string // affected path; for moves the new path ("" = moved out of all trees)
	OldPath string // moves: the old path ("" = moved in from outside)
	IsDir   *bool
	// Overflow means events were lost; Root names the affected tree, or is
	// empty when all trees of the backend are affected.
	Overflow bool
	Root     string
	// Err reports a backend failure for the tree Root (watch limit reached,
	// root deleted, moved or unmounted). The watcher re-evaluates the tree.
	Err    error
	Reason string // rescan reason
	Source string // backend name
}

// Sink receives raw events. Backends call it sequentially from one goroutine
// per backend; it must not block for long and must not call back into the
// backend.
type Sink func(RawEvent)

// BackendOptions are the dependencies of a backend.
type BackendOptions struct {
	Sink Sink
	// Skip reports whether a directory must not be descended into (ignored
	// or inside the data dir). May be nil.
	Skip func(path string, isDir bool) bool
	Log  *slog.Logger
	// IgnorePID drops events caused by this process id (fanotify only; 0 =
	// keep all). The watcher sets its own pid: it never modifies watched
	// trees, but it writes job files, possibly on a watched filesystem.
	IgnorePID int
	// MoveWindow is how long an unpaired "moved from" waits for its "moved
	// to" (default 50ms).
	MoveWindow time.Duration
}

func (o *BackendOptions) defaults() {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Skip == nil {
		o.Skip = func(string, bool) bool { return false }
	}
	if o.MoveWindow <= 0 {
		o.MoveWindow = 50 * time.Millisecond
	}
	if o.Sink == nil {
		o.Sink = func(RawEvent) {}
	}
}

var (
	// ErrWatchLimit means the inotify watch limit was reached
	// (fs.inotify.max_user_watches); the tree falls back to scan-only mode.
	ErrWatchLimit = errors.New("watch: inotify watch limit reached (raise fs.inotify.max_user_watches)")
	// ErrRootChanged means the tree root was deleted, moved, or its
	// filesystem unmounted.
	ErrRootChanged = errors.New("watch: tree root deleted, moved or unmounted")
	// ErrNotAdded is returned by Remove for a root that is not observed.
	ErrNotAdded = errors.New("watch: tree not observed by this backend")
	// ErrBackendClosed is returned by Add and Remove after Close.
	ErrBackendClosed = errors.New("watch: backend closed")
)

func boolPtr(b bool) *bool { return &b }

// joinPath appends name to dir ("" or "." = dir itself).
func joinPath(dir, name string) string {
	switch {
	case name == "" || name == ".":
		return dir
	case dir == "/":
		return "/" + name
	default:
		return dir + "/" + name
	}
}
