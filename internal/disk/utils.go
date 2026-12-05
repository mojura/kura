package disk

import (
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"syscall"
)

// ValidOffset reports whether offset can address a complete data page.
func ValidOffset(offset uint64) (valid bool) {
	return offset >= DataStart && offset%PageSize == 0 && offset <= math.MaxInt64-PageSize
}

func hasUnsupportedMagic(p *Page) (magic string, ok bool) {
	if string(p[:4]) != metaMagicPrefix {
		return "", false
	}

	for _, b := range p[4:8] {
		if b < '0' || b > '9' {
			return "", false
		}
	}

	magic = string(p[:8])
	if magic == metaMagic {
		return "", false
	}

	return magic, true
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

// mergeFreeRuns coalesces existing runs (sorted ascending by start, ignoring
// count==0 entries) with newly reclaimed offsets (unsorted) into dst sorted
// ascending by start, deduplicating and merging adjacent ranges.
func mergeFreeRuns(dst, existing []pageRun, added []uint64) (out []pageRun, totalPages uint64) {
	slices.Sort(added)
	out = dst[:0]

	var (
		i   int
		j   int
		has bool
	)

	push := func(start, count uint64) {
		if count == 0 {
			return
		}
		if has {
			var prev = &out[len(out)-1]
			var prevEnd = prev.start + prev.count*PageSize
			if start < prevEnd {
				// Overlap/duplicate: only add pages past prevEnd.
				var end = start + count*PageSize
				if end <= prevEnd {
					return
				}
				var extra = (end - prevEnd) / PageSize
				prev.count += extra
				totalPages += extra
				return
			}
			if start == prevEnd {
				prev.count += count
				totalPages += count
				return
			}
		}

		out = append(out, pageRun{start: start, count: count})
		totalPages += count
		has = true
	}

	for i < len(existing) || j < len(added) {
		for i < len(existing) && existing[i].count == 0 {
			i++
		}

		if i >= len(existing) && j >= len(added) {
			break
		}

		var takeExisting bool
		switch {
		case j >= len(added):
			takeExisting = true
		case i >= len(existing):
			takeExisting = false
		default:
			takeExisting = existing[i].start <= added[j]
		}

		switch takeExisting {
		case true:
			push(existing[i].start, existing[i].count)
			i++
		default:
			var start = added[j]
			var count uint64 = 1
			j++
			for j < len(added) {
				if added[j] == start+(count-1)*PageSize {
					j++
					continue
				}
				if added[j] == start+count*PageSize {
					count++
					j++
					continue
				}
				break
			}

			push(start, count)
		}
	}

	return out, totalPages
}
