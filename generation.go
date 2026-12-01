package kura

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
)

const (
	generationPrefix = "gen-"
	currentFile      = "CURRENT"
	indexFile        = "index"
	valueFile        = "values.log"
	cachePages       = 4096
)

func newGeneration(dir string, create bool) (g *generation, err error) {
	d, err := newDisk(filepath.Join(dir, indexFile), create)
	if err != nil {
		return nil, err
	}

	v, err := newValueLog(filepath.Join(dir, valueFile), create)
	if err != nil {
		return nil, errors.Join(err, d.close())
	}

	g = &generation{dir: dir, index: d, values: v, pages: newPageCache(d, cachePages)}
	g.refs.Store(1)
	return g, nil
}

// A store owns one reference to its active generation. Each reader pins the
// generation so the index and value log stay open for its entire snapshot.
type generation struct {
	dir    string
	index  *disk
	values *valueLog
	pages  *pageCache
	refs   atomic.Int64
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

	return errors.Join(g.index.close(), g.values.close())
}

func (g *generation) readNode(offset uint64) (n node, err error) {
	p, err := g.pages.read(offset)
	if err != nil {
		return n, err
	}

	n, err = makeNode(p)
	if err != nil {
		return n, fmt.Errorf("decode tree page at offset %d: %w", offset, err)
	}

	return n, nil
}

func (g *generation) readValue(c cell) (value []byte, err error) {
	if c.ref.length == 0 {
		return bytes.Clone(c.value), nil
	}

	return g.values.read(c.key, c.ref)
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

	f, err := os.CreateTemp(parent, ".current-")
	if err != nil {
		return false, fmt.Errorf("create generation manifest in %q: %w", parent, err)
	}
	defer func() {
		if !renamed {
			if removeErr := os.Remove(f.Name()); removeErr != nil {
				err = errors.Join(err, fmt.Errorf("remove temporary generation manifest: %w", removeErr))
			}
		}
	}()

	if _, err = f.WriteString(filepath.Base(g.dir) + "\n"); err != nil {
		err = fmt.Errorf("write generation manifest: %w", err)
	} else if err = f.Sync(); err != nil {
		err = fmt.Errorf("sync generation manifest: %w", err)
	}

	if closeErr := f.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close generation manifest: %w", closeErr))
	}
	if err != nil {
		return false, err
	}

	if err = os.Rename(f.Name(), filepath.Join(parent, currentFile)); err != nil {
		return false, fmt.Errorf("publish generation manifest: %w", err)
	}

	return true, syncDirectory(parent)
}
