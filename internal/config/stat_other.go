//go:build !unix

package config

import "os"

func inodeOf(os.FileInfo) uint64 { return 0 }
