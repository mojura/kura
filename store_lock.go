package kura

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func newStoreLock(dir string) (l *storeLock, err error) {
	f, err := os.OpenFile(filepath.Join(dir, "LOCK"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open store lock: %w", err)
	}

	l = &storeLock{file: f}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = ErrStoreLocked
		} else {
			err = fmt.Errorf("lock store %q: %w", dir, err)
		}

		if closeErr := l.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, err
	}

	return l, nil
}

// The lock file remains in place so every opener locks the same inode.
type storeLock struct {
	file *os.File
}

func (l *storeLock) close() (err error) {
	if err = l.file.Close(); err != nil {
		return fmt.Errorf("close store lock: %w", err)
	}

	return nil
}
