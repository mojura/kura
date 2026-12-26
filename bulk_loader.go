package kura

import (
	"bufio"
	"bytes"
	"container/heap"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	bulkSortDirName = "bulk-sort"
	bulkMergeFanIn  = 64
)

func newBulkLoader(dst *generation, sortBufferBytes int64, closing *atomic.Bool) (out *BulkLoader) {
	var b BulkLoader
	b.dst = dst
	b.valBatch = valuelog.MakeBatch(dst.values)
	b.sortBufferBytes = sortBufferBytes
	b.closing = closing
	return &b
}

// BulkLoader stages key/value writes for Store.BulkReplace and
// Store.BulkReplaceWithOptions. A BulkLoader is not safe for concurrent use
// and must not be used after the BulkReplace callback returns.
type BulkLoader struct {
	dst             *generation
	valBatch        valuelog.Batch
	closing         *atomic.Bool
	sortBufferBytes int64
	bufBytes        int64
	nextSeq         uint64
	deadValueBytes  uint64
	records         []bulkRecord
	slab            []byte
	sortDir         string
	runPaths        []string
	nextRunID       int
	closed          bool
}

// Bucket returns a BulkBucket scoped to the provided path segments.
func (b *BulkLoader) Bucket(name ...string) (bkt *BulkBucket) {
	return newBulkBucket(b, nil, name...)
}

// Put stages a value write under key in the root keyspace for bulk replacement.
// Empty keys and values are supported. Keys exceeding the maximum framed size
// return ErrKeyTooLarge; values exceeding the supported log record size return
// ErrValueTooLarge. Calling Put after BulkReplace returns yields ErrClosed.
func (b *BulkLoader) Put(key, value []byte) (err error) {
	if b == nil || b.closed {
		return ErrClosed
	}

	return b.putPrefixed(rootBucketPrefix, key, value)
}

func (b *BulkLoader) putPrefixed(prefix, key, value []byte) (err error) {
	if b.closed {
		return ErrClosed
	}

	if err = validatePutSizes(len(prefix)+len(key), len(value)); err != nil {
		return err
	}

	var keyStart = len(b.slab)
	b.slab = append(b.slab, prefix...)
	b.slab = append(b.slab, key...)
	var framedKey = b.slab[keyStart:len(b.slab):len(b.slab)]

	b.nextSeq++
	var rec = bulkRecord{
		key: framedKey,
		seq: b.nextSeq,
	}

	switch len(value) <= valuelog.InlineLimit {
	case true:
		if len(value) > 0 {
			var valStart = len(b.slab)
			b.slab = append(b.slab, value...)
			rec.value = b.slab[valStart:len(b.slab):len(b.slab)]
		}

	default:
		if rec.ref, err = b.valBatch.Append(framedKey, value); err != nil {
			return mapStreamWriteErr(err)
		}
	}

	b.records = append(b.records, rec)
	b.bufBytes += int64(len(framedKey)) + int64(len(rec.value)) + bulkRecordOverhead
	if b.bufBytes >= b.sortBufferBytes {
		return b.spill()
	}

	return nil
}

func (b *BulkLoader) ensureSortDir() (err error) {
	if b.sortDir != "" {
		return nil
	}

	var dir = filepath.Join(b.dst.dir, bulkSortDirName)
	if err = os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("create bulk sort directory %q: %w", dir, err)
	}

	b.sortDir = dir
	return nil
}

func (b *BulkLoader) nextRunPath() (path string) {
	b.nextRunID++
	return filepath.Join(b.sortDir, fmt.Sprintf("run-%06d.tmp", b.nextRunID))
}

func (b *BulkLoader) spill() (err error) {
	if len(b.records) == 0 {
		return nil
	}

	if err = b.ensureSortDir(); err != nil {
		return err
	}

	slices.SortFunc(b.records, compareBulkRecords)

	var (
		path = b.nextRunPath()
		f    *os.File
	)

	if f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err != nil {
		return fmt.Errorf("create bulk sort run %q: %w", path, err)
	}

	var (
		w      = bufio.NewWriterSize(f, bulkRunWriteBufferBytes)
		hdrBuf [23]byte
		ok     bool
	)

	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()

	for i := range b.records {
		var rec = b.records[i]
		if i+1 < len(b.records) && bytes.Equal(rec.key, b.records[i+1].key) {
			b.deadValueBytes += rec.valueLogBytes()
			continue
		}

		if err = writeBulkRecord(w, &hdrBuf, rec); err != nil {
			return fmt.Errorf("write bulk sort run %q: %w", path, err)
		}
	}

	if err = w.Flush(); err != nil {
		return fmt.Errorf("flush bulk sort run %q: %w", path, err)
	}

	if err = f.Close(); err != nil {
		return fmt.Errorf("close bulk sort run %q: %w", path, err)
	}

	ok = true
	b.runPaths = append(b.runPaths, path)
	clear(b.records)
	b.records = b.records[:0]
	b.slab = b.slab[:0]
	b.bufBytes = 0
	return nil
}

func (b *BulkLoader) finish() (root uint64, err error) {
	var builder = tree.MakeBuilder(b.dst.index.WritePages)
	switch len(b.runPaths) == 0 {
	case true:
		if err = b.buildDirect(&builder); err != nil {
			return 0, err
		}

	default:
		if err = b.buildMerged(&builder); err != nil {
			return 0, err
		}
	}

	if b.closing != nil && b.closing.Load() {
		return 0, ErrClosed
	}

	var end uint64
	if root, end, err = builder.Finish(); err != nil {
		return 0, err
	}

	if err = b.valBatch.Flush(); err != nil {
		return 0, err
	}

	if err = b.dst.values.Sync(); err != nil {
		return 0, err
	}

	if err = b.dst.index.CommitBuiltWithGarbage(root, end, b.deadValueBytes); err != nil {
		return 0, err
	}

	if b.deadValueBytes > 0 {
		b.dst.deadValueBytes.Add(b.deadValueBytes)
	}

	if err = b.removeSortDir(); err != nil {
		return 0, err
	}

	return root, nil
}

func (b *BulkLoader) buildDirect(builder *tree.Builder) (err error) {
	if len(b.records) == 0 {
		return nil
	}

	slices.SortFunc(b.records, compareBulkRecords)

	var count int
	for i := range b.records {
		var rec = b.records[i]
		if i+1 < len(b.records) && bytes.Equal(rec.key, b.records[i+1].key) {
			b.deadValueBytes += rec.valueLogBytes()
			continue
		}

		count++
		if b.closing != nil && count&255 == 0 && b.closing.Load() {
			return ErrClosed
		}

		if err = builder.Add(rec.key, rec.value, rec.ref); err != nil {
			return err
		}
	}

	return nil
}

func (b *BulkLoader) buildMerged(builder *tree.Builder) (err error) {
	for len(b.runPaths) > bulkMergeFanIn {
		var batch = b.runPaths[:bulkMergeFanIn]
		var mergedPath string
		if mergedPath, err = b.mergeRunsToFile(batch); err != nil {
			return err
		}

		b.runPaths = append(b.runPaths[bulkMergeFanIn:], mergedPath)
	}

	var (
		readers = make([]*bulkRunReader, 0, len(b.runPaths))
		sources = make([]*bulkMergeSource, 0, len(b.runPaths)+1)
	)

	defer func() {
		for _, r := range readers {
			err = errors.Join(err, r.close())
		}
	}()

	for _, path := range b.runPaths {
		var r *bulkRunReader
		if r, err = newBulkRunReader(path); err != nil {
			return err
		}

		readers = append(readers, r)
		sources = append(sources, &bulkMergeSource{reader: r})
	}

	if len(b.records) > 0 {
		slices.SortFunc(b.records, compareBulkRecords)
		sources = append(sources, &bulkMergeSource{mem: b.records})
	}

	var count int
	return b.mergeSources(sources, func(rec bulkRecord) error {
		count++
		if b.closing != nil && count&255 == 0 && b.closing.Load() {
			return ErrClosed
		}

		return builder.Add(rec.key, rec.value, rec.ref)
	})
}

func (b *BulkLoader) mergeRunsToFile(paths []string) (outPath string, err error) {
	var (
		readers = make([]*bulkRunReader, 0, len(paths))
		sources = make([]*bulkMergeSource, 0, len(paths))
	)

	defer func() {
		for _, r := range readers {
			err = errors.Join(err, r.close())
		}
	}()

	for _, path := range paths {
		var r *bulkRunReader
		if r, err = newBulkRunReader(path); err != nil {
			return "", err
		}

		readers = append(readers, r)
		sources = append(sources, &bulkMergeSource{reader: r})
	}

	outPath = b.nextRunPath()
	var f *os.File
	if f, err = os.OpenFile(outPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err != nil {
		return "", fmt.Errorf("create merged bulk sort run %q: %w", outPath, err)
	}

	var (
		w      = bufio.NewWriterSize(f, bulkRunWriteBufferBytes)
		hdrBuf [23]byte
		ok     bool
	)

	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(outPath)
		}
	}()

	var count int
	if err = b.mergeSources(sources, func(rec bulkRecord) error {
		count++
		if b.closing != nil && count&255 == 0 && b.closing.Load() {
			return ErrClosed
		}

		return writeBulkRecord(w, &hdrBuf, rec)
	}); err != nil {
		if errors.Is(err, ErrClosed) {
			return "", ErrClosed
		}

		return "", fmt.Errorf("write merged bulk sort run %q: %w", outPath, err)
	}

	if err = w.Flush(); err != nil {
		return "", fmt.Errorf("flush merged bulk sort run %q: %w", outPath, err)
	}

	if err = f.Close(); err != nil {
		return "", fmt.Errorf("close merged bulk sort run %q: %w", outPath, err)
	}

	ok = true
	for _, r := range readers {
		if closeErr := r.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}

	readers = nil
	if err != nil {
		return "", err
	}

	for _, path := range paths {
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return "", fmt.Errorf("remove merged bulk sort run %q: %w", path, removeErr)
		}
	}

	return outPath, nil
}

func (b *BulkLoader) mergeSources(sources []*bulkMergeSource, emit func(bulkRecord) error) (err error) {
	var h = make(bulkMergeHeap, 0, len(sources))
	for _, src := range sources {
		var ok bool
		if ok, err = src.advance(); err != nil {
			return err
		}

		if ok {
			h = append(h, src)
		}
	}

	if len(h) == 0 {
		return nil
	}

	heap.Init(&h)

	var (
		hasPending bool
		pending    bulkRecord
	)

	for len(h) > 0 {
		var (
			src = h[0]
			rec = src.cur
			ok  bool
		)

		if ok, err = src.advance(); err != nil {
			return err
		}

		switch ok {
		case true:
			heap.Fix(&h, 0)
		default:
			heap.Pop(&h)
		}

		switch {
		case !hasPending:
			pending = rec
			hasPending = true

		case bytes.Equal(pending.key, rec.key):
			b.deadValueBytes += pending.valueLogBytes()
			pending = rec

		default:
			if err = emit(pending); err != nil {
				return err
			}

			pending = rec
		}
	}

	if hasPending {
		if err = emit(pending); err != nil {
			return err
		}
	}

	return nil
}

func (b *BulkLoader) removeSortDir() (err error) {
	if b.sortDir == "" {
		return nil
	}

	var dir = b.sortDir
	b.sortDir = ""
	b.runPaths = nil
	if err = os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove bulk sort directory %q: %w", dir, err)
	}

	return nil
}

func (b *BulkLoader) close() (err error) {
	b.closed = true
	clear(b.records)
	b.records = nil
	b.slab = nil
	b.valBatch.Reset(nil)
	return b.removeSortDir()
}
