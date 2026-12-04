//go:build linux

package valuelog

import (
	"errors"
	"os"
	"syscall"
)

func syncFile(file *os.File, mode SyncMode) (err error) {
	switch mode {
	case SyncNone:
		return nil
	default:
		return fdatasyncFile(file)
	}
}

func fdatasyncFile(file *os.File) (err error) {
	var raw syscall.RawConn
	if raw, err = file.SyscallConn(); err != nil {
		return err
	}

	var syncErr error
	if err = raw.Control(func(fd uintptr) {
		for {
			syncErr = syscall.Fdatasync(int(fd))
			if !errors.Is(syncErr, syscall.EINTR) {
				return
			}
		}
	}); err != nil {
		return err
	}

	return syncErr
}
