//go:build linux

package thumbs

import "syscall"

const oNoAtime = syscall.O_NOATIME
