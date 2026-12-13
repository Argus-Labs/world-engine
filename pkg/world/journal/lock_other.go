//go:build !(darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd)

package journal

import (
	"errors"
	"fmt"
	"os"
)

// lockFile fails: this build has no flock(2), and a file storage that could not tell whether
// another process had its directory would be worse than none.
func lockFile(string) (*os.File, error) {
	return nil, fmt.Errorf("a file storage cannot lock its directory on this platform: %w", errors.ErrUnsupported)
}

func unlockFile(file *os.File) error {
	return file.Close()
}
