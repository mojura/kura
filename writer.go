package kura

import (
	"bytes"
	"slices"
	"sync"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	groupLimit      = 256
	sortBatchMinOps = 8
)

type writeRequest struct {
	mutations []tree.Mutation
	barrier   func() error
	result    chan error
}

// writer orders requests and serializes queue closure with submission.
type writer struct {
	mu       sync.RWMutex
	requests chan writeRequest
	done     chan struct{}
	edit     tree.Editor
	batch    valuelog.Batch
	deltas   deltaLog
	muts     []tree.Mutation
	sorted   []tree.Mutation
	order    []int
}

func (w *writer) start(s *Store) {
	w.requests = make(chan writeRequest, groupLimit)
	w.done = make(chan struct{})
	go w.run(s, w.requests)
}

func (w *writer) submit(req writeRequest) (err error) {
	w.mu.RLock()
	if w.requests == nil {
		w.mu.RUnlock()
		return ErrClosed
	}

	req.result = make(chan error, 1)
	w.requests <- req
	w.mu.RUnlock()
	return <-req.result
}

// stop drains the queue. The caller holds mu exclusively.
func (w *writer) stop() {
	if w.requests == nil {
		return
	}

	close(w.requests)
	w.requests = nil
	<-w.done
	w.deltas.stop()
	w.batch = valuelog.Batch{}
	w.muts = nil
	w.sorted = nil
	w.order = nil
}

func (w *writer) run(s *Store, requests <-chan writeRequest) {
	defer close(w.done)
	var batch [groupLimit]writeRequest
	for req := range requests {
		if req.barrier != nil {
			req.result <- req.barrier()
			continue
		}

		batch[0] = req
		var n, barrier = w.collect(requests, &batch)
		w.commit(s, batch[:n])
		clear(batch[:n])
		if barrier.barrier != nil {
			barrier.result <- barrier.barrier()
		}
	}
}

func (w *writer) collect(requests <-chan writeRequest, batch *[groupLimit]writeRequest) (n int, barrier writeRequest) {
	for n = 1; n < len(batch); n++ {
		select {
		case req, ok := <-requests:
			if !ok || req.barrier != nil {
				return n, req
			}
			batch[n] = req
		default:
			return n, barrier
		}
	}

	return n, barrier
}

func (w *writer) commit(s *Store, batch []writeRequest) {
	var err = s.commit(batch)
	for _, req := range batch {
		req.result <- err
	}
}

func (w *writer) applyBatch(batch []writeRequest) (err error) {
	if len(batch) == 1 {
		return w.applyMutations(batch[0].mutations)
	}

	var total int
	for _, req := range batch {
		total += len(req.mutations)
	}

	if total < sortBatchMinOps {
		for _, req := range batch {
			for _, m := range req.mutations {
				if err = w.edit.Apply(m); err != nil {
					return err
				}
			}
		}

		return nil
	}

	w.muts = slices.Grow(w.muts[:0], total)
	defer func() {
		clear(w.muts)
		w.muts = w.muts[:0]
	}()

	for _, req := range batch {
		w.muts = append(w.muts, req.mutations...)
	}

	return w.applyMutations(w.muts)
}

func (w *writer) applyMutations(muts []tree.Mutation) (err error) {
	if len(muts) < sortBatchMinOps {
		for _, m := range muts {
			if err = w.edit.Apply(m); err != nil {
				return err
			}
		}

		return nil
	}
	if mutationsSorted(muts) {
		return w.edit.ApplySorted(muts)
	}

	w.order = slices.Grow(w.order[:0], len(muts))[:len(muts)]
	for i := range w.order {
		w.order[i] = i
	}

	slices.SortStableFunc(w.order, func(a, b int) int {
		return bytes.Compare(muts[a].Key, muts[b].Key)
	})

	w.sorted = slices.Grow(w.sorted[:0], len(muts))[:len(muts)]
	defer func() {
		clear(w.sorted)
		w.sorted = w.sorted[:0]
	}()

	for i, idx := range w.order {
		w.sorted[i] = muts[idx]
	}

	return w.edit.ApplySorted(w.sorted)
}
