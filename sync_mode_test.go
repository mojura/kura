package kura

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
)

func Test_Store_SyncMode_DefaultIsSyncFull(t *testing.T) {
	var opts Options
	if opts.SyncMode != SyncFull {
		t.Fatalf("default Options.SyncMode = %d, want SyncFull (%d)", opts.SyncMode, SyncFull)
	}

	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	if s.syncMode != SyncFull {
		t.Fatalf("Store.syncMode = %d, want SyncFull (%d)", s.syncMode, SyncFull)
	}
	if s.live.Load().generation.syncMode != SyncFull {
		t.Fatalf("generation.syncMode = %d, want SyncFull (%d)", s.live.Load().generation.syncMode, SyncFull)
	}
}

func Test_Store_SyncMode_Invalid(t *testing.T) {
	var dir = filepath.Join(t.TempDir(), "invalid-mode-store")
	s, err := NewStoreWithOptions(dir, Options{SyncMode: SyncMode(99)})
	if !errors.Is(err, ErrInvalidSyncMode) {
		t.Fatalf("NewStoreWithOptions error = %v, want %v", err, ErrInvalidSyncMode)
	}
	if s != nil {
		t.Fatal("expected nil store on invalid SyncMode")
	}
	if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected invalid SyncMode not to create store directory, stat err = %v", statErr)
	}
}

func Test_Store_SyncMode_RoundTripAndReopen(t *testing.T) {
	var modes = []struct {
		name string
		mode SyncMode
	}{
		{name: "SyncFull", mode: SyncFull},
		{name: "SyncNormal", mode: SyncNormal},
		{name: "SyncNone", mode: SyncNone},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			var (
				dir    = t.TempDir()
				inline = []byte("inline-value")
				ext1   = bytes.Repeat([]byte{0x31}, 512)
				ext2   = bytes.Repeat([]byte{0x32}, 1024)
			)

			s, err := NewStoreWithOptions(dir, Options{SyncMode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}

			if err = s.Put([]byte("k-inline"), inline); err != nil {
				t.Fatal(err)
			}
			if err = s.Put([]byte("k-ext"), ext1); err != nil {
				t.Fatal(err)
			}
			if err = s.Put([]byte("k-del"), ext2); err != nil {
				t.Fatal(err)
			}
			if err = s.Delete([]byte("k-del")); err != nil {
				t.Fatal(err)
			}
			if err = s.Put([]byte("k-ext"), ext2); err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := NewStoreWithOptions(dir, Options{
				VerifyValueChecksum: true,
				SyncMode:            tc.mode,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := reopened.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})

			var want = map[string][]byte{
				"k-inline": inline,
				"k-ext":    ext2,
			}

			assertStoreContents(t, reopened, want)

			if err = reopened.Put([]byte("k-after"), ext1); err != nil {
				t.Fatal(err)
			}
			want["k-after"] = ext1
			assertStoreContents(t, reopened, want)
		})
	}
}

func Test_Store_SyncMode_Compact(t *testing.T) {
	var modes = []struct {
		name string
		mode SyncMode
	}{
		{name: "SyncFull", mode: SyncFull},
		{name: "SyncNormal", mode: SyncNormal},
		{name: "SyncNone", mode: SyncNone},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			var (
				dir    = t.TempDir()
				inline = []byte("compact-inline")
				ext    = bytes.Repeat([]byte{0x42}, 512)
				stale  = bytes.Repeat([]byte{0x43}, 512)
			)

			s, err := NewStoreWithOptions(dir, Options{SyncMode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}

			if err = s.Put([]byte("keep-inline"), inline); err != nil {
				t.Fatal(err)
			}
			if err = s.Put([]byte("keep-ext"), ext); err != nil {
				t.Fatal(err)
			}
			if err = s.Put([]byte("drop"), stale); err != nil {
				t.Fatal(err)
			}
			if err = s.Delete([]byte("drop")); err != nil {
				t.Fatal(err)
			}

			if err = s.Compact(); err != nil {
				t.Fatal(err)
			}
			if got := s.live.Load().generation.syncMode; got != tc.mode {
				t.Fatalf("compacted generation syncMode = %d, want %d", got, tc.mode)
			}

			var want = map[string][]byte{
				"keep-inline": inline,
				"keep-ext":    ext,
			}

			assertStoreContents(t, s, want)
			if err = s.Close(); err != nil {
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

			assertStoreContents(t, reopened, want)
		})
	}
}

func Test_Store_SyncMode_OrderingBarrier(t *testing.T) {
	var modes = []struct {
		name string
		mode SyncMode
	}{
		{name: "SyncFull", mode: SyncFull},
		{name: "SyncNormal", mode: SyncNormal},
		{name: "SyncNone", mode: SyncNone},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			var (
				dir          = t.TempDir()
				errStageFail = errors.New("injected stage failure")
				initialVal   = bytes.Repeat([]byte{0x51}, 512)
				nextVal      = bytes.Repeat([]byte{0x52}, 512)
			)

			s, err := NewStoreWithOptions(dir, Options{SyncMode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := s.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})

			if err = s.Put([]byte("k1"), initialVal); err != nil {
				t.Fatal(err)
			}

			var (
				before          = s.live.Load()
				g               = before.generation
				wantSuperblocks = readGenerationSuperblocks(t, g.dir)
				staged          bool
			)

			g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
				staged = true
				// Superblocks must not be updated before StageCommit completes.
				if got := readGenerationSuperblocks(t, g.dir); !bytes.Equal(got, wantSuperblocks) {
					return disk.PendingCommit{}, errors.New("superblock modified before StageCommit completed")
				}
				return disk.PendingCommit{}, errStageFail
			}

			err = s.write([]tree.Mutation{{Key: []byte("k2"), Value: nextVal}})
			if !errors.Is(err, errStageFail) {
				t.Fatalf("write error = %v, want %v", err, errStageFail)
			}
			if !staged {
				t.Fatal("expected StageCommit to execute")
			}
			if s.live.Load() != before {
				t.Fatal("failed StageCommit updated live snapshot")
			}
			if got := readGenerationSuperblocks(t, g.dir); !bytes.Equal(got, wantSuperblocks) {
				t.Fatal("failed StageCommit modified superblocks on disk")
			}

			assertStoreContents(t, s, map[string][]byte{"k1": initialVal})
		})
	}
}
