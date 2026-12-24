//go:build unix

package accountfolder

import (
	"os"
	"syscall"
)

// openNonBlocking opens path to read without ever waiting on it: opening a pipe
// with no writer returns at once.
func openNonBlocking(path string, follow bool) (*os.File, error) {
	flags := os.O_RDONLY | syscall.O_NONBLOCK
	if !follow {
		flags |= syscall.O_NOFOLLOW
	}
	return os.OpenFile(path, flags, 0)
}
