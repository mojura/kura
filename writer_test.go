package kura

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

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

func Test_Writer_CommitAppliesRequestsInOrder(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	if err := s.write([]tree.Mutation{
		{Key: []byte("removed"), Value: []byte("original")},
		{Key: []byte("shared"), Value: []byte("original")},
	}); err != nil {
		t.Fatal(err)
	}

	it, err := s.Scan([]byte("shared"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var (
		key   = frameBucketKey(rootBucketPrefix, []byte("shared"))
		want  = bytes.Repeat([]byte{1}, 512)
		value = bytes.Clone(want)
		batch = []writeRequest{
			{mutations: []tree.Mutation{
				{Key: key, Value: []byte("first update")},
				{Key: frameBucketKey(rootBucketPrefix, []byte("removed")), Value: []byte("first update")},
			}, result: make(chan error, 1)},
			{result: make(chan error, 1)},
			{mutations: []tree.Mutation{
				{Key: key, Remove: true},
				{Key: frameBucketKey(rootBucketPrefix, []byte("removed")), Remove: true},
			}, result: make(chan error, 1)},
			{mutations: []tree.Mutation{{Key: key, Value: value}}, result: make(chan error, 1)},
		}
		before = s.live.Load().generation.index.Metadata().TxID
	)

	// Call the writer commit directly to exercise a fixed group with the queue idle.
	s.writer.commit(s, batch)
	for i, req := range batch {
		if err = <-req.result; err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}

	clear(key)
	clear(value)
	if got := s.live.Load().generation.index.Metadata().TxID; got != before+1 {
		t.Fatalf("group transaction ID = %d, want %d", got, before+1)
	}
	if k, _ := it.Next(); k == nil || string(it.Key()) != "shared" || string(it.Value()) != "original" {
		t.Fatalf("pinned snapshot lost the original entry: %v", it.Err())
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
		t.Fatalf("pinned snapshot did not exhaust cleanly: %v", it.Err())
	}
	var contents = map[string][]byte{"shared": want}
	assertStoreContents(t, s, contents)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	assertStoreContents(t, openTestStore(t, dir), contents)
}

func Test_Writer_CommitRejectsWholeGroup(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var key = []byte("shared")
	if err := s.Put(key, []byte("original")); err != nil {
		t.Fatal(err)
	}

	var (
		before = s.live.Load()
		batch  = []writeRequest{
			{mutations: []tree.Mutation{{Key: key, Value: []byte("staged")}}, result: make(chan error, 1)},
			{mutations: []tree.Mutation{{Key: bytes.Repeat([]byte{'k'}, tree.MaxKeySize+1), Value: []byte("invalid")}}, result: make(chan error, 1)},
		}
	)

	// Submit the invalid mutation directly so the group reaches tree validation.
	s.writer.commit(s, batch)
	var first, second = <-batch[0].result, <-batch[1].result
	if first == nil || first != second || s.live.Load() != before {
		t.Fatalf("failed group published a root or returned different errors: %v, %v", first, second)
	}
	assertStoreContents(t, s, map[string][]byte{"shared": []byte("original")})
	if err := s.Put(key, []byte("next")); err != nil {
		t.Fatal(err)
	}
	assertStoreValue(t, s, key, []byte("next"))
}

func Test_Store_CloseDrainsAcceptedWrites(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var results [32]chan error
	for i := range results {
		results[i] = make(chan error, 1)
		s.writer.requests <- writeRequest{
			mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte{byte(i)}), Value: []byte("pending")}},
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

func Test_Store_BarrierOrdersWrites(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var (
		value  = bytes.Repeat([]byte{1}, 512)
		seenTx uint64
	)

	var requests = []writeRequest{
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("before")), Value: value}}},
		{barrier: func() error {
			seenTx = s.live.Load().generation.index.Metadata().TxID
			return nil
		}},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("after")), Value: value}}},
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
	if seenTx != 1 || current.index.Metadata().TxID != 2 {
		t.Fatalf("barrier saw tx %d, final tx %d, want 1 and 2", seenTx, current.index.Metadata().TxID)
	}
	assertStoreValue(t, s, []byte("before"), value)
	assertStoreValue(t, s, []byte("after"), value)
}

func Test_Writer_CollectImmediate(t *testing.T) {
	var (
		w        writer
		batch    [groupLimit]writeRequest
		requests = make(chan writeRequest, groupLimit)
		single   = []tree.Mutation{{Key: []byte("head")}}
		noop     = func() error { return nil }
	)

	batch[0] = writeRequest{mutations: single}
	requests <- writeRequest{mutations: []tree.Mutation{{Key: []byte("a")}}}
	requests <- writeRequest{mutations: []tree.Mutation{{Key: []byte("b")}}}

	n, barrier := w.collect(requests, &batch)
	if n != 3 || barrier.barrier != nil {
		t.Fatalf("collect queued: n=%d, barrier=%+v, want n=3", n, barrier)
	}

	batch[0] = writeRequest{mutations: single}
	requests <- writeRequest{barrier: noop}
	n, barrier = w.collect(requests, &batch)
	if n != 1 || barrier.barrier == nil {
		t.Fatalf("collect barrier: n=%d, barrier=%+v, want n=1 barrier", n, barrier)
	}

	batch[0] = writeRequest{mutations: single}
	n, barrier = w.collect(requests, &batch)
	if n != 1 || barrier.barrier != nil {
		t.Fatalf("collect empty: n=%d, barrier=%+v, want n=1", n, barrier)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		w.collect(requests, &batch)
	}); allocs != 0 {
		t.Fatalf("collect empty allocated %.0f times, want 0", allocs)
	}

	for range groupLimit {
		requests <- writeRequest{mutations: single}
	}

	batch[0] = writeRequest{mutations: single}
	n, barrier = w.collect(requests, &batch)
	if n != groupLimit || barrier.barrier != nil || len(requests) != 1 {
		t.Fatalf("collect capped: n=%d, barrier=%+v, remaining=%d, want n=%d remaining=1", n, barrier, len(requests), groupLimit)
	}

	<-requests
	close(requests)
	batch[0] = writeRequest{mutations: single}
	n, barrier = w.collect(requests, &batch)
	if n != 1 || barrier.barrier != nil {
		t.Fatalf("collect closed: n=%d, barrier=%+v, want n=1", n, barrier)
	}
}

func Test_Store_SequentialPutNoIdleSleep(t *testing.T) {
	const count = 500
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStoreWithOptions(dir, Options{SyncMode: SyncNone}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var (
		value = []byte("v")
		start = time.Now()
	)

	for i := range count {
		if err = s.Put([]byte(fmt.Sprintf("%03d", i)), value); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}

	elapsed := time.Since(start)
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("%d sequential SyncNone puts took %v, expected < 250ms without idle group-commit sleep", count, elapsed)
	}

	assertStoreValue(t, s, []byte("000"), value)
	assertStoreValue(t, s, []byte(fmt.Sprintf("%03d", count-1)), value)
}

func Test_Store_CloseReleasesBatchBuffer(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	if err := s.Put([]byte("k"), bytes.Repeat([]byte("v"), 512)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !reflect.ValueOf(s.writer.batch).IsZero() {
		t.Fatal("writer batch was not cleared on close")
	}
}

func Test_Writer_SortedBatchPreservesDuplicateOrder(t *testing.T) {
	var (
		dir  = t.TempDir()
		s    = openTestStore(t, dir)
		ext1 = bytes.Repeat([]byte("a"), 256)
		ext2 = bytes.Repeat([]byte("b"), 256)
	)

	if err := s.write([]tree.Mutation{
		{Key: []byte("k-del-put"), Value: []byte("initial")},
		{Key: []byte("k-put-del"), Value: []byte("initial")},
		{Key: []byte("k-keep"), Value: []byte("stay")},
	}); err != nil {
		t.Fatal(err)
	}

	// Single unsorted batch (>= sortBatchMinOps) with Put+Put, Put+Delete, Delete+Put.
	var single = []tree.Mutation{
		{Key: []byte("z-tail"), Value: []byte("z")},
		{Key: []byte("k-put-put"), Value: []byte("v1")},
		{Key: []byte("m-mid"), Value: ext1},
		{Key: []byte("k-put-del"), Value: []byte("updated")},
		{Key: []byte("k-del-put"), Remove: true},
		{Key: []byte("b-early"), Value: []byte("b")},
		{Key: []byte("k-put-put"), Value: ext2},
		{Key: []byte("k-put-del"), Remove: true},
		{Key: []byte("k-del-put"), Value: []byte("reborn")},
		{Key: []byte("a-first"), Value: []byte("a")},
		{Key: []byte("k-toggle"), Value: []byte("t1")},
		{Key: []byte("k-toggle"), Remove: true},
		{Key: []byte("k-toggle"), Value: []byte("t2")},
	}
	if err := s.write(single); err != nil {
		t.Fatal(err)
	}

	var want = map[string][]byte{
		"a-first":   []byte("a"),
		"b-early":   []byte("b"),
		"k-del-put": []byte("reborn"),
		"k-keep":    []byte("stay"),
		"k-put-put": ext2,
		"k-toggle":  []byte("t2"),
		"m-mid":     ext1,
		"z-tail":    []byte("z"),
	}
	assertStoreContents(t, s, want)

	// Multi-request unsorted group (>= sortBatchMinOps) exercising duplicate keys across requests.
	var group = []writeRequest{
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("z-tail")), Value: []byte("z2")}}, result: make(chan error, 1)},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("k-put-put")), Value: []byte("inline-final")}}, result: make(chan error, 1)},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("m-mid")), Remove: true}}, result: make(chan error, 1)},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("c-new")), Value: []byte("c1")}}, result: make(chan error, 1)},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("k-toggle")), Remove: true}}, result: make(chan error, 1)},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("c-new")), Value: []byte("c2")}}, result: make(chan error, 1)},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("a-first")), Remove: true}}, result: make(chan error, 1)},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("a-first")), Value: []byte("a2")}}, result: make(chan error, 1)},
		{mutations: []tree.Mutation{{Key: frameBucketKey(rootBucketPrefix, []byte("k-put-del")), Value: []byte("resurrected")}}, result: make(chan error, 1)},
	}
	s.writer.commit(s, group)
	for i, req := range group {
		if err := <-req.result; err != nil {
			t.Fatalf("group request %d: %v", i, err)
		}
	}

	want = map[string][]byte{
		"a-first":   []byte("a2"),
		"b-early":   []byte("b"),
		"c-new":     []byte("c2"),
		"k-del-put": []byte("reborn"),
		"k-keep":    []byte("stay"),
		"k-put-del": []byte("resurrected"),
		"k-put-put": []byte("inline-final"),
		"z-tail":    []byte("z2"),
	}
	assertStoreContents(t, s, want)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	assertStoreContents(t, openTestStore(t, dir), want)
}
