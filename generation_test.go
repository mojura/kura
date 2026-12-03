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
			var size = uint64(valuelog.HeaderSize + len("original") + len(value) + partialLogBytes)
			if mode == "Retry" {
				size += uint64(valuelog.HeaderSize + len("next") + len(value))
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
	if size := g.values.Size(); size != logLimit+uint64(valuelog.HeaderSize+len(next)+len(value)) {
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

	g.stageIndex = func(root uint64, pages []byte) (disk.PendingCommit, error) {
		close(indexEntered)
		select {
		case <-valuesEntered:
		case <-time.After(5 * time.Second):
			return disk.PendingCommit{}, errors.New("index.StageCommit did not overlap concurrently with values.Sync")
		}

		return g.index.StageCommit(root, pages)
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

			g.stageIndex = func(root uint64, pages []byte) (disk.PendingCommit, error) {
				if len(pages) != 0 {
					if writeErr := g.index.WritePages(g.index.NextOffset(), pages); writeErr != nil {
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

	g, err := newGeneration(t.TempDir(), true)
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
	if !g.closed.Load() || g.refCount() != 0 || g.remainingShards.Load() != 0 {
		t.Fatalf("final state: closed=%t, refs=%d, remaining=%d",
			g.closed.Load(), g.refCount(), g.remainingShards.Load())
	}

	// Concurrent retain/release racing with retire must never leak or double-close.
	for range 16 {
		cg, openErr := newGeneration(t.TempDir(), true)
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

		if !cg.closed.Load() || cg.refCount() != 0 || cg.remainingShards.Load() != 0 {
			t.Fatalf("concurrent retire final state: closed=%t, refs=%d, remaining=%d",
				cg.closed.Load(), cg.refCount(), cg.remainingShards.Load())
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
					readErr := s.View(key, func(val []byte) error {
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
						var steps int
						for steps < 4 && it.Next() {
							var kv, vv = it.KeyView(), it.ValueView()
							if !bytes.Equal(vv, want[string(kv)]) {
								t.Errorf("Scan(%q) mismatch", kv)
								_ = it.Close()
								return
							}
							steps++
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
		if !g.retired.Load() || !g.closed.Load() || g.refCount() != 0 || g.remainingShards.Load() != 0 {
			t.Fatalf("generation %d leaked: retired=%t, closed=%t, refs=%d, remaining=%d",
				i, g.retired.Load(), g.closed.Load(), g.refCount(), g.remainingShards.Load())
		}
	}
}
