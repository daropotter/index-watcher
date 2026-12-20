// Package thumbs generates thumbnails of images (JPEG, PNG, GIF, WebP, BMP,
// TIFF) as JPEG or PNG, honouring the EXIF orientation of JPEG sources.
package thumbs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	// Registered decoders.
	_ "image/gif"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"golang.org/x/image/draw"

	"github.com/daropotter/index-watcher/internal/config"
	"github.com/daropotter/index-watcher/internal/model"
)

// MaxPixels is the largest source image (width*height) that is decoded.
const MaxPixels = 50_000_000

// Errors returned by Make.
var (
	ErrTooLarge    = errors.New("thumbs: source image too large")
	ErrUnsupported = errors.New("thumbs: unsupported file")
)

// supportedExt lists the accepted file name extensions (lowercase).
var supportedExt = map[string]bool{
	".jpg": true, ".jpeg": true, ".jpe": true, ".jfif": true,
	".png": true, ".gif": true, ".webp": true, ".bmp": true,
	".tif": true, ".tiff": true,
}

// Generator makes thumbnails according to a ThumbConfig. It is safe for
// concurrent use.
type Generator struct {
	cfg config.ThumbConfig
}

// New creates a generator. Zero or invalid values fall back to the defaults
// (256 px, JPEG quality 80).
func New(cfg config.ThumbConfig) *Generator {
	if cfg.Size <= 0 {
		cfg.Size = 256
	}
	if cfg.Format != "png" {
		cfg.Format = "jpeg"
	}
	if cfg.Quality < 1 || cfg.Quality > 100 {
		cfg.Quality = 80
	}
	return &Generator{cfg: cfg}
}

// Supports reports whether path (by its extension, case-insensitive) with
// this size can be thumbnailed.
func (g *Generator) Supports(path string, size int64) bool {
	if size <= 0 || (g.cfg.MaxSourceSize > 0 && size > int64(g.cfg.MaxSourceSize)) {
		return false
	}
	return supportedExt[strings.ToLower(filepath.Ext(path))]
}

// Make generates a thumbnail of the regular file at path (symlinks are not
// followed). The result has ID 0; SHA256 is the digest of Data.
func (g *Generator) Make(ctx context.Context, path string) (th *model.Thumbnail, err error) {
	defer func() {
		// Image decoders must not take the daemon down on hostile input.
		if r := recover(); r != nil {
			th, err = nil, fmt.Errorf("thumbs: %s: decoder panic: %v", path, r)
		}
	}()
	f, err := openNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, &fs.PathError{Op: "thumbnail", Path: path, Err: ErrUnsupported}
	}
	if g.cfg.MaxSourceSize > 0 && fi.Size() > int64(g.cfg.MaxSourceSize) {
		return nil, &fs.PathError{Op: "thumbnail", Path: path, Err: ErrTooLarge}
	}
	return g.make(ctx, f)
}

// MakeFromReader generates a thumbnail from an in-memory or seekable source
// (e.g. a file the caller opened and verified itself). The source size limit
// (max_source_size) is the caller's business here.
func (g *Generator) MakeFromReader(ctx context.Context, r io.ReadSeeker) (th *model.Thumbnail, err error) {
	defer func() {
		// Image decoders must not take the daemon down on hostile input.
		if r := recover(); r != nil {
			th, err = nil, fmt.Errorf("thumbs: decoder panic: %v", r)
		}
	}()
	return g.make(ctx, r)
}

func (g *Generator) make(ctx context.Context, r io.ReadSeeker) (*model.Thumbnail, error) {
	cfg, format, err := image.DecodeConfig(bufio.NewReader(r))
	if err != nil {
		return nil, fmt.Errorf("thumbs: %w: %v", ErrUnsupported, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("thumbs: %w: empty image", ErrUnsupported)
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return nil, fmt.Errorf("%w: %dx%d", ErrTooLarge, cfg.Width, cfg.Height)
	}
	orientation := 1
	if format == "jpeg" {
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		orientation = jpegOrientation(io.LimitReader(r, 256<<10))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	src, _, err := image.Decode(bufio.NewReader(r))
	if err != nil {
		return nil, fmt.Errorf("thumbs: decode %s: %w", format, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sb := src.Bounds()
	// Target size in the oriented frame, never upscaled.
	ow, oh := sb.Dx(), sb.Dy()
	if orientation >= 5 {
		ow, oh = oh, ow
	}
	tw, th := fit(ow, oh, g.cfg.Size)
	// Scale in the source frame, then orient the small image.
	sw, sh := tw, th
	if orientation >= 5 {
		sw, sh = th, tw
	}
	dst := image.NewRGBA(image.Rect(0, 0, sw, sh))
	op := draw.Src
	if g.cfg.Format == "jpeg" {
		// JPEG has no alpha: composite onto white.
		draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
		op = draw.Over
	}
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, sb, op, nil)
	out := orient(dst, orientation)

	var buf bytes.Buffer
	mime := "image/jpeg"
	if g.cfg.Format == "png" {
		mime = "image/png"
		err = png.Encode(&buf, out)
	} else {
		err = jpeg.Encode(&buf, out, &jpeg.Options{Quality: g.cfg.Quality})
	}
	if err != nil {
		return nil, fmt.Errorf("thumbs: encode: %w", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	ob := out.Bounds()
	return &model.Thumbnail{
		SHA256: hex.EncodeToString(sum[:]),
		MIME:   mime,
		Width:  ob.Dx(),
		Height: ob.Dy(),
		Data:   buf.Bytes(),
	}, nil
}

// fit scales (w,h) so that the longest edge is at most size, keeping the
// aspect ratio, never upscaling, and never producing a zero edge.
func fit(w, h, size int) (int, int) {
	if w <= size && h <= size {
		return w, h
	}
	if w >= h {
		return size, max(1, int((int64(h)*int64(size)+int64(w)/2)/int64(w)))
	}
	return max(1, int((int64(w)*int64(size)+int64(h)/2)/int64(h))), size
}

// orient applies an EXIF orientation (1..8) to img.
func orient(img *image.RGBA, o int) image.Image {
	if o <= 1 || o > 8 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch o {
			case 2: // mirror horizontal
				dx, dy = w-1-x, y
			case 3: // rotate 180
				dx, dy = w-1-x, h-1-y
			case 4: // mirror vertical
				dx, dy = x, h-1-y
			case 5: // transpose
				dx, dy = y, x
			case 6: // rotate 90 CW
				dx, dy = h-1-y, x
			case 7: // transverse
				dx, dy = h-1-y, w-1-x
			case 8: // rotate 90 CCW
				dx, dy = y, w-1-x
			}
			si := img.PixOffset(b.Min.X+x, b.Min.Y+y)
			di := dst.PixOffset(dx, dy)
			copy(dst.Pix[di:di+4], img.Pix[si:si+4])
		}
	}
	return dst
}
