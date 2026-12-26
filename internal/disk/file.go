package disk

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

const (
	minAllocRunPages  = 128
	freeHeadroomMult  = 8
	parallelWriteRuns = 8
	maxWriteWorkers   = 4
)

var (
	errInvalidSuperblocks = errors.New("no valid index superblock")
	errInvalidPageOffset  = errors.New("invalid index page offset")
	// ErrInvalidCommit indicates that the proposed root or page range is invalid.
	ErrInvalidCommit = errors.New("invalid index commit")
	// ErrInvalidSyncMode indicates an unrecognized SyncMode value.
	ErrInvalidSyncMode = errors.New("invalid sync mode")
	// ErrUnsupportedFormatVersion indicates that the index superblocks use a
	// recognized KURA format version that this binary cannot read.
	ErrUnsupportedFormatVersion = errors.New("unsupported index format version")
)

// NewFile creates an exclusive index or recovers an existing one using SyncFull.
func NewFile(path string, create bool) (out *File, err error) {
	return NewFileWithSyncMode(path, create, SyncFull)
}

// NewFileWithSyncMode creates an exclusive index or recovers an existing one
// using the specified sync mode.
func NewFileWithSyncMode(path string, create bool, mode SyncMode) (out *File, err error) {
	if !mode.Valid() {
		return nil, ErrInvalidSyncMode
	}

	var d File
	d.syncMode = mode
	d.nextMapSize.Store(segmentSize)
	if d.file, err = os.OpenFile(path, openFlags(create), 0o600); err != nil {
		return nil, fmt.Errorf("open index %q: %w", path, err)
	}

	if err = d.load(create); err != nil {
		return nil, errors.Join(err, discardFile(&d, path, create))
	}

	return &d, nil
}

// File serves concurrent immutable page reads. The writer owns its commit state.
type File struct {
	file              *os.File
	meta              Metadata
	metaOffset        uint64
	nextOffset        uint64
	written           uint64
	runs              []pageRun
	runsMerge         []pageRun
	allocRuns         []pageRun
	writeRuns         []pageRun
	reclaimBuf        []uint64
	freePages         uint64
	txID              atomic.Uint64
	pageCount         atomic.Uint64
	freeCount         atomic.Uint64
	activeMinRun      uint64
	allocGen          uint64
	writeErr          error
	nextMapSize       atomic.Uint64
	segments          atomic.Pointer[segmentTable]
	mapMu             sync.Mutex
	mapDisabled       bool
	closed            bool
	syncMode          SyncMode
	mapFn             func(offset int64, length int) ([]byte, error)
	syncFn            func() error
	writeFn           func(offset uint64, pages []byte) error
	superblockWriteFn func(offset uint64, page []byte, write func([]byte) (int, error)) error
}

// SetFaultHooks installs optional cold-path hooks for fault-injection tests.
func (d *File) SetFaultHooks(
	writeFn func(offset uint64, pages []byte) error,
	syncFn func() error,
	superblockWriteFn func(offset uint64, page []byte, write func([]byte) (int, error)) error,
) {
	d.writeFn = writeFn
	d.syncFn = syncFn
	d.superblockWriteFn = superblockWriteFn
}

// Metadata returns the current commit state for the writer or opener.
func (d *File) Metadata() (out Metadata) {
	return d.meta
}

// NextOffset returns the writer's next append position.
func (d *File) NextOffset() (offset uint64) {
	return d.nextOffset
}

// MakeAllocator returns a non-mutating offset allocator for the next commit.
func (d *File) MakeAllocator() (a PageAllocator) {
	return makePageAllocator(d.allocRuns, d.nextOffset)
}

// FreePages reports the number of recycled page offsets currently available.
func (d *File) FreePages() (count int) {
	return int(d.freePages)
}

// TxID returns the latest committed transaction ID. It is safe for concurrent use.
func (d *File) TxID() (id uint64) {
	return d.txID.Load()
}

// PageCount returns the current committed page count. It is safe for concurrent use.
func (d *File) PageCount() (count uint64) {
	return d.pageCount.Load()
}

// FreePageCount returns the number of recycled page offsets available for reuse.
// It is safe for concurrent use.
func (d *File) FreePageCount() (count uint64) {
	return d.freeCount.Load()
}

// Reclaim returns unreachable, durable, reader-drained page offsets to the
// free list for reuse by subsequent commits.
func (d *File) Reclaim(offsets []uint64) (err error) {
	if d.writeErr != nil {
		return d.writeErr
	}
	if len(offsets) == 0 {
		return nil
	}

	var limit = d.meta.PageCount * PageSize
	for _, offset := range offsets {
		if !ValidOffset(offset) || offset >= limit {
			return errInvalidPageOffset
		}
	}

	d.reclaimBuf = append(d.reclaimBuf[:0], offsets...)
	d.runsMerge, d.freePages = mergeFreeRuns(d.runsMerge, d.runs, d.reclaimBuf)
	d.freeCount.Store(d.freePages)
	d.runs, d.runsMerge = d.runsMerge, d.runs[:0]
	d.reclaimBuf = d.reclaimBuf[:0]
	d.rebuildAllocRuns()
	return nil
}

func (d *File) rebuildAllocRuns() {
	var usedPages uint64
	if d.meta.PageCount > 2+d.freePages {
		usedPages = d.meta.PageCount - 2 - d.freePages
	}

	var minRun = uint64(minAllocRunPages)
	if d.freePages >= freeHeadroomMult*usedPages {
		for _, candidate := range []uint64{16, 8, 4, 1} {
			var sum uint64
			for _, r := range d.runs {
				if r.count >= candidate {
					sum += r.count
				}
			}

			minRun = candidate
			if sum >= d.freePages/2 {
				break
			}
		}
	}

	d.activeMinRun = minRun
	d.allocRuns = d.allocRuns[:0]
	for _, r := range d.runs {
		if r.count >= minRun {
			d.allocRuns = append(d.allocRuns, r)
		}
	}

	slices.SortFunc(d.allocRuns, func(a, b pageRun) int {
		if c := cmp.Compare(a.count, b.count); c != 0 {
			return c
		}

		return cmp.Compare(b.start, a.start)
	})

	d.allocGen++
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

	if err = d.sync(); err != nil {
		return fmt.Errorf("sync initial index superblocks: %w", err)
	}

	d.nextOffset = DataStart
	d.written = DataStart
	d.txID.Store(d.meta.TxID)
	d.pageCount.Store(d.meta.PageCount)
	return nil
}

func (d *File) recover() (err error) {
	var info os.FileInfo
	if info, err = d.file.Stat(); err != nil {
		return fmt.Errorf("stat index for recovery: %w", err)
	}

	if info.Size() < DataStart {
		return errInvalidSuperblocks
	}

	var (
		size             = uint64(info.Size())
		found            bool
		unsupportedMagic string
	)

	for offset := uint64(0); offset < DataStart; offset += PageSize {
		var p Page
		if _, err = d.file.ReadAt(p[:], int64(offset)); err != nil {
			return fmt.Errorf("read index superblock at %d: %w", offset, err)
		}

		var m Metadata
		if m.decode(&p, size/PageSize) {
			if !found || m.TxID > d.meta.TxID {
				d.meta = m
				d.metaOffset = offset
				found = true
			}
			continue
		}

		if unsupportedMagic == "" {
			if magic, ok := hasUnsupportedMagic(&p); ok {
				unsupportedMagic = magic
			}
		}
	}

	if !found {
		if unsupportedMagic != "" {
			return fmt.Errorf("index format %q: %w", unsupportedMagic, ErrUnsupportedFormatVersion)
		}

		return errInvalidSuperblocks
	}

	d.txID.Store(d.meta.TxID)
	d.pageCount.Store(d.meta.PageCount)

	// Preserve orphaned tail pages and leave a partial tail page unused.
	d.nextOffset = (size + PageSize - 1) / PageSize * PageSize
	d.written = size
	if size >= d.nextMapSize.Load() {
		d.mapSegments(size)
	}

	return nil
}

// ReadMapped returns a direct view into a mapped 4 MiB index segment when
// available. Callers must not mutate the page or retain it after Close.
func (d *File) ReadMapped(offset uint64) (p *Page, ok bool) {
	if !ValidOffset(offset) {
		return nil, false
	}

	var table = d.segments.Load()
	if table == nil {
		return nil, false
	}

	var segIdx = offset >> segmentShift
	if segIdx >= uint64(len(*table)) {
		return nil, false
	}

	var segOff = offset & segmentMask
	return (*Page)((*table)[segIdx][segOff : segOff+PageSize]), true
}

// Read loads one immutable page at an aligned data offset.
func (d *File) Read(offset uint64) (p *Page, err error) {
	var ok bool
	if p, ok = d.ReadMapped(offset); ok {
		return p, nil
	}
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
	var pending PendingCommit
	if pending, err = d.StageCommit(root, pages); err != nil {
		return err
	}

	return d.PublishCommit(pending)
}

// StageCommit validates, appends, and syncs index data pages without writing
// the superblock. Callers must invoke PublishCommit only after external
// dependencies are also durable.
func (d *File) StageCommit(root uint64, pages []byte) (pending PendingCommit, err error) {
	return d.stageCommit(root, nil, pages, true)
}

// StageCommitPages validates, writes coalesced recycled and appended pages, and
// syncs index data without writing the superblock.
func (d *File) StageCommitPages(root uint64, offsets []uint64, pages []byte) (pending PendingCommit, err error) {
	return d.stageCommit(root, offsets, pages, false)
}

func (d *File) stageCommit(root uint64, offsets []uint64, pages []byte, sequential bool) (pending PendingCommit, err error) {
	if d.writeErr != nil {
		return pending, d.writeErr
	}
	if len(pages)%PageSize != 0 || d.nextOffset > math.MaxInt64 || d.meta.TxID == math.MaxUint64 {
		return pending, ErrInvalidCommit
	}

	var (
		end         uint64
		count       = d.meta.PageCount
		reusedPages uint64
		usedRuns    int
		remRun      pageRun
	)

	switch sequential {
	case true:
		if uint64(len(pages)) > math.MaxInt64-d.nextOffset {
			return pending, ErrInvalidCommit
		}

		end = d.nextOffset + uint64(len(pages))
		if len(pages) != 0 {
			count = end / PageSize
		}
	default:
		if len(offsets) != len(pages)/PageSize {
			return pending, ErrInvalidCommit
		}

		var check = d.MakeAllocator()
		for _, off := range offsets {
			if off != check.Next() || check.nextOffset > math.MaxInt64 {
				return pending, ErrInvalidCommit
			}
		}

		end = check.nextOffset
		usedRuns = len(d.allocRuns) - len(check.runs)
		remRun = check.cur
		var appended = (end - d.nextOffset) / PageSize
		reusedPages = uint64(len(offsets)) - appended
		if appended > 0 {
			count = end / PageSize
		}
	}

	var m = d.meta
	m.TxID++
	m.Root = root
	m.PageCount = count
	m.DeadPages -= min(m.DeadPages, reusedPages)
	if !m.valid(end/PageSize) || root >= d.meta.PageCount*PageSize && root < d.nextOffset {
		return pending, ErrInvalidCommit
	}

	if len(pages) != 0 {
		switch sequential {
		case true:
			err = d.WritePages(d.nextOffset, pages)
		default:
			err = d.writeCoalescedPages(offsets, pages)
		}
		if err != nil {
			d.writeErr = err
			return pending, err
		}
		if err = d.syncData(); err != nil {
			d.writeErr = err
			return pending, err
		}
	}

	pending.meta = m
	pending.end = end
	pending.reusedPages = reusedPages
	pending.usedRuns = usedRuns
	pending.remRun = remRun
	pending.allocGen = d.allocGen
	pending.staged = true
	return pending, nil
}

// PublishCommit writes and syncs the next superblock for a staged commit and
// exposes any newly completed segments.
func (d *File) PublishCommit(pending PendingCommit) (err error) {
	if d.writeErr != nil {
		return d.writeErr
	}
	if !pending.staged || pending.allocGen != d.allocGen || pending.meta.TxID != d.meta.TxID+1 || pending.end < d.nextOffset || pending.end%PageSize != 0 || pending.usedRuns > len(d.allocRuns) || pending.reusedPages > d.freePages || !pending.meta.valid(pending.end/PageSize) {
		return ErrInvalidCommit
	}

	return d.publish(pending.meta, pending.end, pending.reusedPages, pending.usedRuns, pending.remRun)
}

// CommitBuilt publishes pages streamed to a fresh, unpublished index.
func (d *File) CommitBuilt(root, end uint64) (err error) {
	return d.CommitBuiltWithGarbage(root, end, 0)
}

// CommitBuiltWithGarbage includes value-log bytes superseded during bulk loading.
func (d *File) CommitBuiltWithGarbage(root, end, deadValueBytes uint64) (err error) {
	if d.writeErr != nil {
		return d.writeErr
	}

	var m = Metadata{TxID: 1, Root: root, PageCount: end / PageSize, DeadValueBytes: deadValueBytes}
	if d.nextOffset != DataStart || d.meta.TxID != 0 || end%PageSize != 0 || end > math.MaxInt64 || !m.valid(m.PageCount) {
		return ErrInvalidCommit
	}

	if end > DataStart {
		if err = d.syncData(); err != nil {
			d.writeErr = err
			return err
		}
	}
	if err = d.publish(m, end, 0, 0, pageRun{}); err != nil {
		return err
	}

	// Both slots must recover the compacted data, including before the next write.
	return d.Commit(root, nil)
}

// WritePages writes an append range before publishing its root.
func (d *File) WritePages(offset uint64, pages []byte) (err error) {
	if d.writeFn != nil {
		return d.writeFn(offset, pages)
	}

	var n int
	n, err = d.file.WriteAt(pages, int64(offset))
	if n > 0 && offset <= math.MaxUint64-uint64(n) {
		d.written = max(d.written, offset+uint64(n))
	}
	if err != nil {
		return fmt.Errorf("append index pages at %d: %w", offset, err)
	}

	return nil
}

func (d *File) writeCoalescedPages(offsets []uint64, pages []byte) (err error) {
	d.writeRuns = d.writeRuns[:0]
	var start int
	for start < len(offsets) {
		var end = start + 1
		for end < len(offsets) && offsets[end] == offsets[end-1]+PageSize {
			end++
		}

		d.writeRuns = append(d.writeRuns, pageRun{
			start: uint64(start),
			count: uint64(end - start),
		})
		start = end
	}

	if d.writeFn != nil || len(d.writeRuns) < parallelWriteRuns || runtime.GOMAXPROCS(0) <= 1 {
		for _, r := range d.writeRuns {
			var idx = int(r.start)
			var cnt = int(r.count)
			if err = d.WritePages(offsets[idx], pages[idx*PageSize:(idx+cnt)*PageSize]); err != nil {
				return err
			}
		}

		return nil
	}

	var workers = min(maxWriteWorkers, runtime.GOMAXPROCS(0), len(d.writeRuns))
	var (
		next    atomic.Int64
		wg      sync.WaitGroup
		errs    [maxWriteWorkers]error
		written [maxWriteWorkers]uint64
	)

	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			for {
				var i = int(next.Add(1) - 1)
				if i >= len(d.writeRuns) {
					return
				}

				var (
					r      = d.writeRuns[i]
					idx    = int(r.start)
					cnt    = int(r.count)
					offset = offsets[idx]
					slice  = pages[idx*PageSize : (idx+cnt)*PageSize]
					n      int
					wErr   error
				)

				n, wErr = d.file.WriteAt(slice, int64(offset))
				if n > 0 && offset <= math.MaxUint64-uint64(n) {
					written[id] = max(written[id], offset+uint64(n))
				}
				if wErr != nil {
					errs[id] = fmt.Errorf("append index pages at %d: %w", offset, wErr)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	for i := range workers {
		d.written = max(d.written, written[i])
	}

	return errors.Join(errs[:workers]...)
}

func (d *File) publish(m Metadata, end, reusedPages uint64, usedRuns int, remRun pageRun) (err error) {
	var metaOffset = PageSize - d.metaOffset
	if err = d.writeAndSyncSuperblock(m, metaOffset); err != nil {
		// A failed sync can leave either superblock durable. Reopen to recover.
		d.writeErr = err
		return err
	}

	if usedRuns > 0 {
		var tailStart = len(d.allocRuns) - usedRuns
		for i := tailStart; i < len(d.allocRuns); i++ {
			var ar = d.allocRuns[i]
			var idx, found = slices.BinarySearchFunc(d.runs, ar.start, func(r pageRun, target uint64) int {
				return cmp.Compare(r.start, target)
			})
			if found {
				switch i == tailStart && remRun.count > 0 {
				case true:
					d.runs[idx] = remRun
				default:
					d.runs[idx].count = 0
				}
			}
		}

		switch remRun.count > 0 && remRun.count >= d.activeMinRun {
		case true:
			d.allocRuns[tailStart] = remRun
			d.allocRuns = d.allocRuns[:tailStart+1]
		default:
			d.allocRuns = d.allocRuns[:tailStart]
		}
		d.freePages -= reusedPages
		d.freeCount.Store(d.freePages)
		d.allocGen++
	}
	d.meta = m
	d.txID.Store(m.TxID)
	d.pageCount.Store(m.PageCount)
	d.metaOffset = metaOffset
	d.nextOffset = end
	if end >= d.nextMapSize.Load() {
		d.mapCommitted(end)
	}

	return nil
}

func (d *File) mapCommitted(end uint64) {
	if end > d.written {
		if info, err := d.file.Stat(); err == nil && info.Size() > 0 {
			d.written = max(d.written, uint64(info.Size()))
		}
	}

	if target := min(end, d.written); target >= d.nextMapSize.Load() {
		d.mapSegments(target)
	}
}

func (d *File) mapSegments(target uint64) {
	d.mapMu.Lock()
	defer d.mapMu.Unlock()

	if d.closed || d.mapDisabled {
		return
	}

	if target > math.MaxInt64 {
		target = math.MaxInt64
	}

	var shifted = target >> segmentShift
	if shifted > uint64(math.MaxInt) {
		shifted = uint64(math.MaxInt)
	}

	var (
		targetCount = int(shifted)
		cur         = d.segments.Load()
		curCount    int
	)

	if cur != nil {
		curCount = len(*cur)
	}
	if targetCount <= curCount {
		d.updateNextMapSize(curCount)
		return
	}

	var next = make(segmentTable, curCount, targetCount)
	if cur != nil {
		copy(next, *cur)
	}

	for i := curCount; i < targetCount; i++ {
		var (
			seg []byte
			err error
		)

		if seg, err = d.mapSegment(int64(i)*segmentSize, segmentSize); err != nil {
			d.mapDisabled = true
			d.nextMapSize.Store(math.MaxUint64)
			break
		}

		next = append(next, seg)
	}

	if len(next) > curCount {
		d.segments.Store(&next)
	}
	if !d.mapDisabled {
		d.updateNextMapSize(len(next))
	}
}

func (d *File) mapSegment(offset int64, length int) (data []byte, err error) {
	if d.mapFn != nil {
		return d.mapFn(offset, length)
	}

	return mapFileSegment(d.file, offset, length)
}

func (d *File) updateNextMapSize(mappedCount int) {
	var next = uint64(mappedCount) + 1
	if next > math.MaxUint64>>segmentShift {
		d.nextMapSize.Store(math.MaxUint64)
		return
	}

	d.nextMapSize.Store(next << segmentShift)
}

func (d *File) syncData() (err error) {
	if err = d.sync(); err != nil {
		return fmt.Errorf("sync index pages: %w", err)
	}

	return nil
}

func (d *File) writeAndSyncSuperblock(m Metadata, metaOffset uint64) (err error) {
	var p Page
	m.encode(&p)
	switch {
	case d.superblockWriteFn != nil:
		err = d.superblockWriteFn(metaOffset, p[:], func(data []byte) (int, error) {
			return d.file.WriteAt(data, int64(metaOffset))
		})
	default:
		_, err = d.file.WriteAt(p[:], int64(metaOffset))
	}
	if err != nil {
		return fmt.Errorf("write index superblock at %d: %w", metaOffset, err)
	}

	if err = d.sync(); err != nil {
		return fmt.Errorf("sync index superblock at %d: %w", metaOffset, err)
	}

	return nil
}

func (d *File) sync() (err error) {
	if d.syncFn != nil {
		return d.syncFn()
	}

	return syncFile(d.file, d.syncMode)
}

// Close releases the index file and its mapped segments after its last reader finishes.
func (d *File) Close() (err error) {
	d.mapMu.Lock()
	d.closed = true
	d.nextMapSize.Store(math.MaxUint64)
	var table = d.segments.Swap(nil)
	d.mapMu.Unlock()

	d.runs = nil
	d.runsMerge = nil
	d.allocRuns = nil
	d.writeRuns = nil
	d.reclaimBuf = nil
	d.freePages = 0
	d.freeCount.Store(0)
	d.allocGen++

	if table != nil {
		err = unmapSegments(*table)
	}
	if closeErr := d.file.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close index: %w", closeErr))
	}

	return err
}
