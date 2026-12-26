package kura

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/mojura/kura/internal/cache"
	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	generationPrefix = "gen-"
	currentFile      = "CURRENT"
	indexFile        = "index"
	valueFile        = "values.log"
	cachePages       = 1024
	maxEpochPool     = 16
	parallelFlushMin = 8
)

func newGeneration(dir string, create bool, syncMode SyncMode) (out *generation, err error) {
	var g generation
	g.dir = dir
	g.syncMode = syncMode
	if g.index, err = disk.NewFileWithSyncMode(filepath.Join(dir, indexFile), create, disk.SyncMode(syncMode)); err != nil {
		if errors.Is(err, disk.ErrUnsupportedFormatVersion) {
			return nil, fmt.Errorf("%w: %s", ErrUnsupportedFormatVersion, err)
		}

		return nil, err
	}

	if g.values, err = valuelog.NewLogWithSyncMode(filepath.Join(dir, valueFile), create, valuelog.SyncMode(syncMode)); err != nil {
		return nil, errors.Join(err, g.index.Close())
	}

	var meta = g.index.Metadata()
	// Previous epochs are gone, but their page offsets are not reusable.
	g.priorDeadPages = meta.DeadPages
	if meta.DeadValueBytes <= g.values.Size() {
		g.deadValueBytes.Store(meta.DeadValueBytes)
	}

	g.pages = cache.NewCache(g.index.Read, cachePages)
	g.read = g.readPage
	g.activeEpoch = newReadEpoch(&g, epochTagStep)
	g.refs.Store(2)
	return &g, nil
}

// A store owns the base reference to its active generation while retired is
// false. Readers pin a sharded readEpoch so index and value-log files remain
// open and retired pages stay quarantined until every older epoch drains.
type generation struct {
	dir            string
	syncMode       SyncMode
	index          *disk.File
	values         *valuelog.Log
	pages          *cache.Cache
	read           tree.Reader
	syncValues     func() error
	stageIndex     func(uint64, []uint64, []byte) (disk.PendingCommit, error)
	publishIndex   func(disk.PendingCommit) error
	_              [64]byte
	epochMu        sync.Mutex
	activeEpoch    *readEpoch
	quarantine     []*readEpoch
	epochPool      []*readEpoch
	readyEpochs    []*readEpoch
	refs           atomic.Int64
	deadValueBytes atomic.Uint64
	priorDeadPages uint64
	pinnedCount    *atomic.Int64
	retired        atomic.Bool
	closed         atomic.Bool
}

func (g *generation) retain(shard uint32) (ok bool) {
	return g.activeEpoch.retain(shard, g.activeEpoch.tag)
}

func (g *generation) release(shard uint32) (err error) {
	return g.activeEpoch.release(shard, g.activeEpoch.tag)
}

func (g *generation) releaseEpoch() (err error) {
	if g.refs.Add(-1) == 0 {
		return g.closeFiles()
	}

	return nil
}

func (g *generation) rotateEpoch(retired []uint64) (prev, next *readEpoch) {
	g.epochMu.Lock()
	prev = g.activeEpoch
	switch n := len(g.epochPool); n > 0 {
	case true:
		next = g.epochPool[n-1]
		g.epochPool[n-1] = nil
		g.epochPool = g.epochPool[:n-1]
		next.reset(g, nextEpochTag(next.tag))
	default:
		next = newReadEpoch(g, epochTagStep)
	}

	g.refs.Add(1)
	prev.retiredPages = append(prev.retiredPages[:0], retired...)
	g.quarantine = append(g.quarantine, prev)
	g.activeEpoch = next
	g.epochMu.Unlock()
	return prev, next
}

func (g *generation) drainEpochs() (err error) {
	g.epochMu.Lock()
	var n int
	for n < len(g.quarantine) && g.quarantine[n].drained.Load() {
		n++
	}

	if n == 0 {
		g.epochMu.Unlock()
		return nil
	}

	g.readyEpochs = append(g.readyEpochs[:0], g.quarantine[:n]...)
	var rem = copy(g.quarantine, g.quarantine[n:])
	clear(g.quarantine[rem:])
	g.quarantine = g.quarantine[:rem]
	g.epochMu.Unlock()

	for _, e := range g.readyEpochs {
		if len(e.retiredPages) > 0 {
			g.pages.Invalidate(e.retiredPages)
			if reclaimErr := g.index.Reclaim(e.retiredPages); reclaimErr != nil {
				err = errors.Join(err, reclaimErr)
			}
			e.retiredPages = e.retiredPages[:0]
		}
	}

	g.epochMu.Lock()
	for i, e := range g.readyEpochs {
		if len(g.epochPool) < maxEpochPool {
			g.epochPool = append(g.epochPool, e)
		}
		g.readyEpochs[i] = nil
	}

	g.readyEpochs = g.readyEpochs[:0]
	g.epochMu.Unlock()
	return err
}

func (g *generation) retire() (err error) {
	if !g.retired.CompareAndSwap(false, true) {
		return nil
	}

	g.epochMu.Lock()
	var active = g.activeEpoch
	g.epochPool = nil
	g.epochMu.Unlock()

	if active != nil {
		err = active.retire()
	}
	if g.refs.Add(-1) == 0 {
		err = errors.Join(err, g.closeFiles())
	}

	return err
}

func (g *generation) closeFiles() (err error) {
	err = errors.Join(g.index.Close(), g.values.Close())
	g.closed.Store(true)
	if g.pinnedCount != nil {
		g.pinnedCount.Add(-1)
	}
	return err
}

func (g *generation) discard() (err error) {
	return errors.Join(g.retire(), removeGeneration(g.dir))
}

func (g *generation) refCount() (total int64) {
	if !g.retired.Load() {
		total = 1
	}

	g.epochMu.Lock()
	if g.activeEpoch != nil {
		total += g.activeEpoch.pinCount()
	}
	for _, e := range g.quarantine {
		total += e.pinCount()
	}

	g.epochMu.Unlock()

	return total
}

func (g *generation) readPage(offset uint64) (p *disk.Page, err error) {
	var ok bool
	if p, ok = g.index.ReadMapped(offset); ok {
		return p, nil
	}

	return g.pages.Read(offset)
}

func (g *generation) readValue(entry tree.Entry, verifyChecksum bool) (value []byte, err error) {
	if entry.Ref.Length == 0 {
		return bytes.Clone(entry.Value), nil
	}

	return g.values.Read(entry.Key, entry.Ref, verifyChecksum)
}

func (g *generation) readEntryView(entry tree.Entry, scratch *[]byte, verifyChecksum bool) (key, value []byte, err error) {
	key = entry.Key[:len(entry.Key):len(entry.Key)]
	if entry.Ref.Length == 0 {
		return key, entry.Value[:len(entry.Value):len(entry.Value)], nil
	}

	if value, err = g.values.ReadView(entry.Key, entry.Ref, scratch, verifyChecksum); err != nil {
		return nil, nil, err
	}

	return key, value, nil
}

func (g *generation) commit(edit *tree.Editor, batch *valuelog.Batch) (root uint64, err error) {
	var (
		alloc   = g.index.MakeAllocator()
		offsets []uint64
		pages   []byte
		logged  bool
	)

	if root, offsets, logged, err = edit.PlanPages(&alloc, batch.Append); err != nil {
		return 0, err
	}

	if root == g.index.Metadata().Root {
		if !logged {
			return root, nil
		}

		if err = batch.Flush(); err != nil {
			return 0, err
		}

		return root, g.syncValueLog()
	}

	var pending disk.PendingCommit
	switch logged {
	case true:
		if pages, err = g.flushAndPack(edit, batch, len(offsets)); err != nil {
			return 0, err
		}

		pending, err = g.syncDataBarrier(root, offsets, pages)
	default:
		if pages, err = edit.PackPages(); err != nil {
			return 0, err
		}

		pending, err = g.stageIndexCommit(root, offsets, pages)
	}
	if err != nil {
		return 0, err
	}

	pending.SetGarbage(uint64(len(edit.Retired())), g.deadValueBytes.Load()+edit.DeadValueBytes())
	if err = g.publishIndexCommit(pending); err != nil {
		return 0, err
	}

	return root, nil
}

func (g *generation) flushAndPack(edit *tree.Editor, batch *valuelog.Batch, pageCount int) (pages []byte, err error) {
	if pageCount < parallelFlushMin || runtime.GOMAXPROCS(0) <= 1 {
		if pages, err = edit.PackPages(); err != nil {
			return nil, err
		}
		if err = batch.Flush(); err != nil {
			return nil, err
		}

		return pages, nil
	}

	var (
		wg       sync.WaitGroup
		flushErr error
		packErr  error
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		flushErr = batch.Flush()
	}()

	pages, packErr = edit.PackPages()
	wg.Wait()
	if err = errors.Join(flushErr, packErr); err != nil {
		return nil, err
	}

	return pages, nil
}

func (g *generation) syncDataBarrier(root uint64, offsets []uint64, pages []byte) (pending disk.PendingCommit, err error) {
	if g.syncMode == SyncNone && g.syncValues == nil {
		return g.stageIndexCommit(root, offsets, pages)
	}

	var (
		wg        sync.WaitGroup
		valuesErr error
		indexErr  error
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		valuesErr = g.syncValueLog()
	}()

	pending, indexErr = g.stageIndexCommit(root, offsets, pages)
	wg.Wait()
	if err = errors.Join(valuesErr, indexErr); err != nil {
		return disk.PendingCommit{}, err
	}

	return pending, nil
}

func (g *generation) syncValueLog() (err error) {
	if g.syncValues != nil {
		return g.syncValues()
	}

	return g.values.Sync()
}

func (g *generation) stageIndexCommit(root uint64, offsets []uint64, pages []byte) (pending disk.PendingCommit, err error) {
	if g.stageIndex != nil {
		return g.stageIndex(root, offsets, pages)
	}

	return g.index.StageCommitPages(root, offsets, pages)
}

func (g *generation) publishIndexCommit(pending disk.PendingCommit) (err error) {
	if g.publishIndex != nil {
		return g.publishIndex(pending)
	}

	return g.index.PublishCommit(pending)
}

func (g *generation) rebuild(c *Cursor, closing *atomic.Bool) (root uint64, err error) {
	var (
		builder = tree.MakeBuilder(g.index.WritePages)
		batch   = valuelog.MakeBatch(g.values)
		slab    []byte
		count   int
	)

	cloneBytes := func(src []byte) []byte {
		if len(src) == 0 {
			return []byte{}
		}
		if len(src) > cap(slab)-len(slab) {
			slab = make([]byte, 0, max(64<<10, len(src)))
		}
		var start = len(slab)
		slab = append(slab, src...)
		return slab[start : start+len(src) : start+len(src)]
	}

	for k, _ := c.Next(); k != nil; k, _ = c.Next() {
		count++
		if closing != nil && count&255 == 0 && closing.Load() {
			return 0, ErrClosed
		}

		if err = g.addRecord(&builder, &batch, c, cloneBytes); err != nil {
			return 0, err
		}
	}

	if err = c.Err(); err != nil {
		return 0, err
	}
	if closing != nil && closing.Load() {
		return 0, ErrClosed
	}

	var end uint64
	if root, end, err = builder.Finish(); err != nil {
		return 0, err
	}
	if err = batch.Flush(); err != nil {
		return 0, err
	}
	if err = g.values.Sync(); err != nil {
		return 0, err
	}
	if err = g.index.CommitBuilt(root, end); err != nil {
		return 0, err
	}

	return root, nil
}

func (g *generation) addRecord(builder *tree.Builder, batch *valuelog.Batch, c *Cursor, cloneBytes func([]byte) []byte) (err error) {
	var (
		key   = cloneBytes(c.KeyView())
		value = c.ValueView()
	)

	if len(value) <= valuelog.InlineLimit {
		return builder.Add(key, cloneBytes(value), valuelog.Ref{})
	}

	var ref valuelog.Ref
	if ref, err = batch.Append(key, value); err != nil {
		return err
	}

	return builder.Add(key, nil, ref)
}

func (g *generation) preparePublish() (path string, err error) {
	if err = syncDirectory(g.dir); err != nil {
		return "", err
	}

	var parent = filepath.Dir(g.dir)
	if err = syncDirectory(parent); err != nil {
		return "", err
	}

	return createManifest(parent, filepath.Base(g.dir))
}

func (g *generation) publishManifest(path string) (renamed bool, err error) {
	var parent = filepath.Dir(g.dir)
	if err = os.Rename(path, filepath.Join(parent, currentFile)); err != nil {
		return false, fmt.Errorf("publish generation manifest: %w", err)
	}

	return true, syncDirectory(parent)
}

// publish switches CURRENT to this generation. If the final directory sync
// fails after rename, either generation may be selected on recovery.
func (g *generation) publish() (renamed bool, err error) {
	var path string
	if path, err = g.preparePublish(); err != nil {
		return false, err
	}

	if renamed, err = g.publishManifest(path); !renamed {
		return false, errors.Join(err, removeManifest(path))
	}

	return true, err
}
