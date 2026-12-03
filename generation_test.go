package kura

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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
