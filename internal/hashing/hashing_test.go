package hashing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/zeebo/blake3"
	"github.com/zeebo/xxh3"
)

// Literal vectors from the reference implementations.
var pinned = []struct{ algo, input, want string }{
	{XXH3_64, "", "2d06800538d394c2"},
	{XXH3128, "", "99aa06d3014798d86001c324468d497f"},
	{BLAKE3, "", "af1349b9f5f9a1a6a0404dea36dcc9499bcb25c9adc112b7cc9a93cae41f3262"},
	{SHA256, "", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	{SHA256, "abc", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	{BLAKE3, "abc", "6437b3ac38465133ffb63b75273a8db548c558465d79db03fd359c6cd5bd9d85"},
}

func TestPinnedVectors(t *testing.T) {
	for _, v := range pinned {
		got, err := HashReader(v.algo, strings.NewReader(v.input))
		if err != nil {
			t.Fatal(err)
		}
		if got != v.want {
			t.Errorf("%s(%q) = %s, want %s", v.algo, v.input, got, v.want)
		}
	}
}

// reference computes the digest directly with the libraries.
func reference(algo string, data []byte) string {
	switch algo {
	case XXH3_64:
		var b [8]byte
		s := xxh3.Hash(data)
		for i := 0; i < 8; i++ {
			b[i] = byte(s >> (56 - 8*i))
		}
		return hex.EncodeToString(b[:])
	case XXH3128:
		b := xxh3.Hash128(data).Bytes()
		return hex.EncodeToString(b[:])
	case BLAKE3:
		s := blake3.Sum256(data)
		return hex.EncodeToString(s[:])
	case SHA256:
		s := sha256.Sum256(data)
		return hex.EncodeToString(s[:])
	}
	panic(algo)
}

func testData(n int) []byte {
	b := make([]byte, n)
	x := uint32(2463534242)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x)
	}
	return b
}

func TestHashFileMatchesReference(t *testing.T) {
	dir := t.TempDir()
	// Sizes around the buffer and the xxh3 internal block boundaries.
	sizes := []int{0, 1, 3, 16, 17, 128, 129, 240, 241, 1024, bufSize - 1, bufSize, bufSize + 1, 3*bufSize + 77}
	for _, algo := range []string{XXH3_64, XXH3128, BLAKE3, SHA256} {
		h, err := New(algo)
		if err != nil {
			t.Fatal(err)
		}
		if h.Algo() != algo {
			t.Fatalf("Algo() = %q", h.Algo())
		}
		for _, n := range sizes {
			data := testData(n)
			p := filepath.Join(dir, "f")
			if err := os.WriteFile(p, data, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := h.HashFile(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			if want := reference(algo, data); got != want {
				t.Errorf("%s size %d: %s, want %s", algo, n, got, want)
			}
			r, err := HashReader(algo, bytes.NewReader(data))
			if err != nil || r != got {
				t.Errorf("%s size %d: HashReader %s %v", algo, n, r, err)
			}
			if r, err := h.Hash(context.Background(), bytes.NewReader(data)); err != nil || r != got {
				t.Errorf("%s size %d: Hash %s %v", algo, n, r, err)
			}
			if strings.ToLower(got) != got {
				t.Errorf("not lowercase: %s", got)
			}
		}
	}
}

func TestNew(t *testing.T) {
	for _, a := range []string{"none", ""} {
		h, err := New(a)
		if h != nil || err != nil {
			t.Fatalf("New(%q) = %v, %v", a, h, err)
		}
	}
	if _, err := New("md5"); err == nil {
		t.Fatal("unknown algorithm accepted")
	}
	if _, err := HashReader("md5", strings.NewReader("")); err == nil {
		t.Fatal("unknown algorithm accepted by HashReader")
	}
}

func TestHashFileRefusesSymlinksDirsAndFIFOs(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "t")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "l")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	h, _ := New(SHA256)
	if _, err := h.HashFile(context.Background(), link); err == nil {
		t.Fatal("symlink followed")
	}
	if _, err := h.HashFile(context.Background(), dir); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("dir: %v", err)
	}
	if runtime.GOOS != "windows" {
		fifo := filepath.Join(dir, "fifo")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := h.HashFile(context.Background(), fifo); !errors.Is(err, ErrNotRegular) {
			t.Fatalf("fifo: %v", err)
		}
	}
	if _, err := h.HashFile(context.Background(), filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

func TestHashFileCancel(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, testData(2*bufSize), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h, _ := New(BLAKE3)
	if _, err := h.HashFile(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
