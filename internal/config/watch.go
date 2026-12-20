package config

import (
	"context"
	"os"
	"time"
)

// watchDebounce is how long Watch waits after the last relevant event before
// calling onChange, so an editor's write+rename burst yields a single call.
const watchDebounce = 200 * time.Millisecond

// watchPollInterval is the period of the portable fallback and of the
// "wait for the directory to appear" loop on Linux.
const watchPollInterval = time.Second

// Watch calls onChange (debounced) when the file at path changes. It watches
// the parent directory with inotify so atomic renames are seen. Blocks until
// ctx is done and then returns nil. If the parent directory does not exist
// (yet), Watch waits for it to appear. On systems without inotify the file is
// polled once per second.
//
// onChange is never called concurrently with itself.
func Watch(ctx context.Context, path string, onChange func()) error {
	return watch(ctx, path, onChange)
}

// fileStamp is what the polling fallback compares between polls.
type fileStamp struct {
	exists bool
	size   int64
	mtime  time.Time
	ino    uint64
	mode   os.FileMode
}

func stampOf(path string) fileStamp {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{exists: true, size: fi.Size(), mtime: fi.ModTime(), ino: inodeOf(fi), mode: fi.Mode()}
}

// pollWatch is the portable implementation: it stats path periodically and
// calls onChange after the stamp changed and then stayed stable for one
// debounce period.
func pollWatch(ctx context.Context, path string, interval time.Duration, onChange func()) error {
	last := stampOf(path)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		cur := stampOf(path)
		if cur == last {
			continue
		}
		// Let a burst of writes settle.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(watchDebounce):
		}
		last = stampOf(path)
		onChange()
	}
}
