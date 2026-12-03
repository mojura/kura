package disk

import (
	"errors"
	"fmt"
	"math"
	"os"
	"syscall"
)

// ValidOffset reports whether offset can address a complete data page.
func ValidOffset(offset uint64) (valid bool) {
	return offset >= DataStart && offset%PageSize == 0 && offset <= math.MaxInt64-PageSize
}

func openFlags(create bool) (flags int) {
	switch create {
	case true:
		return os.O_RDWR | os.O_CREATE | os.O_EXCL
	default:
		return os.O_RDWR
	}
}

func discardFile(d *File, path string, created bool) (err error) {
	if err = d.Close(); !created {
		return err
	}

	if removeErr := os.Remove(path); removeErr != nil {
		return errors.Join(err, fmt.Errorf("remove uninitialized index %q: %w", path, removeErr))
	}

	return err
}

func mapFileSegment(file *os.File, offset int64, length int) (data []byte, err error) {
	var raw syscall.RawConn
	if raw, err = file.SyscallConn(); err != nil {
		return nil, fmt.Errorf("acquire index descriptor: %w", err)
	}

	var mapErr error
	if err = raw.Control(func(fd uintptr) {
		data, mapErr = syscall.Mmap(int(fd), offset, length, syscall.PROT_READ, syscall.MAP_SHARED)
	}); err != nil {
		return nil, fmt.Errorf("control index descriptor: %w", err)
	}
	if mapErr != nil {
		return nil, fmt.Errorf("mmap index segment at %d: %w", offset, mapErr)
	}

	return data, nil
}

func unmapSegments(segments segmentTable) (err error) {
	for i, seg := range segments {
		if unmapErr := syscall.Munmap(seg); unmapErr != nil {
			err = errors.Join(err, fmt.Errorf("unmap index segment %d: %w", i, unmapErr))
		}
	}

	return err
}
