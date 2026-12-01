package kura

import (
	"sync"
	"time"

	"github.com/mojura/kura/internal/tree"
)

const (
	groupWindow = time.Millisecond
	groupLimit  = 256
)

type writeRequest struct {
	mutations []tree.Mutation
	compact   bool
	result    chan error
}

// writer orders requests and serializes queue closure with submission.
type writer struct {
	mu       sync.RWMutex
	requests chan writeRequest
	done     chan struct{}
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
}

func (w *writer) run(s *Store, requests <-chan writeRequest) {
	defer close(w.done)
	var batch [groupLimit]writeRequest
	for req := range requests {
		if req.compact {
			req.result <- s.compact()
			continue
		}

		batch[0] = req
		n, barrier := w.collect(requests, &batch)
		w.commit(s, batch[:n])
		clear(batch[:n])
		if barrier.compact {
			barrier.result <- s.compact()
		}
	}
}

func (w *writer) collect(requests <-chan writeRequest, batch *[groupLimit]writeRequest) (n int, barrier writeRequest) {
	timer := time.NewTimer(groupWindow)
	defer timer.Stop()
	for n = 1; n < len(batch); n++ {
		select {
		case <-timer.C:
			return n, barrier
		case req, ok := <-requests:
			if !ok || req.compact {
				return n, req
			}
			batch[n] = req
		}
	}

	return n, barrier
}

func (w *writer) commit(s *Store, batch []writeRequest) {
	var mutations = batch[0].mutations
	if len(batch) > 1 {
		var count int
		for _, req := range batch {
			count += len(req.mutations)
		}

		mutations = make([]tree.Mutation, 0, count)
		for _, req := range batch {
			mutations = append(mutations, req.mutations...)
		}
	}

	err := s.commit(mutations)
	for _, req := range batch {
		req.result <- err
	}
}
