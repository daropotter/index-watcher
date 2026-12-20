//go:build tools

// Package tools pins dependencies used by packages under development.
package tools

import (
	_ "github.com/BurntSushi/toml"
	_ "github.com/spf13/cobra"
	_ "github.com/zeebo/blake3"
	_ "github.com/zeebo/xxh3"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
	_ "golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)
