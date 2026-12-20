package watch

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/daropotter/index-watcher/internal/config"
)

// Control request operations.
const opResetMount = "reset-mount"

// controlRequest is a file in <data_dir>/control/.
type controlRequest struct {
	Op   string    `json:"op"`
	Tree string    `json:"tree"`
	Time time.Time `json:"time"`
}

// RequestResetMount asks the watcher to forget the mount identity recorded
// for tree, re-evaluate it and emit tree_online (with the new identity) and
// a rescan. It drops a request file into <data_dir>/control/ (atomically);
// a running watcher picks it up immediately, otherwise on its next start.
// The caller must be allowed to write the data dir (root).
func RequestResetMount(cfg *config.Config, tree string) error {
	if !filepath.IsAbs(tree) {
		return fmt.Errorf("watch: reset-mount: tree path %q must be absolute", tree)
	}
	if !utf8.ValidString(tree) {
		// The request is JSON, which cannot carry such a path unchanged,
		// and the TOML configuration cannot hold it either: no configured
		// tree can have this root.
		return fmt.Errorf("watch: reset-mount: tree path %q is not valid UTF-8", tree)
	}
	dir := ControlDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("watch: create %s: %w", dir, err)
	}
	b, err := json.Marshal(controlRequest{Op: opResetMount, Tree: filepath.Clean(tree), Time: time.Now().UTC()})
	if err != nil {
		return fmt.Errorf("watch: encode request: %w", err)
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("watch: random request name: %w", err)
	}
	name := fmt.Sprintf("%s-%d-%s.json", opResetMount, time.Now().UnixNano(), hex.EncodeToString(rnd[:]))
	if err := writeFileAtomic(filepath.Join(dir, name), b, true); err != nil {
		return fmt.Errorf("watch: reset-mount request: %w", err)
	}
	return nil
}

// readControlRequests lists the pending request files (dotfiles are
// temporary files of writers and skipped). Unparseable files are returned
// with a nil request so the caller can remove them.
func readControlRequests(dir string) (names []string, reqs []*controlRequest, err error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") || !e.Type().IsRegular() {
			continue
		}
		var r *controlRequest
		if b, err := os.ReadFile(filepath.Join(dir, n)); err == nil {
			var cr controlRequest
			if json.Unmarshal(b, &cr) == nil {
				r = &cr
			}
		} else if os.IsNotExist(err) {
			continue
		}
		names = append(names, n)
		reqs = append(reqs, r)
	}
	return names, reqs, nil
}
