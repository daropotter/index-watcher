package daemon

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

// ParseLevel parses debug|info|warn|warning|error (case-insensitive; empty
// means info).
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("unknown log level %q (use debug, info, warn or error)", s)
}

// NewLogger returns a text logger writing to w. When stderr is connected to
// the systemd journal ($JOURNAL_STREAM is set), timestamps are left out
// (journald adds its own) and every line gets a syslog priority prefix
// ("<6>") so the journal records the right level.
func NewLogger(w io.Writer, level string) (*slog.Logger, error) {
	lvl, err := ParseLevel(level)
	if err != nil {
		return nil, err
	}
	journal := os.Getenv("JOURNAL_STREAM") != ""
	opts := &slog.HandlerOptions{Level: lvl}
	if journal {
		opts.ReplaceAttr = func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		}
		w = &priorityWriter{w: w}
	}
	return slog.New(slog.NewTextHandler(w, opts)), nil
}

// priorityWriter prefixes each record (slog writes one record per Write
// call, starting with "level=..." once the time is removed) with the
// matching syslog priority.
type priorityWriter struct {
	w io.Writer
}

var levelPriorities = []struct {
	prefix, prio string
}{
	{"level=DEBUG", "<7>"},
	{"level=INFO", "<6>"},
	{"level=WARN", "<4>"},
	{"level=ERROR", "<3>"},
}

func (p *priorityWriter) Write(b []byte) (int, error) {
	prio := "<6>"
	for _, lp := range levelPriorities {
		if bytes.HasPrefix(b, []byte(lp.prefix)) {
			prio = lp.prio
			break
		}
	}
	line := make([]byte, 0, len(prio)+len(b))
	line = append(append(line, prio...), b...)
	if _, err := p.w.Write(line); err != nil {
		return 0, err
	}
	return len(b), nil
}
