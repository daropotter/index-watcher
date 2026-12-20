package thumbs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"

	"github.com/daropotter/index-watcher/internal/config"
)

// halves returns a w×h image whose left half is red and right half blue.
func halves(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBA{255, 0, 0, 255}
			if x >= w/2 {
				c = color.NRGBA{0, 0, 255, 255}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func encode(t *testing.T, format string, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&buf, img)
	case "jpeg":
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95})
	case "gif":
		err = gif.Encode(&buf, img, nil)
	case "bmp":
		err = bmp.Encode(&buf, img)
	case "tiff":
		err = tiff.Encode(&buf, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func write(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func gen(size int, format string) *Generator {
	return New(config.ThumbConfig{Enabled: true, Size: size, Format: format, Quality: 85, MaxSourceSize: 10 << 20})
}

func decodeThumb(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func isRed(c color.Color) bool {
	r, g, b, _ := c.RGBA()
	return r > 0xc000 && g < 0x4000 && b < 0x4000
}

func isBlue(c color.Color) bool {
	r, g, b, _ := c.RGBA()
	return b > 0xc000 && r < 0x4000 && g < 0x4000
}

func TestMakeFormats(t *testing.T) {
	for _, in := range []string{"png", "jpeg", "gif", "bmp", "tiff"} {
		for _, out := range []string{"jpeg", "png"} {
			p := write(t, "img."+in, encode(t, in, halves(400, 200)))
			th, err := gen(100, out).Make(context.Background(), p)
			if err != nil {
				t.Fatalf("%s->%s: %v", in, out, err)
			}
			if th.Width != 100 || th.Height != 50 {
				t.Errorf("%s->%s: size %dx%d", in, out, th.Width, th.Height)
			}
			if want := "image/" + out; th.MIME != want {
				t.Errorf("mime %q want %q", th.MIME, want)
			}
			sum := sha256.Sum256(th.Data)
			if th.SHA256 != hex.EncodeToString(sum[:]) {
				t.Error("sha256 mismatch")
			}
			img := decodeThumb(t, th.Data)
			if img.Bounds().Dx() != 100 || !isRed(img.At(10, 25)) || !isBlue(img.At(90, 25)) {
				t.Errorf("%s->%s: unexpected content", in, out)
			}
		}
	}
}

func TestMakeWebP(t *testing.T) {
	// 1x1 lossless WebP.
	webp := []byte("RIFF\x1a\x00\x00\x00WEBPVP8L\x0d\x00\x00\x00\x2f\x00\x00\x00\x10\x07\x10\x11\x11\x88\x88\xfe\x07\x00")
	th, err := gen(64, "png").Make(context.Background(), write(t, "a.WEBP", webp))
	if err != nil {
		t.Fatal(err)
	}
	if th.Width != 1 || th.Height != 1 {
		t.Fatalf("size %dx%d", th.Width, th.Height)
	}
}

func TestNeverUpscale(t *testing.T) {
	th, err := gen(256, "png").Make(context.Background(), write(t, "s.png", encode(t, "png", halves(8, 6))))
	if err != nil {
		t.Fatal(err)
	}
	if th.Width != 8 || th.Height != 6 {
		t.Fatalf("upscaled to %dx%d", th.Width, th.Height)
	}
	// Extreme aspect ratio never yields a zero edge.
	th, err = gen(16, "png").Make(context.Background(), write(t, "w.png", encode(t, "png", halves(1000, 2))))
	if err != nil {
		t.Fatal(err)
	}
	if th.Width != 16 || th.Height != 1 {
		t.Fatalf("size %dx%d", th.Width, th.Height)
	}
}

func TestPNGKeepsAlphaJPEGFlattensWhite(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 20, 20)) // fully transparent
	src := write(t, "t.png", encode(t, "png", img))
	th, err := gen(10, "png").Make(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := decodeThumb(t, th.Data).At(5, 5).RGBA(); a != 0 {
		t.Fatalf("alpha %d, want transparent", a)
	}
	th, err = gen(10, "jpeg").Make(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, _ := decodeThumb(t, th.Data).At(5, 5).RGBA(); r < 0xf000 || g < 0xf000 || b < 0xf000 {
		t.Fatalf("jpeg background not white: %x %x %x", r, g, b)
	}
}

// withExif inserts an APP1 Exif segment with the given orientation after SOI.
func withExif(jpg []byte, orientation uint16, order binary.ByteOrder) []byte {
	var tiffHdr bytes.Buffer
	if order == binary.LittleEndian {
		tiffHdr.WriteString("II")
	} else {
		tiffHdr.WriteString("MM")
	}
	w := func(v any) { binary.Write(&tiffHdr, order, v) }
	w(uint16(42))
	w(uint32(8))      // IFD0 offset
	w(uint16(2))      // two entries
	w(uint16(0x010F)) // Make (ASCII, ignored)
	w(uint16(2))
	w(uint32(4))
	tiffHdr.WriteString("abc\x00")
	w(uint16(0x0112)) // Orientation
	w(uint16(3))
	w(uint32(1))
	w(orientation)
	w(uint16(0))
	w(uint32(0)) // next IFD
	payload := append([]byte("Exif\x00\x00"), tiffHdr.Bytes()...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	seg = append(seg, payload...)
	out := append([]byte{}, jpg[:2]...)
	// An unrelated APP0 segment first, to exercise segment skipping.
	out = append(out, 0xFF, 0xE0, 0x00, 0x04, 'x', 'y')
	out = append(out, seg...)
	return append(out, jpg[2:]...)
}

func TestJPEGOrientation(t *testing.T) {
	base := encode(t, "jpeg", halves(40, 20))
	cases := []struct {
		o         uint16
		w, h      int
		topRed    bool // for rotations: red half ends up on top
		leftRed   bool
		checkLeft bool
	}{
		{1, 20, 10, false, true, true},
		{2, 20, 10, false, false, true},  // mirrored: blue left
		{3, 20, 10, false, false, true},  // rotated 180: blue left
		{6, 10, 20, true, false, false},  // 90 CW: left (red) goes to top
		{8, 10, 20, false, false, false}, // 90 CCW: left (red) goes to bottom
	}
	for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		for _, c := range cases {
			data := withExif(base, c.o, order)
			if got := jpegOrientation(bytes.NewReader(data)); got != int(c.o) {
				t.Fatalf("parsed orientation %d want %d", got, c.o)
			}
			th, err := gen(20, "png").Make(context.Background(), write(t, "o.jpg", data))
			if err != nil {
				t.Fatal(err)
			}
			if th.Width != c.w || th.Height != c.h {
				t.Fatalf("o=%d: size %dx%d want %dx%d", c.o, th.Width, th.Height, c.w, c.h)
			}
			img := decodeThumb(t, th.Data)
			if c.checkLeft {
				if got := isRed(img.At(2, 5)); got != c.leftRed {
					t.Errorf("o=%d: left red=%v want %v", c.o, got, c.leftRed)
				}
			} else {
				if got := isRed(img.At(5, 2)); got != c.topRed {
					t.Errorf("o=%d: top red=%v want %v", c.o, got, c.topRed)
				}
				if got := isBlue(img.At(5, 2)); got == c.topRed {
					t.Errorf("o=%d: top blue=%v", c.o, got)
				}
			}
		}
	}
}

func TestJPEGOrientationMalformed(t *testing.T) {
	cases := [][]byte{
		nil,
		{0xFF, 0xD8},
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x02},
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x10, 'E', 'x', 'i', 'f', 0, 0, 'I', 'I', 42, 0, 0xff, 0xff, 0xff, 0x7f},
		[]byte("not a jpeg at all"),
	}
	for i, c := range cases {
		if got := jpegOrientation(bytes.NewReader(c)); got != 1 {
			t.Errorf("case %d: %d", i, got)
		}
	}
}

func TestRefuseHugeImages(t *testing.T) {
	data := encode(t, "png", halves(2, 2))
	// Patch IHDR (offset 16: width, 20: height) to 10000x6000 and fix the CRC.
	binary.BigEndian.PutUint32(data[16:], 10000)
	binary.BigEndian.PutUint32(data[20:], 6000)
	binary.BigEndian.PutUint32(data[29:], crc32.ChecksumIEEE(data[12:29]))
	_, err := gen(64, "jpeg").Make(context.Background(), write(t, "huge.png", data))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}

	g := New(config.ThumbConfig{Size: 64, Format: "jpeg", MaxSourceSize: 100})
	big := encode(t, "png", halves(64, 64))
	if len(big) <= 100 {
		t.Fatal("test image too small")
	}
	if _, err := g.Make(context.Background(), write(t, "big.png", big)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestMakeErrors(t *testing.T) {
	g := gen(64, "jpeg")
	if _, err := g.Make(context.Background(), write(t, "x.png", []byte("garbage"))); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("garbage: %v", err)
	}
	dir := t.TempDir()
	if _, err := g.Make(context.Background(), dir); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("dir: %v", err)
	}
	target := write(t, "real.png", encode(t, "png", halves(4, 4)))
	link := filepath.Join(dir, "l.png")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Make(context.Background(), link); err == nil {
		t.Fatal("symlink followed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Make(ctx, target); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
}

func TestSupports(t *testing.T) {
	g := New(config.ThumbConfig{Size: 64, Format: "jpeg", MaxSourceSize: 1000})
	cases := []struct {
		path string
		size int64
		want bool
	}{
		{"/a/b.JPG", 10, true}, {"/a/b.jpeg", 10, true}, {"/a/b.Png", 10, true},
		{"/a/b.gif", 10, true}, {"/a/b.webp", 10, true}, {"/a/b.bmp", 10, true},
		{"/a/b.TIFF", 10, true}, {"/a/b.tif", 1000, true},
		{"/a/b.tif", 1001, false}, {"/a/b.png", 0, false},
		{"/a/b.txt", 10, false}, {"/a/png", 10, false}, {"/a/b.png.gz", 10, false},
	}
	for _, c := range cases {
		if got := g.Supports(c.path, c.size); got != c.want {
			t.Errorf("Supports(%q, %d) = %v", c.path, c.size, got)
		}
	}
	unlimited := New(config.ThumbConfig{Size: 64, Format: "png"})
	if !unlimited.Supports("x.png", 1<<40) {
		t.Error("MaxSourceSize 0 should mean unlimited")
	}
}

func TestFit(t *testing.T) {
	cases := [][5]int{
		{400, 200, 100, 100, 50}, {200, 400, 100, 50, 100}, {100, 100, 100, 100, 100},
		{50, 30, 100, 50, 30}, {3, 1000, 10, 1, 10}, {333, 100, 100, 100, 30},
	}
	for _, c := range cases {
		w, h := fit(c[0], c[1], c[2])
		if w != c[3] || h != c[4] {
			t.Errorf("fit(%d,%d,%d) = %d,%d want %d,%d", c[0], c[1], c[2], w, h, c[3], c[4])
		}
	}
}
