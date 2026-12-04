package kura

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func newStoreLock(dir string) (out *storeLock, err error) {
	var l storeLock
	if l.file, err = os.OpenFile(filepath.Join(dir, "LOCK"), os.O_RDWR|os.O_CREATE, 0o600); err != nil {
		return nil, fmt.Errorf("open store lock: %w", err)
	}

	if err = l.acquire(dir); err != nil {
		if closeErr := l.close(); closeErr != nil {
			return nil, errors.Join(err, closeErr)
		}
		return nil, err
	}

	return &l, nil
}

// storeLock keeps its file in place so every opener locks the same inode.
type storeLock struct {
	file *os.File
}

func (l *storeLock) acquire(dir string) (err error) {
	err = syscall.Flock(int(l.file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return ErrStoreLocked
	case err != nil:
		return fmt.Errorf("lock store %q: %w", dir, err)
	default:
		return nil
	}
}

func (l *storeLock) close() (err error) {
	if err = l.file.Close(); err != nil {
		return fmt.Errorf("close store lock: %w", err)
	}

	return nil
}
