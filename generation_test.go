package kura

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mojura/kura/internal/cache"
	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const partialLogBytes = 111

func Test_Store_BatchEncodeFailureDiscardsUnwrittenRecords(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var key = []byte("original")
	var value = bytes.Repeat([]byte{1}, 512)
	if err := s.Put(key, value); err != nil {
		t.Fatal(err)
	}
	var before = s.live.Load()
	var size = before.generation.values.Size()
	if err := s.write([]tree.Mutation{
		{Key: []byte("a"), Value: value},
		{Key: bytes.Repeat([]byte{'z'}, tree.MaxKeySize+1), Value: []byte("invalid")},
	}); err == nil {
		t.Fatal("commit with invalid leaf key succeeded")
	}
	if s.live.Load() != before || before.generation.values.Size() != size {
		t.Fatal("failed encode published a root or wrote its staged records")
	}
	if err := s.Put([]byte("b"), value); err != nil {
		t.Fatal(err)
	}
	assertStoreContents(t, s, map[string][]byte{"original": value, "b": value})
}

func Test_Store_BatchFlushRecovery(t *testing.T) {
	const (
		helperDir  = "KURA_TEST_BATCH_FLUSH_DIR"
		helperMode = "KURA_TEST_BATCH_FLUSH_MODE"
	)
	var value = bytes.Repeat([]byte{1}, 512)
	if dir := os.Getenv(helperDir); dir != "" {
		// The child leaves the store open for recovery by the parent process.
		writeAfterPartialLogFlush(t, dir, value, os.Getenv(helperMode) == "Retry")
		return
	}

	for _, mode := range []string{"Reopen", "Retry"} {
		t.Run(mode, func(t *testing.T) {
			var dir = t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var cmd = exec.CommandContext(ctx, os.Args[0], "-test.run=^Test_Store_BatchFlushRecovery$")
			cmd.Env = append(os.Environ(), helperDir+"="+dir, helperMode+"="+mode)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("partial log flush subprocess: %v\n%s", err, output)
			}

			s := openTestStore(t, dir)
			var want = map[string][]byte{"original": value}
			var size = uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len("original") + len(value) + partialLogBytes)
			if mode == "Retry" {
				size += uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len("next") + len(value))
				want["next"] = value
			}
			if got := s.live.Load().generation.values.Size(); got != size {
				t.Fatalf("reopened log size: got %d, want %d", got, size)
			}
			assertStoreContents(t, s, want)
		})
	}
}

func writeAfterPartialLogFlush(t *testing.T, dir string, value []byte, retry bool) {
	t.Helper()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	var key = []byte("original")
	if err = s.Put(key, value); err != nil {
		t.Fatal(err)
	}
	var before = s.live.Load()
	var g = before.generation
	var logLimit = g.values.Size() + partialLogBytes
	var indexEnd = g.index.NextOffset()
	var limit syscall.Rlimit
	if err = syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}

	// Restrict only the child. Even a WriteAt that returns EFBIG can extend the log.
	signal.Ignore(syscall.SIGXFSZ)
	var partial = limit
	partial.Cur = logLimit
	if err = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &partial); err != nil {
		t.Fatal(err)
	}
	var writeErr = s.write([]tree.Mutation{
		{Key: key, Value: bytes.Repeat([]byte{2}, len(value))},
		{Key: []byte("discarded"), Value: value},
	})
	if err = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(writeErr, syscall.EFBIG) || s.live.Load() != before {
		t.Fatalf("failed flush changed the live root or returned the wrong error: %v", writeErr)
	}
	info, err := os.Stat(filepath.Join(g.dir, valueFile))
	if err != nil || uint64(info.Size()) != logLimit || g.values.Size() != logLimit {
		t.Fatalf("partial log extent: memory=%d, disk=%v, want %d, err=%v", g.values.Size(), info, logLimit, err)
	}
	if info, err = os.Stat(filepath.Join(g.dir, indexFile)); err != nil || uint64(info.Size()) != indexEnd {
		t.Fatalf("failed log flush touched index: disk=%v, want %d, err=%v", info, indexEnd, err)
	}
	assertStoreContents(t, s, map[string][]byte{"original": value})
	if !retry {
		return
	}

	var next = []byte("next")
	if err = s.Put(next, value); err != nil {
		t.Fatal(err)
	}
	if size := g.values.Size(); size != logLimit+uint64(valuelog.HeaderSize+len(rootBucketPrefix)+len(next)+len(value)) {
		t.Fatalf("next append: size=%d, want append after %d", size, logLimit)
	}
}

func Test_Generation_MappedAndTailCacheRead(t *testing.T) {
	const count = 2400
	var dir = t.TempDir()
	var s = openTestStore(t, dir)
	var value = bytes.Repeat([]byte{0x3c}, valuelog.InlineLimit)
	var batch = make([]tree.Mutation, 0, count)
	for i := range count {
		var prefix = fmt.Sprintf("idx-%04d-", i)
		var key = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 1800-len(prefix))...)
		batch = append(batch, tree.Mutation{Key: key, Value: value})
	}

	if err := s.write(batch); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openTestStore(t, dir)
	var view = reopened.live.Load()
	var g = view.generation
	if got := g.index.Metadata().PageCount * disk.PageSize; got <= 4<<20 {
		t.Fatalf("index bytes = %d, want > 4 MiB", got)
	}

	mappedPtr, ok := g.index.ReadMapped(disk.DataStart)
	if !ok {
		t.Fatal("DataStart was not served from mapped segment 0")
	}
	if _, tailMapped := g.index.ReadMapped(view.root); tailMapped {
		t.Fatalf("root offset %d unexpectedly mapped instead of unmapped tail", view.root)
	}

	var loads atomic.Int64
	g.pages = cache.NewCache(func(offset uint64) (*disk.Page, error) {
		loads.Add(1)
		return g.index.Read(offset)
	}, cachePages)

	for range 8 {
		p, err := g.read(disk.DataStart)
		if err != nil {
			t.Fatal(err)
		}
		if p != mappedPtr {
			t.Fatal("mapped read did not return direct mmap page pointer")
		}
	}

	if loads.Load() != 0 {
		t.Fatalf("mapped segment reads invoked tail cache loader %d times, want 0", loads.Load())
	}

	firstTail, err := g.read(view.root)
	if err != nil {
		t.Fatal(err)
	}
	for range 7 {
		p, readErr := g.read(view.root)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if p != firstTail {
			t.Fatal("tail read did not hit cached tail page")
		}
	}

	if loads.Load() != 1 {
		t.Fatalf("repeated tail reads invoked loader %d times, want 1", loads.Load())
	}
}

func Test_Store_ParallelSyncBarrierConcurrency(t *testing.T) {
	var (
		dir     = t.TempDir()
		s       = openTestStore(t, dir)
		seedKey = []byte("seed")
		seedVal = bytes.Repeat([]byte{'s'}, 512)
		nextKey = []byte("concurrent")
		nextVal = bytes.Repeat([]byte{'c'}, 512)
	)

	if err := s.Put(seedKey, seedVal); err != nil {
		t.Fatal(err)
	}

	var (
		g             = s.live.Load().generation
		beforeMeta    = readGenerationSuperblocks(t, g.dir)
		valuesEntered = make(chan struct{})
		indexEntered  = make(chan struct{})
	)

	g.syncValues = func() error {
		close(valuesEntered)
		select {
		case <-indexEntered:
		case <-time.After(5 * time.Second):
			return errors.New("values.Sync did not overlap concurrently with index.StageCommit")
		}

		// Neither side may publish the superblock while the data barrier is active.
		if got := readGenerationSuperblocks(t, g.dir); !bytes.Equal(got, beforeMeta) {
			return errors.New("superblock modified before data durability barrier completed")
		}

		return g.values.Sync()
	}

	g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
		close(indexEntered)
		select {
		case <-valuesEntered:
		case <-time.After(5 * time.Second):
			return disk.PendingCommit{}, errors.New("index.StageCommit did not overlap concurrently with values.Sync")
		}

		return g.index.StageCommitPages(root, offsets, pages)
	}

	if err := s.Put(nextKey, nextVal); err != nil {
		t.Fatal(err)
	}

	g.syncValues = nil
	g.stageIndex = nil
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	assertStoreContents(t, reopened, map[string][]byte{
		string(seedKey): seedVal,
		string(nextKey): nextVal,
	})
}

func Test_Store_ValuesSyncFailureDoesNotPublishSuperblock(t *testing.T) {
	var modes = []string{"Reopen", "Retry"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			var (
				dir          = t.TempDir()
				s            = openTestStore(t, dir)
				errValueSync = errors.New("injected value log sync error")
				inlineVal    = []byte("inline-initial")
				extVal       = bytes.Repeat([]byte{0x11}, 512)
				updatedVal   = bytes.Repeat([]byte{0x22}, 512)
				retryVal     = bytes.Repeat([]byte{0x33}, 512)
			)

			// Seed two commits so both superblock slots hold prior valid metadata.
			if err := s.Put([]byte("k1"), inlineVal); err != nil {
				t.Fatal(err)
			}
			if err := s.Put([]byte("k2"), extVal); err != nil {
				t.Fatal(err)
			}

			var (
				before          = s.live.Load()
				g               = before.generation
				wantSuperblocks = readGenerationSuperblocks(t, g.dir)
				wantMeta        = g.index.Metadata()
				wantNextOffset  = g.index.NextOffset()
			)

			g.syncValues = func() error {
				return errValueSync
			}

			var writeErr = s.write([]tree.Mutation{
				{Key: []byte("k2"), Value: updatedVal},
				{Key: []byte("new-ext"), Value: updatedVal},
				{Key: []byte("new-inline"), Value: []byte("should-not-commit")},
			})
			if !errors.Is(writeErr, errValueSync) {
				t.Fatalf("write error = %v, want %v", writeErr, errValueSync)
			}
			if s.live.Load() != before {
				t.Fatal("failed commit updated live snapshot")
			}
			if got := readGenerationSuperblocks(t, g.dir); !bytes.Equal(got, wantSuperblocks) {
				t.Fatal("values.Sync failure still updated superblocks on disk")
			}
			if g.index.Metadata() != wantMeta || g.index.NextOffset() != wantNextOffset || g.index.WriteError() != nil {
				t.Fatalf("unexpected index state: meta=%+v, next=%d, err=%v",
					g.index.Metadata(), g.index.NextOffset(), g.index.WriteError())
			}

			var model = map[string][]byte{
				"k1": inlineVal,
				"k2": extVal,
			}

			assertStoreContents(t, s, model)

			switch mode {
			case "Retry":
				g.syncValues = nil
				if err := s.Put([]byte("retry"), retryVal); err != nil {
					t.Fatal(err)
				}
				model["retry"] = retryVal
				assertStoreContents(t, s, model)
			}

			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := reopened.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})

			assertStoreContents(t, reopened, model)
			var afterReopenVal = bytes.Repeat([]byte{0x44}, 512)
			if err = reopened.Put([]byte("after-reopen"), afterReopenVal); err != nil {
				t.Fatal(err)
			}
			model["after-reopen"] = afterReopenVal
			assertStoreContents(t, reopened, model)
		})
	}
}

func Test_Store_IndexDataSyncFailureDoesNotPublishSuperblock(t *testing.T) {
	var tests = []struct {
		name           string
		failValuesSync bool
	}{
		{name: "index data sync only", failValuesSync: false},
		{name: "both values and index data sync", failValuesSync: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				dir          = t.TempDir()
				s            = openTestStore(t, dir)
				errIndexSync = errors.New("injected index data sync error")
				errValueSync = errors.New("injected values sync error")
				inlineVal    = []byte("inline-initial")
				extVal       = bytes.Repeat([]byte{0x51}, 512)
				updatedVal   = bytes.Repeat([]byte{0x52}, 512)
			)

			if err := s.Put([]byte("k1"), inlineVal); err != nil {
				t.Fatal(err)
			}
			if err := s.Put([]byte("k2"), extVal); err != nil {
				t.Fatal(err)
			}

			var (
				before          = s.live.Load()
				g               = before.generation
				wantSuperblocks = readGenerationSuperblocks(t, g.dir)
				wantMeta        = g.index.Metadata()
				wantNextOffset  = g.index.NextOffset()
			)

			if tt.failValuesSync {
				g.syncValues = func() error {
					return errValueSync
				}
			}

			g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
				if len(pages) != 0 {
					if writeErr := g.index.WritePages(offsets[0], pages[:disk.PageSize]); writeErr != nil {
						g.index.BlockWrites(writeErr)
						return disk.PendingCommit{}, writeErr
					}
				}
				g.index.BlockWrites(errIndexSync)
				return disk.PendingCommit{}, errIndexSync
			}

			var writeErr = s.write([]tree.Mutation{
				{Key: []byte("k2"), Value: updatedVal},
				{Key: []byte("new-ext"), Value: updatedVal},
			})
			if !errors.Is(writeErr, errIndexSync) {
				t.Fatalf("write error = %v, want %v", writeErr, errIndexSync)
			}
			if tt.failValuesSync && !errors.Is(writeErr, errValueSync) {
				t.Fatalf("dual-failure write error = %v, want %v as well", writeErr, errValueSync)
			}
			if s.live.Load() != before {
				t.Fatal("failed index data sync updated live snapshot")
			}
			if got := readGenerationSuperblocks(t, g.dir); !bytes.Equal(got, wantSuperblocks) {
				t.Fatal("index data sync failure modified superblocks on disk")
			}
			if g.index.Metadata() != wantMeta || g.index.NextOffset() != wantNextOffset {
				t.Fatalf("unexpected index metadata state: meta=%+v, next=%d",
					g.index.Metadata(), g.index.NextOffset())
			}

			var model = map[string][]byte{
				"k1": inlineVal,
				"k2": extVal,
			}

			assertStoreContents(t, s, model)

			// Subsequent writes and compaction fail closed until reopen.
			if err := s.Put([]byte("blocked"), []byte("v")); !errors.Is(err, errIndexSync) {
				t.Fatalf("Put after index data sync error = %v, want %v", err, errIndexSync)
			}
			if err := s.Compact(); !errors.Is(err, errIndexSync) {
				t.Fatalf("Compact after index data sync error = %v, want %v", err, errIndexSync)
			}

			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := reopened.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})

			assertStoreContents(t, reopened, model)
			if err = reopened.Put([]byte("after-reopen"), updatedVal); err != nil {
				t.Fatal(err)
			}
			model["after-reopen"] = updatedVal
			assertStoreContents(t, reopened, model)
		})
	}
}

func Test_Store_InlineOnlyCommitsSkipValuesSync(t *testing.T) {
	var (
		dir       = t.TempDir()
		s         = openTestStore(t, dir)
		g         = s.live.Load().generation
		syncCalls atomic.Int64
	)

	g.syncValues = func() error {
		syncCalls.Add(1)
		return g.values.Sync()
	}

	// No-op delete of absent key.
	if err := s.Delete([]byte("missing")); err != nil {
		t.Fatal(err)
	}
	if syncCalls.Load() != 0 {
		t.Fatalf("no-op commit called values.Sync %d times, want 0", syncCalls.Load())
	}

	// Inline writes up to InlineLimit.
	var maxInline = bytes.Repeat([]byte{'i'}, valuelog.InlineLimit)
	if err := s.write([]tree.Mutation{
		{Key: []byte("empty"), Value: nil},
		{Key: []byte("small"), Value: []byte("v1")},
		{Key: []byte("max-inline"), Value: maxInline},
	}); err != nil {
		t.Fatal(err)
	}
	if syncCalls.Load() != 0 || g.values.Size() != 0 {
		t.Fatalf("inline Put called values.Sync %d times (log size %d), want 0", syncCalls.Load(), g.values.Size())
	}

	// Inline update and delete all keys down to root=0.
	if err := s.Put([]byte("small"), []byte("v2")); err != nil {
		t.Fatal(err)
	}
	if err := s.write([]tree.Mutation{
		{Key: []byte("empty"), Remove: true},
		{Key: []byte("small"), Remove: true},
		{Key: []byte("max-inline"), Remove: true},
	}); err != nil {
		t.Fatal(err)
	}
	if syncCalls.Load() != 0 || s.live.Load().root != 0 || g.values.Size() != 0 {
		t.Fatalf("inline Delete-all state: syncCalls=%d, root=%d, logSize=%d",
			syncCalls.Load(), s.live.Load().root, g.values.Size())
	}

	// Re-insert inline entries, verify recovery, then verify external Put still syncs values.
	if err := s.Put([]byte("kept"), maxInline); err != nil {
		t.Fatal(err)
	}
	if syncCalls.Load() != 0 {
		t.Fatalf("inline re-insert called values.Sync %d times, want 0", syncCalls.Load())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var model = map[string][]byte{"kept": maxInline}
	assertStoreContents(t, reopened, model)

	var reopenedGen = reopened.live.Load().generation
	reopenedGen.syncValues = func() error {
		syncCalls.Add(1)
		return reopenedGen.values.Sync()
	}

	var externalVal = bytes.Repeat([]byte{'e'}, valuelog.InlineLimit+1)
	if err = reopened.Put([]byte("ext"), externalVal); err != nil {
		t.Fatal(err)
	}
	if syncCalls.Load() != 1 {
		t.Fatalf("external Put called values.Sync %d times, want 1", syncCalls.Load())
	}
	model["ext"] = externalVal
	assertStoreContents(t, reopened, model)
}

func readGenerationSuperblocks(t *testing.T, genDir string) (data []byte) {
	t.Helper()
	var (
		f   *os.File
		err error
	)

	if f, err = os.Open(filepath.Join(genDir, indexFile)); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	data = make([]byte, disk.DataStart)
	if _, err = io.ReadFull(f, data); err != nil {
		t.Fatal(err)
	}

	return data
}

func Test_Generation_ShardedRefCountLifecycle(t *testing.T) {
	if got := reflect.TypeOf(refShard{}).Size(); got != 128 {
		t.Fatalf("refShard size = %d, want 128 bytes", got)
	}

	g, err := newGeneration(t.TempDir(), true, SyncFull)
	if err != nil {
		t.Fatal(err)
	}

	if g.refCount() != 1 || g.closed.Load() {
		t.Fatalf("initial generation state: refs=%d, closed=%t", g.refCount(), g.closed.Load())
	}

	for i := range uint32(refShardCount * 2) {
		if !g.retain(i) {
			t.Fatalf("retain(%d) failed before retire", i)
		}
	}

	if got := g.refCount(); got != 1+refShardCount*2 {
		t.Fatalf("retained refCount = %d, want %d", got, 1+refShardCount*2)
	}

	for i := range uint32(refShardCount) {
		if err = g.release(i); err != nil {
			t.Fatalf("release(%d) error: %v", i, err)
		}
	}

	if g.closed.Load() || g.refCount() != 1+refShardCount {
		t.Fatalf("mid-release state: refs=%d, closed=%t", g.refCount(), g.closed.Load())
	}

	if err = g.retire(); err != nil {
		t.Fatalf("retire error: %v", err)
	}
	if g.closed.Load() || g.refCount() != refShardCount {
		t.Fatalf("after retire with active pins: refs=%d, closed=%t", g.refCount(), g.closed.Load())
	}

	// Second retire must be a strict no-op.
	if err = g.retire(); err != nil {
		t.Fatalf("second retire error: %v", err)
	}
	if g.closed.Load() {
		t.Fatal("second retire closed generation while pins remained")
	}

	for i := range uint32(refShardCount) {
		if g.retain(i) {
			t.Fatalf("retain(%d) succeeded after retire", i)
		}
	}

	for i := uint32(refShardCount); i < refShardCount*2-1; i++ {
		if err = g.release(i); err != nil {
			t.Fatalf("release(%d) error: %v", i, err)
		}
		if g.closed.Load() {
			t.Fatalf("generation closed prematurely at release(%d)", i)
		}
	}

	if err = g.release(refShardCount*2 - 1); err != nil {
		t.Fatalf("final release error: %v", err)
	}
	if !g.closed.Load() || g.refCount() != 0 || g.activeEpoch.remainingShards.Load() != 0 {
		t.Fatalf("final state: closed=%t, refs=%d, remaining=%d",
			g.closed.Load(), g.refCount(), g.activeEpoch.remainingShards.Load())
	}

	// Concurrent retain/release racing with retire must never leak or double-close.
	for range 16 {
		cg, openErr := newGeneration(t.TempDir(), true, SyncFull)
		if openErr != nil {
			t.Fatal(openErr)
		}
		if writeErr := cg.index.WritePages(disk.DataStart, make([]byte, disk.PageSize)); writeErr != nil {
			t.Fatal(writeErr)
		}
		cg.pages = cache.NewCache(cg.index.Read, 0)

		var (
			start = make(chan struct{})
			wg    sync.WaitGroup
		)

		for w := range 16 {
			wg.Add(1)
			go func(id uint32) {
				defer wg.Done()
				<-start
				for j := range 256 {
					var shard = id + uint32(j)
					if !cg.retain(shard) {
						return
					}
					if _, readErr := cg.read(disk.DataStart); readErr != nil {
						t.Errorf("read while pinned: %v", readErr)
					}
					if relErr := cg.release(shard); relErr != nil {
						t.Errorf("release while retiring: %v", relErr)
					}
				}
			}(uint32(w))
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if retErr := cg.retire(); retErr != nil {
				t.Errorf("concurrent retire: %v", retErr)
			}
			if retErr := cg.retire(); retErr != nil {
				t.Errorf("concurrent second retire: %v", retErr)
			}
		}()

		close(start)
		wg.Wait()

		if !cg.closed.Load() || cg.refCount() != 0 || cg.activeEpoch.remainingShards.Load() != 0 {
			t.Fatalf("concurrent retire final state: closed=%t, refs=%d, remaining=%d",
				cg.closed.Load(), cg.refCount(), cg.activeEpoch.remainingShards.Load())
		}
	}
}

func Test_Store_ConcurrentReadersCompactCloseStress(t *testing.T) {
	const (
		keyCount = 64
		readers  = 12
		compacts = 6
	)

	var dir = t.TempDir()
	s, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}

	var (
		want  = make(map[string][]byte, keyCount)
		batch = make([]tree.Mutation, 0, keyCount)
	)

	for i := range keyCount {
		var key = []byte(fmt.Sprintf("stress-%04d", i))
		var val = bytes.Repeat([]byte{byte(i + 1)}, 32)
		if i%2 == 1 {
			val = bytes.Repeat([]byte{byte(i + 1)}, 512)
		}
		want[string(key)] = val
		batch = append(batch, tree.Mutation{Key: key, Value: val})
	}

	if err = s.write(batch); err != nil {
		t.Fatal(err)
	}

	var (
		stop        = make(chan struct{})
		wg          sync.WaitGroup
		generations = make([]*generation, 0, compacts+1)
	)

	for r := range readers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}

				var (
					idx = (id*7 + i) % keyCount
					key = batch[idx].Key
					exp = want[string(key)]
				)

				switch i % 4 {
				case 0:
					readErr := s.viewRaw(frameBucketKey(rootBucketPrefix, key), func(val []byte) error {
						if !bytes.Equal(val, exp) {
							return fmt.Errorf("View(%q) mismatch", key)
						}
						return nil
					})
					if readErr != nil && !errors.Is(readErr, ErrClosed) {
						t.Errorf("View(%q): %v", key, readErr)
						return
					}
				case 1:
					got, getErr := s.Get(key)
					if getErr != nil && !errors.Is(getErr, ErrClosed) {
						t.Errorf("Get(%q): %v", key, getErr)
						return
					}
					if getErr == nil && !bytes.Equal(got, exp) {
						t.Errorf("Get(%q) mismatch", key)
						return
					}
				case 2:
					readErr := s.Read(key, func(rd io.ReadSeeker) error {
						got, ioErr := io.ReadAll(rd)
						if ioErr != nil {
							return ioErr
						}
						if !bytes.Equal(got, exp) {
							return fmt.Errorf("Read(%q) mismatch", key)
						}
						return nil
					})
					if readErr != nil && !errors.Is(readErr, ErrClosed) {
						t.Errorf("Read(%q): %v", key, readErr)
						return
					}
				default:
					it, scanErr := s.Scan(key, nil)
					if scanErr != nil && !errors.Is(scanErr, ErrClosed) {
						t.Errorf("Scan(%q): %v", key, scanErr)
						return
					}
					if scanErr == nil {
						for steps := 0; steps < 4; steps++ {
							var kv, vv = it.Next()
							if kv == nil {
								break
							}

							if !bytes.Equal(vv, want[string(kv)]) {
								t.Errorf("Scan(%q) mismatch", kv)
								_ = it.Close()
								return
							}
						}

						if closeErr := errors.Join(it.Err(), it.Close()); closeErr != nil {
							t.Errorf("Scan(%q) close: %v", key, closeErr)
							return
						}
					}
				}
			}
		}(r)
	}

	for range compacts {
		generations = append(generations, s.live.Load().generation)
		if err = s.Put(batch[0].Key, batch[0].Value); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
		if err = s.Compact(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
	}

	generations = append(generations, s.live.Load().generation)
	if err = s.Close(); err != nil {
		close(stop)
		wg.Wait()
		t.Fatal(err)
	}

	close(stop)
	wg.Wait()

	for i, g := range generations {
		if !g.retired.Load() || !g.closed.Load() || g.refCount() != 0 || g.activeEpoch.remainingShards.Load() != 0 || g.refs.Load() != 0 {
			t.Fatalf("generation %d leaked: retired=%t, closed=%t, refs=%d, remaining=%d, genRefs=%d",
				i, g.retired.Load(), g.closed.Load(), g.refCount(), g.activeEpoch.remainingShards.Load(), g.refs.Load())
		}
	}
}

func Test_Store_EpochPinningDelaysReclamation(t *testing.T) {
	const count = 2000
	var dir = t.TempDir()
	var s = openTestStore(t, dir)

	var makeVal = func(round, idx int) []byte {
		var v = make([]byte, valuelog.InlineLimit)
		v[0] = byte(round)
		v[1] = byte(idx)
		v[2] = byte(idx >> 8)
		return v
	}
	var makeBatch = func(round int) ([]tree.Mutation, map[string][]byte) {
		var batch = make([]tree.Mutation, count)
		var model = make(map[string][]byte, count)
		for i := range count {
			var prefix = fmt.Sprintf("pin-%05d-", i)
			var key = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 220-len(prefix))...)
			var val = makeVal(round, i)
			batch[i] = tree.Mutation{Key: key, Value: val}
			model[string(key)] = val
		}

		return batch, model
	}

	batch0, model0 := makeBatch(0)
	if err := s.write(batch0); err != nil {
		t.Fatal(err)
	}

	var g = s.live.Load().generation
	var seedKey = batch0[0].Key

	// Pin both a long-lived Cursor and a blocked View on commit T0.
	pinnedIt, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	var (
		viewEntered = make(chan struct{})
		releaseView = make(chan struct{})
		viewDone    = make(chan error, 1)
	)

	go func() {
		viewDone <- s.View(func(tx *Tx) error {
			val, getErr := tx.Get(seedKey)
			if getErr != nil {
				return getErr
			}
			if !bytes.Equal(val, model0[string(seedKey)]) {
				return fmt.Errorf("initial View mismatch")
			}
			close(viewEntered)
			<-releaseView
			val, getErr = tx.Get(seedKey)
			if getErr != nil {
				return getErr
			}
			if !bytes.Equal(val, model0[string(seedKey)]) {
				return fmt.Errorf("View saw overwritten T0 data")
			}

			return nil
		})
	}()
	<-viewEntered

	// Execute commits T1..T10 while T0 remains pinned. FIFO quarantine must hold all pages.
	var latestModel map[string][]byte
	for round := 1; round <= 10; round++ {
		var batch []tree.Mutation
		batch, latestModel = makeBatch(round)
		if writeErr := s.write(batch); writeErr != nil {
			close(releaseView)
			_ = pinnedIt.Close()
			t.Fatal(writeErr)
		}

		if g.index.FreePages() != 0 {
			close(releaseView)
			_ = pinnedIt.Close()
			t.Fatalf("round %d reclaimed pages (%d) while T0 epoch was still pinned", round, g.index.FreePages())
		}

		g.epochMu.Lock()
		var qLen = len(g.quarantine)
		var q0Drained = qLen > 0 && g.quarantine[0].drained.Load()
		var q1Drained = qLen > 1 && g.quarantine[1].drained.Load()
		g.epochMu.Unlock()

		if qLen != round || q0Drained {
			close(releaseView)
			_ = pinnedIt.Close()
			t.Fatalf("round %d quarantine len=%d (want %d), q[0].drained=%t (want false)", round, qLen, round, q0Drained)
		}
		if round >= 2 && !q1Drained {
			close(releaseView)
			_ = pinnedIt.Close()
			t.Fatalf("round %d expected newer unpinned quarantine[1] to drain locally", round)
		}
	}

	var nextBeforeRelease = g.index.NextOffset()

	// Verify pinned cursor reads all 2,000 exact T0 values untouched across 10 subsequent commits.
	var seen int
	for kBytes, _ := pinnedIt.Next(); kBytes != nil; kBytes, _ = pinnedIt.Next() {
		var k = string(pinnedIt.Key())
		var want, ok = model0[k]
		if !ok || !bytes.Equal(pinnedIt.Value(), want) {
			close(releaseView)
			_ = pinnedIt.Close()
			t.Fatalf("pinned cursor entry %q mismatch during T0 pinning", k)
		}
		seen++
	}

	if iterErr := pinnedIt.Err(); iterErr != nil || seen != count {
		close(releaseView)
		_ = pinnedIt.Close()
		t.Fatalf("pinned cursor saw %d/%d entries, err=%v", seen, count, iterErr)
	}

	// Release both T0 readers.
	close(releaseView)
	if viewErr := <-viewDone; viewErr != nil {
		_ = pinnedIt.Close()
		t.Fatal(viewErr)
	}
	if closeErr := pinnedIt.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	g.epochMu.Lock()
	var drainedAfterRelease = len(g.quarantine) > 0 && g.quarantine[0].drained.Load()
	g.epochMu.Unlock()
	if !drainedAfterRelease {
		t.Fatal("T0 epoch did not mark drained after releasing final reader")
	}

	// Subsequent overwrite commits drain all 10 quarantined epochs and reuse space with zero growth.
	for round := 11; round <= 14; round++ {
		var batch []tree.Mutation
		batch, latestModel = makeBatch(round)
		if writeErr := s.write(batch); writeErr != nil {
			t.Fatal(writeErr)
		}
		if got := g.index.NextOffset(); got != nextBeforeRelease {
			t.Fatalf("round %d grew index after epoch release: got %d, want %d", round, got, nextBeforeRelease)
		}
	}

	assertStoreContents(t, s, latestModel)
}

func Test_Store_PageRecyclingCrashRecovery(t *testing.T) {
	var buildChurnedStore = func(t *testing.T, dir string, rounds int) (s *Store, model, prevModel map[string][]byte) {
		t.Helper()
		var err error
		if s, err = NewStoreWithOptions(dir, Options{
			VerifyValueChecksum: true,
			DisableAutoCompact:  true,
		}); err != nil {
			t.Fatal(err)
		}

		const keyCount = 3200
		var keys = make([][]byte, keyCount)
		model = make(map[string][]byte, keyCount)
		var seed = make([]tree.Mutation, keyCount)
		for i := range keyCount {
			var prefix = fmt.Sprintf("rec-%05d-", i)
			keys[i] = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 900-len(prefix))...)
			var val = bytes.Repeat([]byte{byte(i + 1)}, 48)
			if i%2 == 1 {
				val = bytes.Repeat([]byte{byte(i + 1)}, 256)
			}
			seed[i] = tree.Mutation{Key: keys[i], Value: val}
			model[string(keys[i])] = val
		}

		if err = s.write(seed); err != nil {
			t.Fatal(err)
		}

		// Overwrite 700 keys per round so each commit retires >200 pages and exercises MAP_SHARED recycling.
		for r := range rounds {
			prevModel = make(map[string][]byte, len(model))
			for k, v := range model {
				prevModel[k] = v
			}

			var batch = make([]tree.Mutation, 700)
			for j := range batch {
				var idx = (r*37 + j*5) % keyCount
				var k = keys[idx]
				switch {
				case r > 2 && j%19 == 0:
					batch[j] = tree.Mutation{Key: k, Remove: true}
					delete(model, string(k))
				case idx%2 == 1:
					var v = bytes.Repeat([]byte{byte(r + 3), byte(j)}, 128)
					batch[j] = tree.Mutation{Key: k, Value: v}
					model[string(k)] = v
				default:
					var v = bytes.Repeat([]byte{byte(r + 3), byte(j)}, 24)
					batch[j] = tree.Mutation{Key: k, Value: v}
					model[string(k)] = v
				}
			}

			if err = s.write(batch); err != nil {
				t.Fatal(err)
			}
		}

		return s, model, prevModel
	}

	t.Run("crash after StageCommitPages before PublishCommit", func(t *testing.T) {
		var (
			dir         = t.TempDir()
			crashDir    = t.TempDir()
			s, model, _ = buildChurnedStore(t, dir, 35)
		)

		defer func() {
			_ = s.Close()
		}()

		var g = s.live.Load().generation
		var (
			errInjected  = errors.New("simulated crash before PublishCommit")
			stagedDone   = make(chan struct{})
			sawRecycled  bool
			prevNext     = g.index.NextOffset()
			stageErrOnce error
		)

		g.syncValues = func() error {
			if err := g.values.Sync(); err != nil {
				return err
			}
			<-stagedDone
			return errInjected
		}
		g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
			defer close(stagedDone)
			for _, off := range offsets {
				if off < prevNext {
					sawRecycled = true
					break
				}
			}

			pending, err := g.index.StageCommitPages(root, offsets, pages)
			if err == nil {
				stageErrOnce = copyGenerationStoreSnapshot(dir, crashDir)
			}

			return pending, err
		}

		// Commit batch large enough to overwrite recycled pages on disk before failing data barrier.
		var batch = make([]tree.Mutation, 600)
		for i := range batch {
			var prefix = fmt.Sprintf("rec-%05d-", i*3)
			var k = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 900-len(prefix))...)
			batch[i] = tree.Mutation{Key: k, Value: bytes.Repeat([]byte{0x7e}, 256)}
		}

		var writeErr = s.write(batch)
		if !errors.Is(writeErr, errInjected) {
			t.Fatalf("expected injected barrier error, got %v", writeErr)
		}
		if stageErrOnce != nil {
			t.Fatalf("snapshot store copy failed: %v", stageErrOnce)
		}
		if !sawRecycled {
			t.Fatal("expected staged crash commit to overwrite recycled pages")
		}

		reopened, err := NewStoreWithOptions(crashDir, Options{VerifyValueChecksum: true})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := reopened.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		assertStoreContents(t, reopened, model)
	})

	t.Run("mid-superblock corruption falls back to prior slot", func(t *testing.T) {
		var (
			dir            = t.TempDir()
			s, model, prev = buildChurnedStore(t, dir, 40)
		)

		var g = s.live.Load().generation
		var meta = g.index.Metadata()
		if meta.PageCount*disk.PageSize <= 4<<20 {
			_ = s.Close()
			t.Fatalf("expected churned index > 4 MiB mapped segment, got %d bytes", meta.PageCount*disk.PageSize)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		// Corrupt the newer superblock slot so recovery must fall back to the prior slot (TxID-1).
		var newerSlotOffset = int64(meta.TxID%2) * disk.PageSize
		var f, err = os.OpenFile(filepath.Join(g.dir, indexFile), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		var garbage [64]byte
		for i := range garbage {
			garbage[i] = 0xAA
		}

		_, wErr := f.WriteAt(garbage[:], newerSlotOffset)
		if err = errors.Join(wErr, f.Close()); err != nil {
			t.Fatal(err)
		}

		reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := reopened.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		if gotTx := reopened.live.Load().generation.index.Metadata().TxID; gotTx != meta.TxID-1 {
			t.Fatalf("recovered TxID = %d, want fallback %d", gotTx, meta.TxID-1)
		}
		assertStoreContents(t, reopened, prev)
		_ = model
	})
}

func Test_Store_ConcurrentRecyclingCompactClose(t *testing.T) {
	const (
		keyCount  = 1800
		readers   = 8
		compacts  = 4
		batchKeys = 240
	)

	var dir = t.TempDir()
	s, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}

	var keys = make([][]byte, keyCount)
	var encodeVal = func(keyID int, seq uint32, external bool) []byte {
		var sz = 48
		if external {
			sz = 256
		}
		var buf = make([]byte, sz)
		buf[0] = byte(keyID)
		buf[1] = byte(keyID >> 8)
		buf[2] = byte(seq)
		buf[3] = byte(seq >> 8)
		for i := 4; i < sz; i++ {
			buf[i] = byte(keyID + int(seq))
		}

		return buf
	}
	var verifyVal = func(keyID int, got []byte) bool {
		if len(got) != 48 && len(got) != 256 {
			return false
		}
		if got[0] != byte(keyID) || got[1] != byte(keyID>>8) {
			return false
		}
		var wantFill = byte(keyID + int(uint16(got[2])|uint16(got[3])<<8))
		for i := 4; i < len(got); i++ {
			if got[i] != wantFill {
				return false
			}
		}

		return true
	}

	var seed = make([]tree.Mutation, keyCount)
	for i := range keyCount {
		var prefix = fmt.Sprintf("cr-%05d-", i)
		keys[i] = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 300-len(prefix))...)
		seed[i] = tree.Mutation{Key: keys[i], Value: encodeVal(i, 1, i%2 == 1)}
	}

	if err = s.write(seed); err != nil {
		t.Fatal(err)
	}

	var (
		stop        = make(chan struct{})
		wg          sync.WaitGroup
		genMu       sync.Mutex
		generations = []*generation{s.live.Load().generation}
	)

	for r := range readers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := 0; ; step++ {
				select {
				case <-stop:
					return
				default:
				}

				var idx = (id*31 + step*7) % keyCount
				var key = keys[idx]
				switch step % 4 {
				case 0:
					readErr := s.viewRaw(frameBucketKey(rootBucketPrefix, key), func(val []byte) error {
						if !verifyVal(idx, val) {
							return fmt.Errorf("View(%d) corrupt payload len=%d", idx, len(val))
						}

						return nil
					})
					if readErr != nil && !errors.Is(readErr, ErrClosed) {
						t.Errorf("View(%d): %v", idx, readErr)
						return
					}
				case 1:
					got, getErr := s.Get(key)
					if getErr != nil && !errors.Is(getErr, ErrClosed) {
						t.Errorf("Get(%d): %v", idx, getErr)
						return
					}
					if getErr == nil && !verifyVal(idx, got) {
						t.Errorf("Get(%d) corrupt payload len=%d", idx, len(got))
						return
					}
				case 2:
					readErr := s.Read(key, func(rd io.ReadSeeker) error {
						got, ioErr := io.ReadAll(rd)
						if ioErr != nil {
							return ioErr
						}
						if !verifyVal(idx, got) {
							return fmt.Errorf("Read(%d) corrupt payload len=%d", idx, len(got))
						}

						return nil
					})
					if readErr != nil && !errors.Is(readErr, ErrClosed) {
						t.Errorf("Read(%d): %v", idx, readErr)
						return
					}
				default:
					it, scanErr := s.Scan(key, nil)
					if scanErr != nil && !errors.Is(scanErr, ErrClosed) {
						t.Errorf("Scan(%d): %v", idx, scanErr)
						return
					}
					if scanErr == nil {
						for limit := 0; limit < 4; limit++ {
							var kv, vv = it.Next()
							if kv == nil {
								break
							}

							if len(vv) != 48 && len(vv) != 256 {
								t.Errorf("Scan(%q) unexpected value len=%d", kv, len(vv))
								_ = it.Close()
								return
							}
						}

						if closeErr := errors.Join(it.Err(), it.Close()); closeErr != nil {
							t.Errorf("Scan close: %v", closeErr)
							return
						}
					}
				}
			}
		}(r)
	}

	// Concurrent writer churning pages via overwrites.
	for w := range 2 {
		wg.Add(1)
		go func(part int) {
			defer wg.Done()
			var seq uint32 = 2
			for {
				select {
				case <-stop:
					return
				default:
				}

				var batch = make([]tree.Mutation, batchKeys)
				for i := range batchKeys {
					var idx = ((i * 2) + part) % keyCount
					batch[i] = tree.Mutation{
						Key:   keys[idx],
						Value: encodeVal(idx, seq, (idx+int(seq))%2 == 1),
					}
				}

				if writeErr := s.write(batch); writeErr != nil {
					if !errors.Is(writeErr, ErrClosed) {
						t.Errorf("concurrent write: %v", writeErr)
					}

					return
				}

				seq++
			}
		}(w)
	}

	for range compacts {
		time.Sleep(15 * time.Millisecond)
		if err = s.Compact(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}

		genMu.Lock()
		generations = append(generations, s.live.Load().generation)
		genMu.Unlock()
	}

	close(stop)
	if err = s.Close(); err != nil {
		wg.Wait()
		t.Fatal(err)
	}
	wg.Wait()

	for i, g := range generations {
		if !g.retired.Load() || !g.closed.Load() || g.refCount() != 0 || g.activeEpoch.remainingShards.Load() != 0 || g.refs.Load() != 0 {
			t.Fatalf("generation %d leaked: retired=%t, closed=%t, refs=%d, remaining=%d, genRefs=%d",
				i, g.retired.Load(), g.closed.Load(), g.refCount(), g.activeEpoch.remainingShards.Load(), g.refs.Load())
		}
	}

	reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	for i := range keyCount {
		got, getErr := reopened.Get(keys[i])
		if getErr != nil || !verifyVal(i, got) {
			t.Fatalf("reopened Get(%d) failed: err=%v, len=%d", i, getErr, len(got))
		}
	}
}

func Test_Store_TwoSuperblockCrashWindowInvariants(t *testing.T) {
	const keyCount = 420
	var makeBatch = func(round byte) ([]tree.Mutation, map[string][]byte) {
		var (
			batch = make([]tree.Mutation, keyCount)
			model = make(map[string][]byte, keyCount)
		)

		for i := range keyCount {
			var prefix = fmt.Sprintf("cw-%04d-", i)
			var key = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 1400-len(prefix))...)
			var val = bytes.Repeat([]byte{round, byte(i)}, 128)
			batch[i] = tree.Mutation{Key: key, Value: val}
			model[string(key)] = val
		}

		return batch, model
	}

	t.Run("single valid slot reopen then crash during recycled pwrite and torn publish", func(t *testing.T) {
		var (
			dir           = t.TempDir()
			crashStageDir = t.TempDir()
			crashTornDir  = t.TempDir()
			s             *Store
			err           error
		)

		if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
			t.Fatal(err)
		}

		// Commit 1 (Slot 1) and Commit 2 (Slot 0): >=140 pages each.
		batch1, _ := makeBatch(1)
		if err = s.write(batch1); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		batch2, model2 := makeBatch(2)
		if err = s.write(batch2); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}

		var genDir = s.live.Load().generation.dir
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}

		// Tear Slot 1 so reopen boots with Slot 0 (TxID=2) as the only valid superblock on disk.
		f, err := os.OpenFile(filepath.Join(genDir, indexFile), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		var torn [32]byte
		_, wErr := f.WriteAt(torn[:], disk.PageSize)
		if err = errors.Join(wErr, f.Close()); err != nil {
			t.Fatal(err)
		}

		if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = s.Close()
		}()

		var g = s.live.Load().generation
		if g.index.Metadata().TxID != 2 || g.index.FreePages() != 0 {
			t.Fatalf("after single-slot reopen: meta=%+v, free=%d", g.index.Metadata(), g.index.FreePages())
		}

		// Pin reader on commit T (TxID=2).
		pinnedIt, err := s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Commit T+1 (TxID=3) writes to Slot 1 and retires >=140 pages referenced by T.
		var beforeT1Next = g.index.NextOffset()
		batch3, model3 := makeBatch(3)
		if err = s.write(batch3); err != nil {
			_ = pinnedIt.Close()
			t.Fatal(err)
		}
		if g.index.Metadata().TxID != 3 || g.index.FreePages() != 0 || g.index.NextOffset() <= beforeT1Next {
			_ = pinnedIt.Close()
			t.Fatalf("after T+1 with pinned T: meta=%+v, free=%d, next=%d",
				g.index.Metadata(), g.index.FreePages(), g.index.NextOffset())
		}

		// Pinned T reader must still observe exact T (round 2) contents untouched.
		var seen int
		for kBytes, _ := pinnedIt.Next(); kBytes != nil; kBytes, _ = pinnedIt.Next() {
			var k = string(pinnedIt.Key())
			if !bytes.Equal(pinnedIt.Value(), model2[k]) {
				_ = pinnedIt.Close()
				t.Fatalf("pinned T reader saw overwritten value for %q", k)
			}
			seen++
		}

		if iterErr := errors.Join(pinnedIt.Err(), pinnedIt.Close()); iterErr != nil || seen != keyCount {
			t.Fatalf("pinned T cursor: seen=%d, err=%v", seen, iterErr)
		}

		// Now T has drained. Commit T+2 recycles T's retired pages and overwrites them via StageCommitPages.
		var (
			prevNext    = g.index.NextOffset()
			sawRecycled bool
			copyErr     error
		)

		g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
			for _, off := range offsets {
				if off < prevNext {
					sawRecycled = true
					break
				}
			}

			pending, stageErr := g.index.StageCommitPages(root, offsets, pages)
			if stageErr == nil {
				// Simulate crash right after StageCommitPages overwrote recycled pages, before PublishCommit.
				copyErr = copyGenerationStoreSnapshot(dir, crashStageDir)
			}

			return pending, stageErr
		}

		batch4, model4 := makeBatch(4)
		if err = s.write(batch4); err != nil {
			t.Fatal(err)
		}
		g.stageIndex = nil
		if copyErr != nil {
			t.Fatal(copyErr)
		}
		if !sawRecycled {
			t.Fatal("expected T+2 to recycle pages retired in T+1")
		}
		if g.index.NextOffset() != prevNext {
			t.Fatalf("T+2 grew index instead of recycling: next=%d, want %d", g.index.NextOffset(), prevNext)
		}

		// Simulate torn Slot 0 during T+2 PublishCommit (copy current store, then tear Slot 0).
		if err = copyGenerationStoreSnapshot(dir, crashTornDir); err != nil {
			t.Fatal(err)
		}
		tf, err := os.OpenFile(filepath.Join(crashTornDir, filepath.Base(genDir), indexFile), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, twErr := tf.WriteAt(torn[:], 0)
		if err = errors.Join(twErr, tf.Close()); err != nil {
			t.Fatal(err)
		}

		assertStoreContents(t, s, model4)

		for _, tc := range []struct {
			name     string
			crashDir string
		}{
			{name: "crash after StageCommitPages", crashDir: crashStageDir},
			{name: "torn Slot 0 in PublishCommit", crashDir: crashTornDir},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reopened, openErr := NewStoreWithOptions(tc.crashDir, Options{VerifyValueChecksum: true})
				if openErr != nil {
					t.Fatal(openErr)
				}
				defer func() {
					if closeErr := reopened.Close(); closeErr != nil {
						t.Error(closeErr)
					}
				}()

				if gotTx := reopened.live.Load().generation.index.Metadata().TxID; gotTx != 3 {
					t.Fatalf("recovered TxID = %d, want 3 (Slot 1)", gotTx)
				}
				assertStoreContents(t, reopened, model3)
			})
		}
	})

	t.Run("recycled StageCommitPages with values sync failure supports retry and reopen", func(t *testing.T) {
		for _, mode := range []string{"Retry", "Reopen"} {
			t.Run(mode, func(t *testing.T) {
				var (
					dir          = t.TempDir()
					s            = openTestStore(t, dir)
					errValueSync = errors.New("injected values sync failure")
				)

				batch1, _ := makeBatch(1)
				if err := s.write(batch1); err != nil {
					t.Fatal(err)
				}
				batch2, model2 := makeBatch(2)
				if err := s.write(batch2); err != nil {
					t.Fatal(err)
				}

				var (
					before          = s.live.Load()
					g               = before.generation
					prevNext        = g.index.NextOffset()
					wantSuperblocks = readGenerationSuperblocks(t, g.dir)
					sawRecycled     bool
					freeAfterDrain  int
				)

				g.syncValues = func() error {
					return errValueSync
				}
				g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
					freeAfterDrain = g.index.FreePages()
					for _, off := range offsets {
						if off < prevNext {
							sawRecycled = true
							break
						}
					}

					return g.index.StageCommitPages(root, offsets, pages)
				}

				batch3, model3 := makeBatch(3)
				var writeErr = s.write(batch3)
				if !errors.Is(writeErr, errValueSync) {
					t.Fatalf("write error = %v, want %v", writeErr, errValueSync)
				}
				if !sawRecycled {
					t.Fatal("expected StageCommitPages to overwrite recycled pages")
				}
				if s.live.Load() != before || g.index.WriteError() != nil || g.index.FreePages() != freeAfterDrain {
					t.Fatalf("unexpected state after values sync failure: sameView=%t, writeErr=%v, free=%d (want %d)",
						s.live.Load() == before, g.index.WriteError(), g.index.FreePages(), freeAfterDrain)
				}
				if got := readGenerationSuperblocks(t, g.dir); !bytes.Equal(got, wantSuperblocks) {
					t.Fatal("values sync failure modified superblocks")
				}

				g.syncValues = nil
				g.stageIndex = nil
				var want = model2
				if mode == "Retry" {
					if err := s.write(batch3); err != nil {
						t.Fatal(err)
					}
					want = model3
				}

				assertStoreContents(t, s, want)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if closeErr := reopened.Close(); closeErr != nil {
						t.Error(closeErr)
					}
				}()

				assertStoreContents(t, reopened, want)
			})
		}
	})

	t.Run("failed commit discards retired pages and latches writeErr", func(t *testing.T) {
		var (
			dir         = t.TempDir()
			s           = openTestStore(t, dir)
			errInjected = errors.New("injected index commit error")
		)

		batch1, model1 := makeBatch(1)
		if err := s.write(batch1); err != nil {
			t.Fatal(err)
		}

		var (
			before = s.live.Load()
			g      = before.generation
		)

		g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
			g.index.BlockWrites(errInjected)
			return disk.PendingCommit{}, errInjected
		}

		batch2, _ := makeBatch(2)
		if err := s.write(batch2); !errors.Is(err, errInjected) {
			t.Fatalf("write error = %v, want %v", err, errInjected)
		}
		if s.live.Load() != before || g.index.FreePages() != 0 {
			t.Fatalf("failed commit mutated live or free list: free=%d", g.index.FreePages())
		}

		g.epochMu.Lock()
		var qLen = len(g.quarantine)
		g.epochMu.Unlock()
		if qLen != 0 {
			t.Fatalf("failed commit queued %d epochs in quarantine, want 0", qLen)
		}
		if err := s.Put([]byte("blocked"), []byte("v")); !errors.Is(err, errInjected) {
			t.Fatalf("Put after writeErr = %v, want %v", err, errInjected)
		}
		if err := s.Compact(); !errors.Is(err, errInjected) {
			t.Fatalf("Compact after writeErr = %v, want %v", err, errInjected)
		}

		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		reopened, err := NewStoreWithOptions(dir, Options{VerifyValueChecksum: true})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := reopened.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		assertStoreContents(t, reopened, model1)
	})
}

func Test_Store_TailSieveCacheInvalidationAndConcurrency(t *testing.T) {
	t.Run("tail SIEVE invalidation happens before pwrite and new root visibility", func(t *testing.T) {
		const keyCount = 420
		var makeBatch = func(round byte) ([]tree.Mutation, map[string][]byte) {
			var (
				batch = make([]tree.Mutation, keyCount)
				model = make(map[string][]byte, keyCount)
			)

			for i := range keyCount {
				var prefix = fmt.Sprintf("tail-%04d-", i)
				var key = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 1400-len(prefix))...)
				var val = []byte{round, byte(i), byte(i >> 8), 0x55}
				batch[i] = tree.Mutation{Key: key, Value: val}
				model[string(key)] = val
			}

			return batch, model
		}

		var (
			dir = t.TempDir()
			s   = openTestStore(t, dir)
		)

		batch1, model1 := makeBatch(1)
		if err := s.write(batch1); err != nil {
			t.Fatal(err)
		}

		var (
			view1 = s.live.Load()
			g     = view1.generation
		)

		if got := g.index.Metadata().PageCount * disk.PageSize; got >= 4<<20 {
			t.Fatalf("index size = %d, want < 4 MiB unmapped tail", got)
		}
		if _, mapped := g.index.ReadMapped(view1.root); mapped {
			t.Fatalf("root %d unexpectedly mapped instead of unmapped tail", view1.root)
		}

		var (
			loadMu sync.Mutex
			loads  = make(map[uint64]int)
		)

		g.pages = cache.NewCache(func(offset uint64) (*disk.Page, error) {
			loadMu.Lock()
			loads[offset]++
			loadMu.Unlock()
			return g.index.Read(offset)
		}, cachePages)

		// Warm SIEVE tail cache on round 1.
		for range 2 {
			assertStoreValue(t, s, batch1[0].Key, model1[string(batch1[0].Key)])
			assertStoreValue(t, s, batch1[keyCount-1].Key, model1[string(batch1[keyCount-1].Key)])
		}

		loadMu.Lock()
		var root1LoadsBefore = loads[view1.root]
		loadMu.Unlock()
		if root1LoadsBefore != 1 {
			t.Fatalf("round 1 root loads = %d, want 1 (SIEVE cache hit on second read)", root1LoadsBefore)
		}

		// Pin reader on T (view1) so its retired pages stay quarantined across T+1.
		pinnedIt, err := s.Scan(nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		batch2, model2 := makeBatch(2)
		if err = s.write(batch2); err != nil {
			_ = pinnedIt.Close()
			t.Fatal(err)
		}
		if g.index.FreePages() != 0 {
			_ = pinnedIt.Close()
			t.Fatalf("free pages = %d while T still pinned, want 0", g.index.FreePages())
		}

		// Exhaust pinned T reader and verify all round 1 data stayed intact.
		var seen int
		for kBytes, _ := pinnedIt.Next(); kBytes != nil; kBytes, _ = pinnedIt.Next() {
			if !bytes.Equal(pinnedIt.Value(), model1[string(pinnedIt.Key())]) {
				_ = pinnedIt.Close()
				t.Fatalf("pinned T reader saw corrupt value")
			}
			seen++
		}

		if iterErr := errors.Join(pinnedIt.Err(), pinnedIt.Close()); iterErr != nil || seen != keyCount {
			t.Fatalf("pinned T reader: seen=%d, err=%v", seen, iterErr)
		}

		// Track recycled tail offsets on T+2 before pwrite executes.
		var (
			prevNext        = g.index.NextOffset()
			recycledOffsets []uint64
		)

		g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
			for _, off := range offsets {
				if off < prevNext {
					recycledOffsets = append(recycledOffsets, off)
				}
			}

			return g.index.StageCommitPages(root, offsets, pages)
		}

		batch3, model3 := makeBatch(3)
		if err = s.write(batch3); err != nil {
			t.Fatal(err)
		}
		g.stageIndex = nil

		if len(recycledOffsets) == 0 {
			t.Fatal("expected T+2 to recycle unmapped tail pages")
		}

		// Every recycled offset had already been cached in round 1/2 or invalidated before pwrite;
		// reading round 3 must miss SIEVE (not serve stale round 1 bytes) and return round 3 data.
		loadMu.Lock()
		var prevLoadsOfRecycled = loads[recycledOffsets[0]]
		loadMu.Unlock()

		assertStoreContents(t, s, model3)
		_ = model2

		loadMu.Lock()
		var afterLoadsOfRecycled = loads[recycledOffsets[0]]
		loadMu.Unlock()
		if afterLoadsOfRecycled <= prevLoadsOfRecycled {
			t.Fatalf("recycled tail offset %d was not invalidated before reuse (loads before=%d, after=%d)",
				recycledOffsets[0], prevLoadsOfRecycled, afterLoadsOfRecycled)
		}
	})

	t.Run("concurrent tail SIEVE reads and recycling under -race", func(t *testing.T) {
		const (
			keyCount  = 240
			keyBytes  = 800
			batchSize = 200
			readers   = 8
			rounds    = 24
		)

		var (
			dir = t.TempDir()
			s   *Store
			err error
		)

		if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := s.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		var keys = make([][]byte, keyCount)
		var encodeVal = func(id int, seq uint32) []byte {
			var v = make([]byte, 48)
			v[0] = byte(id)
			v[1] = byte(id >> 8)
			v[2] = byte(seq)
			v[3] = byte(seq >> 8)
			for i := 4; i < len(v); i++ {
				v[i] = byte(id + int(seq))
			}

			return v
		}
		var verifyVal = func(id int, got []byte) bool {
			if len(got) != 48 || got[0] != byte(id) || got[1] != byte(id>>8) {
				return false
			}
			var wantFill = byte(id + int(uint16(got[2])|uint16(got[3])<<8))
			for i := 4; i < len(got); i++ {
				if got[i] != wantFill {
					return false
				}
			}

			return true
		}

		var seed = make([]tree.Mutation, keyCount)
		for i := range keyCount {
			var prefix = fmt.Sprintf("ts-%04d-", i)
			keys[i] = append([]byte(prefix), bytes.Repeat([]byte{'k'}, keyBytes-len(prefix))...)
			seed[i] = tree.Mutation{Key: keys[i], Value: encodeVal(i, 1)}
		}

		if err = s.write(seed); err != nil {
			t.Fatal(err)
		}

		// Force a tight SIEVE cache to maximize concurrent evictions, hits, misses, and invalidations.
		var (
			g             = s.live.Load().generation
			recycledCount atomic.Int64
		)

		g.pages = cache.NewCache(g.index.Read, 24)
		g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
			var next = g.index.NextOffset()
			for _, off := range offsets {
				if off < next {
					recycledCount.Add(1)
				}
			}

			return g.index.StageCommitPages(root, offsets, pages)
		}

		var (
			stop = make(chan struct{})
			wg   sync.WaitGroup
		)

		for r := range readers {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for step := 0; ; step++ {
					select {
					case <-stop:
						return
					default:
					}

					var idx = (id*29 + step*11) % keyCount
					var key = keys[idx]
					switch step % 3 {
					case 0:
						got, getErr := s.Get(key)
						if getErr != nil || !verifyVal(idx, got) {
							t.Errorf("Get(%d): err=%v, len=%d", idx, getErr, len(got))
							return
						}
					case 1:
						viewErr := s.viewRaw(frameBucketKey(rootBucketPrefix, key), func(val []byte) error {
							if !verifyVal(idx, val) {
								return fmt.Errorf("View(%d) corrupt payload", idx)
							}

							return nil
						})
						if viewErr != nil {
							t.Errorf("View(%d): %v", idx, viewErr)
							return
						}
					default:
						it, scanErr := s.Scan(key, nil)
						if scanErr != nil {
							t.Errorf("Scan(%d): %v", idx, scanErr)
							return
						}
						for n := 0; n < 4; n++ {
							var kv, vv = it.Next()
							if kv == nil {
								break
							}

							if len(vv) != 48 || len(kv) != keyBytes {
								t.Errorf("Scan(%d) invalid lengths k=%d v=%d", idx, len(kv), len(vv))
								_ = it.Close()
								return
							}
						}

						if closeErr := errors.Join(it.Err(), it.Close()); closeErr != nil {
							t.Errorf("Scan close: %v", closeErr)
							return
						}
					}
				}
			}(r)
		}

		for seq := uint32(2); seq <= rounds+1; seq++ {
			var batch = make([]tree.Mutation, batchSize)
			for j := range batchSize {
				var idx = (int(seq)*37 + j) % keyCount
				batch[j] = tree.Mutation{Key: keys[idx], Value: encodeVal(idx, seq)}
			}

			if writeErr := s.write(batch); writeErr != nil {
				close(stop)
				wg.Wait()
				t.Fatal(writeErr)
			}
		}

		close(stop)
		wg.Wait()
		g.stageIndex = nil

		if recycledCount.Load() == 0 {
			t.Fatal("expected concurrent tail test to recycle tail pages")
		}
		if bytesCount := g.index.Metadata().PageCount * disk.PageSize; bytesCount >= 4<<20 {
			t.Fatalf("index grew past unmapped tail: %d bytes", bytesCount)
		}
		if _, mapped := g.index.ReadMapped(disk.DataStart); mapped {
			t.Fatal("expected index to remain completely in unmapped tail")
		}
		for i := range keyCount {
			got, getErr := s.Get(keys[i])
			if getErr != nil || !verifyVal(i, got) {
				t.Fatalf("final Get(%d): err=%v, len=%d", i, getErr, len(got))
			}
		}
	})
}

func copyGenerationStoreSnapshot(srcDir, dstDir string) (err error) {
	var manifestBytes []byte
	if manifestBytes, err = os.ReadFile(filepath.Join(srcDir, currentFile)); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dstDir, currentFile), manifestBytes, 0o600); err != nil {
		return err
	}

	var genName = string(bytes.TrimSpace(manifestBytes))
	var srcGen = filepath.Join(srcDir, genName)
	var dstGen = filepath.Join(dstDir, genName)
	if err = os.MkdirAll(dstGen, 0o700); err != nil {
		return err
	}

	for _, name := range []string{indexFile, valueFile} {
		var data []byte
		if data, err = os.ReadFile(filepath.Join(srcGen, name)); err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(dstGen, name), data, 0o600); err != nil {
			return err
		}
	}

	return nil
}

func Test_generation_commitValueLogOnly(t *testing.T) {
	var (
		errWrite = errors.New("injected valuelog write error")
		errSync  = errors.New("injected valuelog sync error")
	)

	var setupGen = func(t *testing.T) (g *generation, edit tree.Editor, batch valuelog.Batch) {
		t.Helper()
		var err error
		if g, err = createDetachedGeneration(t.TempDir(), SyncFull); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if discardErr := g.discard(); discardErr != nil {
				t.Error(discardErr)
			}
		})

		edit.Reset(g.read, g.index.Metadata().Root)
		if err = edit.Apply(tree.Mutation{Key: []byte("k"), Ref: valuelog.Ref{Offset: 0, Length: 128}, HasRef: true}); err != nil {
			t.Fatal(err)
		}
		if err = edit.Apply(tree.Mutation{Key: []byte("k"), Remove: true}); err != nil {
			t.Fatal(err)
		}

		batch.Reset(g.values)
		return g, edit, batch
	}

	t.Run("success", func(t *testing.T) {
		var g, edit, batch = setupGen(t)
		var root, err = g.commit(&edit, &batch)
		if err != nil || root != 0 {
			t.Fatalf("commit value-log-only = (%d, %v), want (0, nil)", root, err)
		}
	})

	t.Run("batch_flush_error", func(t *testing.T) {
		var g, edit, batch = setupGen(t)
		if _, err := batch.Append([]byte("ext"), bytes.Repeat([]byte{'v'}, 128)); err != nil {
			t.Fatal(err)
		}

		g.values.SetFaultHooks(func(uint64, []byte) (int, error) {
			return 0, errWrite
		}, nil)

		if _, err := g.commit(&edit, &batch); !errors.Is(err, errWrite) {
			t.Fatalf("commit value-log-only flush error = %v, want %v", err, errWrite)
		}
	})

	t.Run("sync_error", func(t *testing.T) {
		var g, edit, batch = setupGen(t)
		g.syncValues = func() error {
			return errSync
		}

		if _, err := g.commit(&edit, &batch); !errors.Is(err, errSync) {
			t.Fatalf("commit value-log-only sync error = %v, want %v", err, errSync)
		}
	})
}

func Test_generation_flushAndPackErrors(t *testing.T) {
	var (
		s        = openTestStore(t, t.TempDir())
		errWrite = errors.New("injected parallel valuelog write error")
		muts     = make([]tree.Mutation, 24)
	)

	for i := range muts {
		var prefix = fmt.Sprintf("par-%03d-", i)
		var key = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 1600-len(prefix))...)
		muts[i] = tree.Mutation{Key: key, Value: bytes.Repeat([]byte{byte(i + 1)}, 256)}
	}

	var g = s.live.Load().generation
	g.values.SetFaultHooks(func(uint64, []byte) (int, error) {
		return 0, errWrite
	}, nil)

	if err := s.write(muts); !errors.Is(err, errWrite) {
		t.Fatalf("parallel flushAndPack error = %v, want %v", err, errWrite)
	}
	g.values.SetFaultHooks(nil, nil)
}

func Test_generation_rebuildErrorsAndClosing(t *testing.T) {
	var seedStore = func(t *testing.T, count int, valSize int) (s *Store, c *Cursor) {
		t.Helper()
		s = openTestStoreWithOptions(t, t.TempDir(), Options{SyncMode: SyncNone})
		var muts = make([]tree.Mutation, count)
		for i := range count {
			muts[i] = tree.Mutation{
				Key:   []byte(fmt.Sprintf("rb-%04d", i)),
				Value: bytes.Repeat([]byte{byte(i + 1)}, valSize),
			}
		}

		if err := s.write(muts); err != nil {
			t.Fatal(err)
		}

		var err error
		if c, err = s.Scan(nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = c.Close()
		})
		return s, c
	}

	var makeDetached = func(t *testing.T) (dst *generation) {
		t.Helper()
		var err error
		if dst, err = createDetachedGeneration(t.TempDir(), SyncNone); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = dst.discard()
		})
		return dst
	}

	t.Run("closing_mid_iteration", func(t *testing.T) {
		var _, it = seedStore(t, 300, 32)
		var dst = makeDetached(t)
		var closing atomic.Bool
		closing.Store(true)

		if _, err := dst.rebuild(it, &closing); !errors.Is(err, ErrClosed) {
			t.Fatalf("rebuild mid-iteration closing = %v, want ErrClosed", err)
		}
	})

	t.Run("closing_after_loop", func(t *testing.T) {
		var _, it = seedStore(t, 5, 32)
		var dst = makeDetached(t)
		var closing atomic.Bool
		closing.Store(true)

		if _, err := dst.rebuild(it, &closing); !errors.Is(err, ErrClosed) {
			t.Fatalf("rebuild post-loop closing = %v, want ErrClosed", err)
		}
	})

	t.Run("builder_finish_error", func(t *testing.T) {
		var _, it = seedStore(t, 4, 32)
		var dst = makeDetached(t)
		var errWrite = errors.New("index WritePages fault")
		dst.index.SetFaultHooks(func(uint64, []byte) error {
			return errWrite
		}, nil, nil)

		if _, err := dst.rebuild(it, nil); !errors.Is(err, errWrite) {
			t.Fatalf("rebuild builder.Finish error = %v, want %v", err, errWrite)
		}
	})

	t.Run("batch_flush_error", func(t *testing.T) {
		var _, it = seedStore(t, 2, 256)
		var dst = makeDetached(t)
		var errFlush = errors.New("values flush fault")
		dst.values.SetFaultHooks(func(uint64, []byte) (int, error) {
			return 0, errFlush
		}, nil)

		if _, err := dst.rebuild(it, nil); !errors.Is(err, errFlush) {
			t.Fatalf("rebuild batch.Flush error = %v, want %v", err, errFlush)
		}
	})

	t.Run("values_sync_error", func(t *testing.T) {
		var _, it = seedStore(t, 2, 256)
		var dst = makeDetached(t)
		var errSync = errors.New("values sync fault")
		dst.values.SetFaultHooks(nil, func() error {
			return errSync
		})

		if _, err := dst.rebuild(it, nil); !errors.Is(err, errSync) {
			t.Fatalf("rebuild values.Sync error = %v, want %v", err, errSync)
		}
	})

	t.Run("commit_built_error", func(t *testing.T) {
		var _, it = seedStore(t, 2, 32)
		var dst = makeDetached(t)
		var errCommit = errors.New("commit built blocked")
		dst.index.BlockWrites(errCommit)

		if _, err := dst.rebuild(it, nil); !errors.Is(err, errCommit) {
			t.Fatalf("rebuild CommitBuilt error = %v, want %v", err, errCommit)
		}
	})
}

func Test_generation_publishAndDrainErrors(t *testing.T) {
	t.Run("drain_epochs_reclaim_error", func(t *testing.T) {
		var g, err = createDetachedGeneration(t.TempDir(), SyncNone)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = g.discard()
		}()

		var prev, _ = g.rotateEpoch([]uint64{0})
		if err = prev.retire(); err != nil {
			t.Fatal(err)
		}
		if err = g.drainEpochs(); err == nil {
			t.Fatal("drainEpochs with invalid retired page offset = nil, want error")
		}
	})

	t.Run("publish_and_manifest_errors", func(t *testing.T) {
		var dir = t.TempDir()
		var g, err = createDetachedGeneration(dir, SyncNone)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = g.retire()
		}()

		// Missing manifest temp file fails publishManifest and publish (rename).
		var missingManifest = filepath.Join(dir, ".current-missing")
		var renamed bool
		if renamed, err = g.publishManifest(missingManifest); renamed || err == nil {
			t.Fatalf("publishManifest(missing) = (%t, %v), want (false, err)", renamed, err)
		}

		// Removing generation dir makes preparePublish fail on syncDirectory(g.dir).
		if err = os.RemoveAll(g.dir); err != nil {
			t.Fatal(err)
		}
		if renamed, err = g.publish(); renamed || err == nil {
			t.Fatalf("publish() on removed generation dir = (%t, %v), want (false, err)", renamed, err)
		}
	})
}
