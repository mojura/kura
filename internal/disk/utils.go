package disk

import (
	"errors"
	"fmt"
	"math"
	"os"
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
