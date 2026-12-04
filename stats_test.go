package kura

import (
	"bytes"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_Stats(t *testing.T) {
	var (
		dir = filepath.Join(t.TempDir(), "database")
		s   = openTestStore(t, dir)
	)

	var st = s.Stats()
	if st.TxID != 0 {
		t.Fatalf("initial TxID = %d, want 0", st.TxID)
	}
	if st.IndexBytes != 2*disk.PageSize {
		t.Fatalf("initial IndexBytes = %d, want %d", st.IndexBytes, 2*disk.PageSize)
	}
	if st.ValueLogBytes != 0 {
		t.Fatalf("initial ValueLogBytes = %d, want 0", st.ValueLogBytes)
	}
	if st.FreeIndexBytes != 0 {
		t.Fatalf("initial FreeIndexBytes = %d, want 0", st.FreeIndexBytes)
	}
	if st.PinnedGenerations != 1 {
		t.Fatalf("initial PinnedGenerations = %d, want 1", st.PinnedGenerations)
	}
	if st.Compactions != 0 {
		t.Fatalf("initial Compactions = %d, want 0", st.Compactions)
	}

	var largeVal = bytes.Repeat([]byte{'v'}, valuelog.InlineLimit+256)
	if err := s.Put([]byte("k1"), []byte("inline")); err != nil {
		t.Fatal(err)
	}

	var afterInline = s.Stats()
	if afterInline.TxID <= st.TxID {
		t.Fatalf("after inline Put TxID = %d, want > %d", afterInline.TxID, st.TxID)
	}
	if afterInline.IndexBytes <= st.IndexBytes {
		t.Fatalf("after inline Put IndexBytes = %d, want > %d", afterInline.IndexBytes, st.IndexBytes)
	}
	if afterInline.ValueLogBytes != 0 {
		t.Fatalf("after inline Put ValueLogBytes = %d, want 0", afterInline.ValueLogBytes)
	}

	var b = NewBatch()
	b.Put([]byte("k2"), largeVal)
	b.Put([]byte("k3"), largeVal)
	if err := s.Apply(b); err != nil {
		t.Fatal(err)
	}

	var afterBatch = s.Stats()
	if afterBatch.TxID <= afterInline.TxID {
		t.Fatalf("after Apply TxID = %d, want > %d", afterBatch.TxID, afterInline.TxID)
	}
	if afterBatch.ValueLogBytes == 0 {
		t.Fatalf("after external Apply ValueLogBytes = 0, want > 0")
	}

	// Overwrite and delete across multiple commits so retired pages drain into the free list.
	for i := range 6 {
		var key = []byte(fmt.Sprintf("churn-%02d", i%2))
		if err := s.Put(key, []byte(fmt.Sprintf("val-%d", i))); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.Delete([]byte("k2")); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete([]byte("k3")); err != nil {
		t.Fatal(err)
	}

	var afterChurn = s.Stats()
	if afterChurn.FreeIndexBytes <= 0 {
		t.Fatalf("after churn FreeIndexBytes = %d, want > 0", afterChurn.FreeIndexBytes)
	}

	// Pin the current generation with an iterator across Compact().
	var (
		it  *Iterator
		err error
	)

	if it, err = s.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
	if err = s.Compact(); err != nil {
		t.Fatal(err)
	}

	var duringPin = s.Stats()
	if duringPin.Compactions != 1 {
		t.Fatalf("after Compact Compactions = %d, want 1", duringPin.Compactions)
	}
	if duringPin.PinnedGenerations != 2 {
		t.Fatalf("with iterator pinning old generation PinnedGenerations = %d, want 2", duringPin.PinnedGenerations)
	}
	if duringPin.ValueLogBytes != 0 {
		t.Fatalf("after compacting deleted external values ValueLogBytes = %d, want 0", duringPin.ValueLogBytes)
	}

	if err = it.Close(); err != nil {
		t.Fatal(err)
	}

	var afterUnpin = s.Stats()
	if afterUnpin.PinnedGenerations != 1 {
		t.Fatalf("after closing iterator PinnedGenerations = %d, want 1", afterUnpin.PinnedGenerations)
	}

	// Keep an iterator open across Store.Close to verify closed-store stats accuracy.
	var closedIt *Iterator
	if closedIt, err = s.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	var closedPinned = s.Stats()
	if closedPinned.TxID != 0 || closedPinned.IndexBytes != 0 || closedPinned.ValueLogBytes != 0 || closedPinned.FreeIndexBytes != 0 {
		t.Fatalf("closed store live metrics = %+v, want all zero", closedPinned)
	}
	if closedPinned.Compactions != 1 {
		t.Fatalf("closed store Compactions = %d, want 1", closedPinned.Compactions)
	}
	if closedPinned.PinnedGenerations != 1 {
		t.Fatalf("closed store with open iterator PinnedGenerations = %d, want 1", closedPinned.PinnedGenerations)
	}

	if err = closedIt.Close(); err != nil {
		t.Fatal(err)
	}

	var closedDrained = s.Stats()
	if closedDrained.PinnedGenerations != 0 {
		t.Fatalf("closed store after iterator close PinnedGenerations = %d, want 0", closedDrained.PinnedGenerations)
	}
	if closedDrained.Compactions != 1 {
		t.Fatalf("closed store Compactions = %d, want 1", closedDrained.Compactions)
	}
}

func Test_Store_Stats_Concurrent(t *testing.T) {
	var (
		dir = filepath.Join(t.TempDir(), "database")
		s   = openTestStoreWithOptions(t, dir, Options{SyncMode: SyncNone})
		wg  sync.WaitGroup
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 50 {
			_ = s.Put([]byte(fmt.Sprintf("k-%02d", i%10)), bytes.Repeat([]byte{'a'}, valuelog.InlineLimit+32))
			if i%15 == 0 {
				_ = s.Compact()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			var st = s.Stats()
			if st.PinnedGenerations < 0 {
				t.Errorf("negative PinnedGenerations: %d", st.PinnedGenerations)
				return
			}
		}
	}()

	wg.Wait()
}
