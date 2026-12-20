//go:build !unix

package thumbs

import "os"

func openNoFollow(path string) (*os.File, error) { return os.Open(path) }
