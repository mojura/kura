package kura

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	refShardCount    = 32
	refShardMask     = refShardCount - 1
	refShardSealed   = -(1 << 50)
)

func newGeneration(dir string, create bool) (g *generation, err error) {
	g = &generation{dir: dir}
	if g.index, err = disk.NewFile(filepath.Join(dir, indexFile), create); err != nil {
		return nil, err
	}

	if g.values, err = valuelog.NewLog(filepath.Join(dir, valueFile), create); err != nil {
		return nil, errors.Join(err, g.index.Close())
	}

	g.pages = cache.NewCache(g.index.Read, cachePages)
	g.read = g.readPage
	g.remainingShards.Store(refShardCount)
	return g, nil
}

// A store owns the base reference to its active generation while retired is
// false. Readers pin a sharded reference so the index and value log stay open
// for their entire snapshot until retirement and all active releases finish.
type generation struct {
	dir             string
	index           *disk.File
	values          *valuelog.Log
	pages           *cache.Cache
	read            tree.Reader
	syncValues      func() error
	stageIndex      func(uint64, []byte) (disk.PendingCommit, error)
	_               [128]byte
	shards          [refShardCount]refShard
	remainingShards atomic.Int32
	retired         atomic.Bool
	closed          atomic.Bool
}

type refShard struct {
	count atomic.Int64
	_     [120]byte
}

func (g *generation) retain(shard uint32) (ok bool) {
	var s = &g.shards[shard&refShardMask]
	for {
		var v = s.count.Load()
		if v < 0 {
			return false
		}
		if s.count.CompareAndSwap(v, v+1) {
			return true
		}
	}
}

func (g *generation) release(shard uint32) (err error) {
	if g.shards[shard&refShardMask].count.Add(-1) != refShardSealed {
		return nil
	}

	return g.releaseFinal()
}

func (g *generation) releaseFinal() (err error) {
	if g.remainingShards.Add(-1) == 0 {
		return g.closeFiles()
	}

	return nil
}

func (g *generation) retire() (err error) {
	if !g.retired.CompareAndSwap(false, true) {
		return nil
	}

	for i := range g.shards {
		if g.shards[i].count.Add(refShardSealed) == refShardSealed {
			if g.remainingShards.Add(-1) == 0 {
				return g.closeFiles()
			}
		}
	}

	return nil
}

func (g *generation) closeFiles() (err error) {
	err = errors.Join(g.index.Close(), g.values.Close())
	g.closed.Store(true)
	return err
}

func (g *generation) discard() (err error) {
	return errors.Join(g.retire(), removeGeneration(g.dir))
}

func (g *generation) refCount() (total int64) {
	if !g.retired.Load() {
		total = 1
	}

	for i := range g.shards {
		var c = g.shards[i].count.Load()
		if c < 0 {
			c -= refShardSealed
		}

		total += c
	}

	return total
}

func (g *generation) readPage(offset uint64) (p *disk.Page, err error) {
	if p, ok := g.index.ReadMapped(offset); ok {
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
		pages  []byte
		logged bool
	)

	if root, pages, logged, err = edit.Encode(g.index.NextOffset(), batch.Append); err != nil {
		return 0, err
	}

	if logged {
		if err = batch.Flush(); err != nil {
			return 0, err
		}
	}

	var indexChanged = root != g.index.Metadata().Root
	switch {
	case !logged && !indexChanged:
		return root, nil
	case !logged:
		return g.commitIndexOnly(root, pages)
	case !indexChanged:
		return root, g.syncValueLog()
	}

	var pending disk.PendingCommit
	if pending, err = g.syncDataBarrier(root, pages); err != nil {
		return 0, err
	}

	if err = g.index.PublishCommit(pending); err != nil {
		return 0, err
	}

	return root, nil
}

func (g *generation) commitIndexOnly(root uint64, pages []byte) (out uint64, err error) {
	var pending disk.PendingCommit
	if pending, err = g.stageIndexCommit(root, pages); err != nil {
		return 0, err
	}
	if err = g.index.PublishCommit(pending); err != nil {
		return 0, err
	}

	return root, nil
}

func (g *generation) syncDataBarrier(root uint64, pages []byte) (pending disk.PendingCommit, err error) {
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

	pending, indexErr = g.stageIndexCommit(root, pages)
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

func (g *generation) stageIndexCommit(root uint64, pages []byte) (pending disk.PendingCommit, err error) {
	if g.stageIndex != nil {
		return g.stageIndex(root, pages)
	}

	return g.index.StageCommit(root, pages)
}

func (g *generation) rebuild(it *Iterator) (root uint64, err error) {
	var builder = tree.MakeBuilder(g.index.WritePages)
	for it.Next() {
		if err = g.addRecord(&builder, it.Key(), it.Value()); err != nil {
			return 0, err
		}
	}

	if err = it.Err(); err != nil {
		return 0, err
	}
	var end uint64
	if root, end, err = builder.Finish(); err != nil {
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

func (g *generation) addRecord(builder *tree.Builder, key, value []byte) (err error) {
	if len(value) <= valuelog.InlineLimit {
		return builder.Add(key, value, valuelog.Ref{})
	}

	var ref valuelog.Ref
	if ref, err = g.values.Append(key, value); err != nil {
		return err
	}

	return builder.Add(key, nil, ref)
}

// publish switches CURRENT to this generation. If the final directory sync
// fails after rename, either generation may be selected on recovery.
func (g *generation) publish() (renamed bool, err error) {
	if err = syncDirectory(g.dir); err != nil {
		return false, err
	}

	var parent = filepath.Dir(g.dir)
	if err = syncDirectory(parent); err != nil {
		return false, err
	}

	var path string
	if path, err = createManifest(parent, filepath.Base(g.dir)); err != nil {
		return false, err
	}

	if err = os.Rename(path, filepath.Join(parent, currentFile)); err != nil {
		return false, errors.Join(fmt.Errorf("publish generation manifest: %w", err), removeManifest(path))
	}

	return true, syncDirectory(parent)
}
