//go:build !unix

package accountfolder

import (
	"fmt"
	"io/fs"
	"os"
)

// openNonBlocking opens path to read. These hosts have no named pipe at a file
// path, so only the link is refused here.
func openNonBlocking(path string, follow bool) (*os.File, error) {
	if !follow {
		if info, err := os.Lstat(path); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a link", path)
		}
	}
	return os.Open(path)
}
