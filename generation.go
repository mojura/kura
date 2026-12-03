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
	g.refs.Store(1)
	return g, nil
}

// A store owns one reference to its active generation. Each reader pins the
// generation so the index and value log stay open for its entire snapshot.
type generation struct {
	dir        string
	index      *disk.File
	values     *valuelog.Log
	pages      *cache.Cache
	read       tree.Reader
	refs       atomic.Int64
	syncValues func() error
	stageIndex func(uint64, []byte) (disk.PendingCommit, error)
}

func (g *generation) retain() (ok bool) {
	for refs := g.refs.Load(); refs > 0; refs = g.refs.Load() {
		if g.refs.CompareAndSwap(refs, refs+1) {
			return true
		}
	}

	return false
}

func (g *generation) release() (err error) {
	if g.refs.Add(-1) != 0 {
		return nil
	}

	return errors.Join(g.index.Close(), g.values.Close())
}

func (g *generation) discard() (err error) {
	return errors.Join(g.release(), removeGeneration(g.dir))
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

func (g *generation) readEntry(entry tree.Entry, verifyChecksum bool) (key, value []byte, err error) {
	if entry.Ref.Length != 0 {
		return g.values.ReadEntry(entry.Key, entry.Ref, verifyChecksum)
	}

	var (
		klen = len(entry.Key)
		vlen = len(entry.Value)
	)

	if klen == 0 && vlen == 0 {
		return []byte{}, []byte{}, nil
	}

	var buf = make([]byte, klen+vlen)
	copy(buf, entry.Key)
	copy(buf[klen:], entry.Value)
	switch {
	case klen == 0:
		return []byte{}, buf, nil
	case vlen == 0:
		return buf, []byte{}, nil
	default:
		return buf[:klen:klen], buf[klen : klen+vlen : klen+vlen], nil
	}
}

func (g *generation) commit(edit *tree.Editor) (root uint64, err error) {
	var (
		pages  []byte
		logged bool
	)

	var batch = valuelog.MakeBatch(g.values)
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
