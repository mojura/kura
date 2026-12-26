package kura

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func waitForCompactions(t *testing.T, s *Store, want uint64, timeout time.Duration) {
	t.Helper()
	var deadline = time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.Stats().Compactions >= want {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	var st = s.Stats()
	t.Fatalf("timed out waiting for %d compactions: got Compactions=%d IndexBytes=%d FreeIndexBytes=%d ValueLogBytes=%d",
		want, st.Compactions, st.IndexBytes, st.FreeIndexBytes, st.ValueLogBytes)
}

func Test_Store_AutoCompact_ValueLogAndIndexShrink(t *testing.T) {
	var dir = t.TempDir()
	var s, err = NewStoreWithOptions(dir, Options{
		SyncMode:             SyncNone,
		AutoCompactMinBytes:  128 << 10,
		AutoCompactDeadRatio: 0.5,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var (
		want  = make(map[string][]byte)
		count = 200
	)

	// A compaction during setup would satisfy the wait before the final peak.
	s.compactMu.Lock()
	unlock := sync.OnceFunc(s.compactMu.Unlock)
	defer unlock()

	// Populate keys with non-inline values (~1 KiB each -> ~200 KiB).
	for i := range count {
		var key = []byte(fmt.Sprintf("k-%04d", i))
		var val = bytes.Repeat([]byte{byte(i)}, 1024)
		if err = s.Put(key, val); err != nil {
			t.Fatal(err)
		}

		want[string(key)] = val
	}

	// Overwrite and delete keys across multiple transactions to create dead value-log and index bloat.
	var peakBytes int64
	for round := range 4 {
		for i := range count {
			var key = []byte(fmt.Sprintf("k-%04d", i))
			if round == 3 && i%2 == 0 {
				if err = s.Delete(key); err != nil {
					t.Fatal(err)
				}

				delete(want, string(key))
				continue
			}

			var val = bytes.Repeat([]byte{byte(i + round + 1)}, 1024)
			if err = s.Put(key, val); err != nil {
				t.Fatal(err)
			}

			want[string(key)] = val
			var st = s.Stats()
			if total := st.IndexBytes + st.ValueLogBytes; total > peakBytes {
				peakBytes = total
			}
		}
	}

	unlock()
	waitForCompactions(t, s, 1, 5*time.Second)

	var after = s.Stats()
	if after.IndexBytes+after.ValueLogBytes >= peakBytes {
		t.Fatalf("store did not shrink after auto-compaction: after=%d (index=%d log=%d), peak=%d",
			after.IndexBytes+after.ValueLogBytes, after.IndexBytes, after.ValueLogBytes, peakBytes)
	}

	assertStoreContents(t, s, want)

	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen and verify full data integrity.
	if s, err = NewStoreWithOptions(dir, Options{SyncMode: SyncNone, DisableAutoCompact: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	assertStoreContents(t, s, want)
}

func Test_Store_AutoCompact_InlineIndexBloat(t *testing.T) {
	var dir = t.TempDir()
	var s, err = NewStoreWithOptions(dir, Options{
		SyncMode:             SyncNone,
		AutoCompactMinBytes:  128 << 10,
		AutoCompactDeadRatio: 0.4,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var want = make(map[string][]byte)
	var batch = NewBatch()
	for i := range 2000 {
		var key = []byte(fmt.Sprintf("inline-%06d", i))
		var val = []byte("small-inline-value")
		batch.Put(key, val)
		want[string(key)] = val
	}

	if err = s.Apply(batch); err != nil {
		t.Fatal(err)
	}

	// Delete most keys in separate batches so index free pages cross the threshold.
	for chunk := range 18 {
		var del = NewBatch()
		for i := chunk * 100; i < (chunk+1)*100; i++ {
			var key = []byte(fmt.Sprintf("inline-%06d", i))
			del.Delete(key)
			delete(want, string(key))
		}

		if err = s.Apply(del); err != nil {
			t.Fatal(err)
		}
	}

	// One more commit ensures drained epochs are reclaimed into FreePageCount.
	if err = s.Put([]byte("trigger"), []byte("ok")); err != nil {
		t.Fatal(err)
	}

	want["trigger"] = []byte("ok")

	waitForCompactions(t, s, 1, 5*time.Second)
	assertStoreContents(t, s, want)
}

func Test_Store_AutoCompact_Disabled(t *testing.T) {
	var dir = t.TempDir()
	var s, err = NewStoreWithOptions(dir, Options{
		SyncMode:             SyncNone,
		DisableAutoCompact:   true,
		AutoCompactMinBytes:  64 << 10,
		AutoCompactDeadRatio: 0.25,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var val = bytes.Repeat([]byte("x"), 1024)
	for round := range 4 {
		for i := range 150 {
			var key = []byte(fmt.Sprintf("k-%04d", i))
			if err = s.Put(key, val); err != nil {
				t.Fatalf("round %d put: %v", round, err)
			}
		}
	}

	time.Sleep(100 * time.Millisecond)
	if got := s.Stats().Compactions; got != 0 {
		t.Fatalf("Compactions with DisableAutoCompact = %d, want 0", got)
	}
}

func Test_Store_AutoCompact_ConcurrentReadWriteClose(t *testing.T) {
	var dir = t.TempDir()
	var s, err = NewStoreWithOptions(dir, Options{
		SyncMode:             SyncNone,
		AutoCompactMinBytes:  64 << 10,
		AutoCompactDeadRatio: 0.4,
	})
	if err != nil {
		t.Fatal(err)
	}

	var (
		stop atomic.Bool
		wg   sync.WaitGroup
		errs = make(chan error, 16)
	)

	reportErr := func(err error) {
		if err == nil || errors.Is(err, ErrClosed) || errors.Is(err, ErrNotFound) {
			return
		}

		select {
		case errs <- err:
		default:
		}
	}

	// Writers churning keys and buckets to trigger multiple auto-compactions.
	for w := range 3 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var payload = bytes.Repeat([]byte{byte('a' + id)}, 512)
			for i := 0; !stop.Load(); i++ {
				var bName = fmt.Sprintf("b-%02d", i%16)
				var key = []byte(fmt.Sprintf("k-%03d", i%64))
				switch i % 3 {
				case 0:
					reportErr(s.Bucket(bName).Put(key, payload))
				case 1:
					reportErr(s.Update(func(tx *Tx) error {
						return tx.Bucket(bName).Put(key, payload)
					}))
				default:
					reportErr(s.Bucket(bName).Delete(key))
				}
			}
		}(w)
	}

	// Concurrent readers scanning entries and child buckets.
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				reportErr(s.View(func(tx *Tx) error {
					var c, cErr = tx.BucketCursor()
					if cErr != nil {
						return cErr
					}
					defer func() { _ = c.Close() }()

					for k, _ := c.First(); k != nil; k, _ = c.Next() {
					}

					return c.Err()
				}))
			}
		}()
	}

	waitForCompactions(t, s, 2, 10*time.Second)

	// Close concurrently while readers and writers are still active.
	stop.Store(true)
	var closeWG sync.WaitGroup
	for range 2 {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			if closeErr := s.Close(); closeErr != nil {
				reportErr(closeErr)
			}
		}()
	}

	closeWG.Wait()
	wg.Wait()
	close(errs)

	for runErr := range errs {
		t.Fatalf("unexpected concurrent error: %v", runErr)
	}
}

func Test_Store_AutoCompact_OptionsAndEdgeCases(t *testing.T) {
	// AutoCompactDeadRatio > 1 is clamped to 1.
	var dir = t.TempDir()
	var s, err = NewStoreWithOptions(dir, Options{
		SyncMode:             SyncNone,
		AutoCompactMinBytes:  64 << 10,
		AutoCompactDeadRatio: 2.5,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if s.autoCompactDeadRatio != 1 {
		t.Fatalf("autoCompactDeadRatio = %v, want 1", s.autoCompactDeadRatio)
	}
	if s.shouldAutoCompact(nil) {
		t.Fatal("shouldAutoCompact(nil) = true, want false")
	}

	// Store with DisableAutoCompact returns false from shouldAutoCompact even for live generation.
	var disabledDir = t.TempDir()
	var disabledStore *Store
	if disabledStore, err = NewStoreWithOptions(disabledDir, Options{
		SyncMode:           SyncNone,
		DisableAutoCompact: true,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disabledStore.Close() })

	if disabledStore.shouldAutoCompact(disabledStore.live.Load().generation) {
		t.Fatal("shouldAutoCompact on disabled store = true, want false")
	}
}

func Test_Store_AutoCompact_ErrorAndCloseDuringCompact(t *testing.T) {
	var dir = t.TempDir()
	var s, err = NewStoreWithOptions(dir, Options{
		SyncMode:             SyncNone,
		AutoCompactMinBytes:  64 << 10,
		AutoCompactDeadRatio: 0.4,
	})
	if err != nil {
		t.Fatal(err)
	}

	var (
		hookCalled = make(chan struct{}, 4)
		failFirst  atomic.Bool
		closeNext  atomic.Bool
	)
	failFirst.Store(true)

	s.compactHook = func() error {
		select {
		case hookCalled <- struct{}{}:
		default:
		}

		if failFirst.CompareAndSwap(true, false) {
			return errors.New("transient compaction failure")
		}
		if closeNext.Load() {
			return ErrClosed
		}

		return nil
	}

	// Churn enough value-log data to trigger auto-compaction.
	var val = bytes.Repeat([]byte("a"), 1024)
	for round := range 4 {
		for i := range 100 {
			var key = []byte(fmt.Sprintf("k-%03d", i))
			if err = s.Put(key, val); err != nil {
				t.Fatalf("round %d put: %v", round, err)
			}
		}
	}

	// Wait for the first (failing) auto-compaction attempt.
	select {
	case <-hookCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for auto-compact hook")
	}

	// Trigger another auto-compaction whose hook returns ErrClosed so runAutoCompact exits cleanly.
	closeNext.Store(true)
	for i := range 100 {
		var key = []byte(fmt.Sprintf("k-%03d", i))
		if err = s.Put(key, val); err != nil {
			t.Fatal(err)
		}
	}

	select {
	case <-s.autoCompactDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runAutoCompact to exit on ErrClosed")
	}

	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
}

func Test_Store_AutoCompact_AcrossReopens(t *testing.T) {
	type testcase struct {
		name    string
		size    int
		minimum int64
		trigger int
	}

	var tests = []testcase{
		// Isolate page retirement below the default minimum size.
		{name: "inline", size: 48, minimum: 1, trigger: 3},
		{name: "external", size: 1024, trigger: 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var (
				dir     = t.TempDir()
				options = Options{SyncMode: SyncNormal, VerifyValueChecksum: true, AutoCompactMinBytes: tt.minimum}
				value   []byte
			)

			// Only the small write after reopen can trigger compaction.
			check := func(want uint64) {
				t.Helper()
				synctest.Test(t, func(t *testing.T) {
					var s = openTestStoreWithOptions(t, dir, options)
					synctest.Wait()
					if got := s.Stats(); got.Compactions != 0 || got.FreeIndexBytes != 0 {
						t.Fatalf("unexpected compaction or reusable offsets on open: %+v", got)
					}

					if err := s.Put([]byte("trigger"), []byte("value")); err != nil {
						t.Fatal(err)
					}

					synctest.Wait()
					if got := s.Stats(); got.Compactions != want {
						t.Fatalf("after write: %+v, want %d compactions", got, want)
					}
				})
			}

			for round := 1; round <= tt.trigger; round++ {
				var batch = NewBatch()
				value = bytes.Repeat([]byte{byte(round)}, tt.size)
				for i := range 4096 {
					batch.Put([]byte(fmt.Sprintf("key-%05d", i)), value)
				}

				var s = openTestStoreWithOptions(t, dir, Options{SyncMode: SyncNormal, DisableAutoCompact: true})
				if err := s.Apply(batch); err != nil {
					t.Fatal(err)
				}

				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				if round < tt.trigger {
					check(0)
				}
			}

			check(1)
			check(0)
			var s = openTestStoreWithOptions(t, dir, options)
			for i := range 4096 {
				assertGetEqual(t, s, nil, []byte(fmt.Sprintf("key-%05d", i)), value)
			}
		})
	}
}
