package disk

import (
	"errors"
	"fmt"
	"math"
	"os"
)

var (
	errInvalidSuperblocks = errors.New("no valid index superblock")
	errInvalidPageOffset  = errors.New("invalid index page offset")
	// ErrInvalidCommit indicates that the proposed root or page range is invalid.
	ErrInvalidCommit = errors.New("invalid index commit")
)

// NewFile creates an exclusive index or recovers an existing one.
func NewFile(path string, create bool) (d *File, err error) {
	d = &File{}
	if d.file, err = os.OpenFile(path, openFlags(create), 0o600); err != nil {
		return nil, fmt.Errorf("open index %q: %w", path, err)
	}

	if err = d.load(create); err != nil {
		return nil, errors.Join(err, discardFile(d, path, create))
	}

	return d, nil
}

// File serves concurrent immutable page reads. The writer owns its commit state.
type File struct {
	file       *os.File
	meta       Metadata
	metaOffset uint64
	nextOffset uint64
	writeErr   error
}

// Metadata returns the current commit state for the writer or opener.
func (d *File) Metadata() (out Metadata) {
	return d.meta
}

// NextOffset returns the writer's next append position.
func (d *File) NextOffset() (offset uint64) {
	return d.nextOffset
}

// WriteError reports why further commits require reopening the index.
func (d *File) WriteError() (err error) {
	return d.writeErr
}

// BlockWrites records an uncertain publication and prevents further commits.
func (d *File) BlockWrites(err error) {
	d.writeErr = err
}

func (d *File) load(create bool) (err error) {
	switch create {
	case true:
		return d.initialize()
	default:
		return d.recover()
	}
}

func (d *File) initialize() (err error) {
	var first Page
	var header [DataStart]byte
	d.meta = Metadata{PageCount: 2}
	d.meta.encode(&first)
	copy(header[:], first[:])
	if _, err = d.file.WriteAt(header[:], 0); err != nil {
		return fmt.Errorf("initialize index superblocks: %w", err)
	}

	if err = d.file.Sync(); err != nil {
		return fmt.Errorf("sync initial index superblocks: %w", err)
	}

	d.nextOffset = DataStart
	return nil
}

func (d *File) recover() (err error) {
	var info os.FileInfo
	if info, err = d.file.Stat(); err != nil {
		return fmt.Errorf("stat index for recovery: %w", err)
	}

	var size = uint64(info.Size())
	if size < DataStart {
		return errInvalidSuperblocks
	}

	var found bool
	for offset := uint64(0); offset < DataStart; offset += PageSize {
		var p Page
		if _, err = d.file.ReadAt(p[:], int64(offset)); err != nil {
			return fmt.Errorf("read index superblock at %d: %w", offset, err)
		}

		var m Metadata
		if m.decode(&p, size/PageSize) && (!found || m.TxID > d.meta.TxID) {
			d.meta = m
			d.metaOffset = offset
			found = true
		}
	}

	if !found {
		return errInvalidSuperblocks
	}

	// Preserve orphaned tail pages and leave a partial tail page unused.
	d.nextOffset = (size + PageSize - 1) / PageSize * PageSize
	return nil
}

// Read loads one immutable page at an aligned data offset.
func (d *File) Read(offset uint64) (p *Page, err error) {
	if !ValidOffset(offset) {
		return nil, errInvalidPageOffset
	}

	p = new(Page)
	if _, err = d.file.ReadAt(p[:], int64(offset)); err != nil {
		return nil, fmt.Errorf("read index page at %d: %w", offset, err)
	}

	return p, nil
}

// Commit publishes root after durably appending packed pages at NextOffset.
// Callers must first make any referenced external values durable.
func (d *File) Commit(root uint64, pages []byte) (err error) {
	if d.writeErr != nil {
		return d.writeErr
	}

	if len(pages)%PageSize != 0 || d.nextOffset > math.MaxInt64 || uint64(len(pages)) > math.MaxInt64-d.nextOffset || d.meta.TxID == math.MaxUint64 {
		return ErrInvalidCommit
	}

	var end = d.nextOffset + uint64(len(pages))
	var count = d.meta.PageCount
	if len(pages) != 0 {
		count = end / PageSize
	}

	var m = Metadata{TxID: d.meta.TxID + 1, Root: root, PageCount: count}
	if !m.valid(end/PageSize) || root >= d.meta.PageCount*PageSize && root < d.nextOffset {
		return ErrInvalidCommit
	}

	if len(pages) != 0 {
		if err = d.WritePages(d.nextOffset, pages); err != nil {
			d.writeErr = err
			return err
		}
	}

	return d.publish(m, end)
}

// CommitBuilt publishes pages streamed to a fresh, unpublished index.
func (d *File) CommitBuilt(root, end uint64) (err error) {
	var m = Metadata{TxID: 1, Root: root, PageCount: end / PageSize}
	if d.nextOffset != DataStart || d.meta.TxID != 0 || end%PageSize != 0 || end > math.MaxInt64 || !m.valid(m.PageCount) {
		return ErrInvalidCommit
	}

	if err = d.publish(m, end); err != nil {
		return err
	}

	// Both slots must recover the compacted data, including before the next write.
	return d.Commit(root, nil)
}

// WritePages writes an append range before publishing its root.
func (d *File) WritePages(offset uint64, pages []byte) (err error) {
	if _, err = d.file.WriteAt(pages, int64(offset)); err != nil {
		return fmt.Errorf("append index pages at %d: %w", offset, err)
	}

	return nil
}

func (d *File) publish(m Metadata, end uint64) (err error) {
	var metaOffset = PageSize - d.metaOffset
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

func (d *File) flush(m Metadata, metaOffset uint64) (err error) {
	if err = d.file.Sync(); err != nil {
		return fmt.Errorf("sync index pages: %w", err)
	}

	var p Page
	m.encode(&p)
	if _, err = d.file.WriteAt(p[:], int64(metaOffset)); err != nil {
		return fmt.Errorf("write index superblock at %d: %w", metaOffset, err)
	}

	if err = d.file.Sync(); err != nil {
		return fmt.Errorf("sync index superblock at %d: %w", metaOffset, err)
	}

	return nil
}

// Close releases the index file after its last reader finishes.
func (d *File) Close() (err error) {
	if err = d.file.Close(); err != nil {
		return fmt.Errorf("close index: %w", err)
	}

	return nil
}
