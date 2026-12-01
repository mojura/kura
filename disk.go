package kura

import (
	"errors"
	"fmt"
	"math"
	"os"
)

const (
	pageSize  = 4096
	dataStart = 2 * pageSize
)

var (
	errInvalidSuperblocks = errors.New("no valid index superblock")
	errInvalidPageOffset  = errors.New("invalid index page offset")
	errInvalidCommit      = errors.New("invalid index commit")
)

type page [pageSize]byte

func newDisk(path string, create bool) (d *disk, err error) {
	var flags = os.O_RDWR
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}

	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open index %q: %w", path, err)
	}

	d = &disk{file: f}
	if create {
		err = d.initialize()
	} else {
		err = d.recover()
	}

	if err != nil {
		err = errors.Join(err, d.close())
		if create {
			if removeErr := os.Remove(path); removeErr != nil {
				err = errors.Join(err, fmt.Errorf("remove uninitialized index %q: %w", path, removeErr))
			}
		}
		return nil, err
	}

	return d, nil
}

// disk serves concurrent immutable page reads. The writer owns its commit state.
type disk struct {
	file       *os.File
	meta       superblock
	metaOffset uint64
	nextOffset uint64
	writeErr   error
}

func (d *disk) initialize() (err error) {
	var first page
	var header [dataStart]byte
	d.meta = superblock{pageCount: 2}
	d.meta.encode(&first)
	copy(header[:], first[:])
	if _, err = d.file.WriteAt(header[:], 0); err != nil {
		return fmt.Errorf("initialize index superblocks: %w", err)
	}

	if err = d.file.Sync(); err != nil {
		return fmt.Errorf("sync initial index superblocks: %w", err)
	}

	d.nextOffset = dataStart
	return nil
}

func (d *disk) recover() (err error) {
	info, err := d.file.Stat()
	if err != nil {
		return fmt.Errorf("stat index for recovery: %w", err)
	}

	var size = uint64(info.Size())
	if size < dataStart {
		return errInvalidSuperblocks
	}

	var found bool
	for offset := uint64(0); offset < dataStart; offset += pageSize {
		var p page
		if _, err = d.file.ReadAt(p[:], int64(offset)); err != nil {
			return fmt.Errorf("read index superblock at %d: %w", offset, err)
		}

		var m superblock
		if m.decode(&p, size/pageSize) && (!found || m.txID > d.meta.txID) {
			d.meta = m
			d.metaOffset = offset
			found = true
		}
	}

	if !found {
		return errInvalidSuperblocks
	}

	// Preserve orphaned tail pages and leave a partial tail page unused.
	d.nextOffset = (size + pageSize - 1) / pageSize * pageSize
	return nil
}

func (d *disk) read(offset uint64) (p *page, err error) {
	if !validPageOffset(offset) {
		return nil, errInvalidPageOffset
	}

	p = new(page)
	if _, err = d.file.ReadAt(p[:], int64(offset)); err != nil {
		return nil, fmt.Errorf("read index page at %d: %w", offset, err)
	}

	return p, nil
}

// commit publishes root after durably appending packed pages at nextOffset.
// Callers must first make any referenced external values durable.
func (d *disk) commit(root uint64, pages []byte) (err error) {
	if d.writeErr != nil {
		return d.writeErr
	}

	if len(pages)%pageSize != 0 || d.nextOffset > math.MaxInt64 || uint64(len(pages)) > math.MaxInt64-d.nextOffset || d.meta.txID == math.MaxUint64 {
		return errInvalidCommit
	}

	var end = d.nextOffset + uint64(len(pages))
	var count = d.meta.pageCount
	if len(pages) != 0 {
		count = end / pageSize
	}

	var m = superblock{txID: d.meta.txID + 1, rootPageOffset: root, pageCount: count}
	if !m.valid(end/pageSize) || root >= d.meta.pageCount*pageSize && root < d.nextOffset {
		return errInvalidCommit
	}

	if len(pages) != 0 {
		if err = d.writePages(d.nextOffset, pages); err != nil {
			d.writeErr = err
			return err
		}
	}

	return d.publish(m, end)
}

// commitBuilt publishes pages streamed to a fresh, unpublished index.
func (d *disk) commitBuilt(root, end uint64) (err error) {
	var m = superblock{txID: 1, rootPageOffset: root, pageCount: end / pageSize}
	if d.nextOffset != dataStart || d.meta.txID != 0 || end%pageSize != 0 || end > math.MaxInt64 || !m.valid(m.pageCount) {
		return errInvalidCommit
	}

	if err = d.publish(m, end); err != nil {
		return err
	}

	// Both slots must recover the compacted data, including before the next write.
	return d.commit(root, nil)
}

func (d *disk) writePages(offset uint64, pages []byte) (err error) {
	if _, err = d.file.WriteAt(pages, int64(offset)); err != nil {
		return fmt.Errorf("append index pages at %d: %w", offset, err)
	}

	return nil
}

func (d *disk) publish(m superblock, end uint64) (err error) {
	var metaOffset = pageSize - d.metaOffset
	if err = d.flush(m, metaOffset); err != nil {
		// A failed sync can leave either superblock durable. Reopen to recover.
		d.writeErr = err
		return err
	}

	d.meta = m
	d.metaOffset = metaOffset
	d.nextOffset = end
	return nil
}

func (d *disk) flush(m superblock, metaOffset uint64) (err error) {
	if err = d.file.Sync(); err != nil {
		return fmt.Errorf("sync index pages: %w", err)
	}

	var p page
	m.encode(&p)
	if _, err = d.file.WriteAt(p[:], int64(metaOffset)); err != nil {
		return fmt.Errorf("write index superblock at %d: %w", metaOffset, err)
	}

	if err = d.file.Sync(); err != nil {
		return fmt.Errorf("sync index superblock at %d: %w", metaOffset, err)
	}

	return nil
}

func (d *disk) close() (err error) {
	if err = d.file.Close(); err != nil {
		return fmt.Errorf("close index: %w", err)
	}

	return nil
}
