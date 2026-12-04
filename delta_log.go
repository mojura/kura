package kura

import (
	"bytes"
	"slices"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	maxRetainedDeltaBytes   = 4 << 20
	maxRetainedDeltaEntries = 16 << 10
)

type deltaEntry struct {
	keyOff int
	keyLen int
	valOff int
	valLen int
	ref    valuelog.Ref
	hasRef bool
	remove bool
}

// deltaLog captures committed mutations on the writer goroutine while a
// non-blocking compaction rebuilds a detached generation.
type deltaLog struct {
	active  bool
	entries []deltaEntry
	buf     []byte
	muts    []tree.Mutation
	order   []int
}

func (d *deltaLog) start() {
	d.active = true
	d.entries = d.entries[:0]
	d.buf = d.buf[:0]
	clear(d.muts)
	d.muts = d.muts[:0]
	d.order = d.order[:0]
}

func (d *deltaLog) stop() {
	d.active = false
	d.entries = d.entries[:0]
	clear(d.muts)
	d.muts = d.muts[:0]
	d.order = d.order[:0]
	switch {
	case cap(d.buf) > maxRetainedDeltaBytes ||
		cap(d.entries) > maxRetainedDeltaEntries ||
		cap(d.muts) > maxRetainedDeltaEntries ||
		cap(d.order) > maxRetainedDeltaEntries:
		d.buf = nil
		d.entries = nil
		d.muts = nil
		d.order = nil
	default:
		d.buf = d.buf[:0]
	}
}

func (d *deltaLog) len() (count int) {
	return len(d.entries)
}

func (d *deltaLog) recordBatch(batch []writeRequest) {
	for _, req := range batch {
		for _, m := range req.mutations {
			var (
				keyOff = len(d.buf)
				keyLen = len(m.Key)
				valOff int
				valLen int
			)

			d.buf = append(d.buf, m.Key...)
			if !m.Remove && !m.HasRef {
				valOff = len(d.buf)
				valLen = len(m.Value)
				d.buf = append(d.buf, m.Value...)
			}
			d.entries = append(d.entries, deltaEntry{
				keyOff: keyOff,
				keyLen: keyLen,
				valOff: valOff,
				valLen: valLen,
				ref:    m.Ref,
				hasRef: m.HasRef,
				remove: m.Remove,
			})
		}
	}
}

// coalesced returns the recorded mutations sorted by key with duplicate keys
// collapsed to their final chronological mutation.
func (d *deltaLog) coalesced() (muts []tree.Mutation) {
	var n = len(d.entries)
	if n == 0 {
		return nil
	}

	d.muts = slices.Grow(d.muts[:0], n)[:0]
	if n == 1 {
		d.muts = append(d.muts, d.mutation(0))
		return d.muts
	}

	d.order = slices.Grow(d.order[:0], n)[:n]
	for i := range d.order {
		d.order[i] = i
	}

	slices.SortStableFunc(d.order, func(a, b int) int {
		return bytes.Compare(d.key(a), d.key(b))
	})

	for i, idx := range d.order {
		if i+1 < n && bytes.Equal(d.key(idx), d.key(d.order[i+1])) {
			continue
		}
		d.muts = append(d.muts, d.mutation(idx))
	}

	return d.muts
}

func (d *deltaLog) key(idx int) (key []byte) {
	var e = d.entries[idx]
	return d.buf[e.keyOff : e.keyOff+e.keyLen : e.keyOff+e.keyLen]
}

func (d *deltaLog) mutation(idx int) (m tree.Mutation) {
	var e = d.entries[idx]
	m.Key = d.buf[e.keyOff : e.keyOff+e.keyLen : e.keyOff+e.keyLen]
	m.Remove = e.remove
	m.HasRef = e.hasRef
	m.Ref = e.ref
	if !e.remove && !e.hasRef {
		m.Value = d.buf[e.valOff : e.valOff+e.valLen : e.valOff+e.valLen]
	}

	return m
}
