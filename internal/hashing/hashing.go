// Package hashing computes file content hashes (lowercase hex digests).
package hashing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"sync"

	"github.com/zeebo/blake3"
	"github.com/zeebo/xxh3"
)

// Algorithm names (config hash.algorithm).
const (
	None    = "none"
	XXH3_64 = "xxh3-64"
	XXH3128 = "xxh3-128"
	BLAKE3  = "blake3"
	SHA256  = "sha256"
)

// bufSize is the read buffer size used by HashFile and HashReader.
const bufSize = 1 << 20

// ErrNotRegular is returned by HashFile for anything but a regular file.
var ErrNotRegular = errors.New("hashing: not a regular file")

// Hasher hashes files.
type Hasher interface {
	// Algo returns the algorithm name, e.g. "xxh3-128".
	Algo() string
	// HashFile hashes the content of the regular file at path (symlinks are
	// not followed) and returns the lowercase hex digest.
	HashFile(ctx context.Context, path string) (string, error)
	// Hash hashes everything r yields (e.g. a file the caller opened and
	// verified itself), checking ctx between reads.
	Hash(ctx context.Context, r io.Reader) (string, error)
}

var bufPool = sync.Pool{New: func() any { b := make([]byte, bufSize); return &b }}

func newHash(algo string) (hash.Hash, error) {
	switch algo {
	case XXH3_64:
		return xxh3.New(), nil
	case XXH3128:
		return xxh3.New128(), nil
	case BLAKE3:
		return blake3.New(), nil
	case SHA256:
		return sha256.New(), nil
	}
	return nil, fmt.Errorf("hashing: unknown algorithm %q", algo)
}

type hasher struct{ algo string }

// New returns a hasher for algo; "none" (or "") returns nil, nil.
func New(algo string) (Hasher, error) {
	if algo == None || algo == "" {
		return nil, nil
	}
	if _, err := newHash(algo); err != nil {
		return nil, err
	}
	return hasher{algo: algo}, nil
}

func (h hasher) Algo() string { return h.algo }

// HashFile opens path with O_NOFOLLOW|O_NONBLOCK (and O_NOATIME when
// permitted), refuses anything that is not a regular file and hashes it,
// checking ctx between reads.
func (h hasher) HashFile(ctx context.Context, path string) (string, error) {
	f, err := openNoFollow(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", &fs.PathError{Op: "hash", Path: path, Err: ErrNotRegular}
	}
	sum, err := hashStream(ctx, h.algo, f)
	if err != nil {
		return "", &fs.PathError{Op: "hash", Path: path, Err: err}
	}
	return sum, nil
}

// Hash hashes the stream r.
func (h hasher) Hash(ctx context.Context, r io.Reader) (string, error) {
	return hashStream(ctx, h.algo, r)
}

// HashReader hashes a stream with algo and returns the lowercase hex digest.
func HashReader(algo string, r io.Reader) (string, error) {
	return hashStream(context.Background(), algo, r)
}

func hashStream(ctx context.Context, algo string, r io.Reader) (string, error) {
	hh, err := newHash(algo)
	if err != nil {
		return "", err
	}
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := r.Read(buf)
		if n > 0 {
			hh.Write(buf[:n]) // hash.Hash.Write never fails
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hh.Sum(nil)), nil
}

// openNoFollow opens a file for reading without following a final symlink
// and without blocking on FIFOs.
func openNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|oNoFollow|oNonblock|oNoAtime, 0)
	if err != nil && oNoAtime != 0 && errors.Is(err, os.ErrPermission) {
		// O_NOATIME requires file ownership or CAP_FOWNER.
		f, err = os.OpenFile(path, os.O_RDONLY|oNoFollow|oNonblock, 0)
	}
	return f, err
}
