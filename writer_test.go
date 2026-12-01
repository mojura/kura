package kura

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mojura/kura/internal/tree"
)

func Test_Store_GroupCommit(t *testing.T) {
	const count = 128
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var (
		value = bytes.Repeat([]byte{1}, 512)
		start = make(chan struct{})
		wg    sync.WaitGroup
	)

	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := s.Put([]byte(fmt.Sprintf("%03d", i)), value); err != nil {
				t.Errorf("put %d: %v", i, err)
			}
		}()
	}

	close(start)
	wg.Wait()
	if txID := s.live.Load().generation.index.Metadata().TxID; txID == 0 || txID >= count {
		t.Fatalf("transaction ID %d, want between 1 and %d", txID, count-1)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	for i := 0; i < count; i++ {
		assertStoreValue(t, s, []byte(fmt.Sprintf("%03d", i)), value)
	}
}

func Test_Store_CloseDrainsAcceptedWrites(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var results [32]chan error
	for i := range results {
		results[i] = make(chan error, 1)
		s.writer.requests <- writeRequest{
			mutations: []tree.Mutation{{Key: []byte{byte(i)}, Value: []byte("pending")}},
			result:    results[i],
		}
	}

	var closed = make(chan error, 1)
	go func() { closed <- s.Close() }()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.writer.done:
	default:
		t.Fatal("writer is still running after close")
	}

	for i, result := range results {
		if err := <-result; err != nil {
			t.Fatalf("accepted write %d: %v", i, err)
		}
	}

	if err := s.Put(nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("put after close: %v", err)
	}
	if err := s.Compact(); !errors.Is(err, ErrClosed) {
		t.Fatalf("compact after close: %v", err)
	}

	s = openTestStore(t, dir)
	for i := range results {
		assertStoreValue(t, s, []byte{byte(i)}, []byte("pending"))
	}
}

func Test_Store_CompactOrdersWrites(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var old = s.live.Load().generation
	var value = bytes.Repeat([]byte{1}, 512)
	var requests = []writeRequest{
		{mutations: []tree.Mutation{{Key: []byte("before"), Value: value}}},
		{compact: true},
		{mutations: []tree.Mutation{{Key: []byte("after"), Value: value}}},
	}

	for i := range requests {
		requests[i].result = make(chan error, 1)
		s.writer.requests <- requests[i]
	}

	for _, req := range requests {
		if err := <-req.result; err != nil {
			t.Fatal(err)
		}
	}

	var current = s.live.Load().generation
	if old == current || old.index.Metadata().TxID != 1 || current.index.Metadata().TxID != 3 {
		t.Fatalf("old transaction ID %d, new transaction ID %d", old.index.Metadata().TxID, current.index.Metadata().TxID)
	}
	assertStoreValue(t, s, []byte("before"), value)
	assertStoreValue(t, s, []byte("after"), value)
}
