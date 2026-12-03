package kura

import (
	"sync"
	"time"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	groupWindow = time.Millisecond
	groupLimit  = 256
	groupMinOps = 64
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
	edit     tree.Editor
	batch    valuelog.Batch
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
	w.batch = valuelog.Batch{}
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
	var (
		ops  = len(batch[0].mutations)
		done bool
	)

	for n = 1; n < len(batch) && !done; {
		select {
		case req, ok := <-requests:
			if !ok || req.compact {
				return n, req
			}
			batch[n] = req
			n++
			ops += len(req.mutations)
		default:
			done = true
		}
	}

	if n == len(batch) || ops >= groupMinOps {
		return n, barrier
	}

	timer := time.NewTimer(groupWindow)
	defer timer.Stop()
	for ; n < len(batch) && ops < groupMinOps; n++ {
		select {
		case <-timer.C:
			return n, barrier
		case req, ok := <-requests:
			if !ok || req.compact {
				return n, req
			}
			batch[n] = req
			ops += len(req.mutations)
		}
	}

	return n, barrier
}

func (w *writer) commit(s *Store, batch []writeRequest) {
	err := s.commit(batch)
	for _, req := range batch {
		req.result <- err
	}
}
