//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd

package journal

import (
	"errors"
	"os"
	"syscall"
)

// lockFile opens the file at path, creating it, and takes an exclusive flock(2) on it without
// waiting. It returns [ErrLocked] when something else holds the lock.
//
// A flock belongs to the open file, not to the process: a second open of the same path is refused
// whoever makes it, this process included, and the lock is gone when the file is closed, by
// [unlockFile] or by the kernel when the process dies.
func lockFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, filePerm)
	if err != nil {
		return nil, err
	}

	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}

	if err == nil {
		return file, nil
	}

	if errors.Is(err, syscall.EWOULDBLOCK) {
		err = ErrLocked
	}

	return nil, errors.Join(err, file.Close())
}

// unlockFile gives the lock up and closes the file. It unlocks first, and does not leave it to
// the close: a child process forked at this moment holds a copy of the descriptor until it execs,
// and the lock would last as long as the copy.
func unlockFile(file *os.File) error {
	var err error

	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}

	return errors.Join(err, file.Close())
}
