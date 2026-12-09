package kura

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_BackupToDir_EmptyAndPopulated(t *testing.T) {
	var (
		srcDir = filepath.Join(t.TempDir(), "src")
		s      = openTestStoreWithOptions(t, srcDir, Options{SyncMode: SyncNone})
	)

	// Empty store backup.
	var emptyBackupDir = filepath.Join(t.TempDir(), "backup-empty")
	if err := s.BackupToDir(emptyBackupDir); err != nil {
		t.Fatalf("BackupToDir empty store: %v", err)
	}

	var emptyRestored = openTestStoreWithOptions(t, emptyBackupDir, Options{VerifyValueChecksum: true})
	var it, err = emptyRestored.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if k, _ := it.Next(); k != nil {
		t.Fatalf("empty backup unexpectedly contained key %q", it.Key())
	}

	if err = it.Err(); err != nil {
		t.Fatalf("empty backup scan err: %v", err)
	}
	if err = emptyRestored.Close(); err != nil {
		t.Fatal(err)
	}

	// Populated store with inline and external values.
	var want = map[string][]byte{
		"empty":    {},
		"inline-a": []byte("alpha"),
		"inline-b": bytes.Repeat([]byte{'b'}, valuelog.InlineLimit),
		"ext-a":    bytes.Repeat([]byte{'x'}, valuelog.InlineLimit+1),
		"ext-b":    bytes.Repeat([]byte{'y'}, 16<<10),
	}

	var b = NewBatch()
	for k, v := range want {
		b.Put([]byte(k), v)
	}

	if err = s.Apply(b); err != nil {
		t.Fatal(err)
	}

	var popBackupDir = filepath.Join(t.TempDir(), "nested", "backup-populated")
	if err = s.BackupToDir(popBackupDir); err != nil {
		t.Fatalf("BackupToDir populated store: %v", err)
	}

	var restored = openTestStoreWithOptions(t, popBackupDir, Options{VerifyValueChecksum: true})
	for k, v := range want {
		assertStoreValue(t, restored, []byte(k), v)
	}

	if err = restored.Put([]byte("after-restore"), []byte("ok")); err != nil {
		t.Fatalf("write to restored backup failed: %v", err)
	}
	assertStoreValue(t, restored, []byte("after-restore"), []byte("ok"))
}

func Test_Store_BackupToDir_ConcurrentWritesAndCompact(t *testing.T) {
	const (
		groupSize   = 10
		backupCount = 8
	)

	var (
		srcDir = filepath.Join(t.TempDir(), "src")
		s      = openTestStoreWithOptions(t, srcDir, Options{SyncMode: SyncNone})
		stop   atomic.Bool
		wg     sync.WaitGroup
		errCh  = make(chan error, 4)
	)

	// Concurrent atomic batch writer updating all keys in the group together.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var (
			b   = NewBatch()
			gen = 1
		)

		for !stop.Load() {
			b.Reset()
			var (
				tag     = fmt.Sprintf("gen-%06d:", gen)
				payload = append([]byte(tag), bytes.Repeat([]byte{byte('a' + (gen % 26))}, valuelog.InlineLimit+64)...)
			)

			for i := range groupSize {
				var key = []byte(fmt.Sprintf("group-%02d", i))
				switch i % 2 {
				case 0:
					b.Put(key, []byte(tag))
				default:
					b.Put(key, payload)
				}
			}

			if err := s.Apply(b); err != nil {
				errCh <- fmt.Errorf("apply gen %d: %w", gen, err)
				return
			}
			gen++
		}
	}()

	// Concurrent compactor running alongside backups.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			if err := s.Compact(); err != nil {
				errCh <- fmt.Errorf("compact: %w", err)
				return
			}
		}
	}()

	var backupDirs = make([]string, backupCount)
	for i := range backupCount {
		backupDirs[i] = filepath.Join(t.TempDir(), fmt.Sprintf("backup-%02d", i))
		if err := s.BackupToDir(backupDirs[i]); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("BackupToDir %d failed: %v", i, err)
		}
	}

	stop.Store(true)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}

	// Verify every backup is self-consistent with zero torn batches.
	for i, dir := range backupDirs {
		var restored = openTestStoreWithOptions(t, dir, Options{VerifyValueChecksum: true})
		var (
			seenTag string
			missing int
		)

		for k := range groupSize {
			var (
				key = []byte(fmt.Sprintf("group-%02d", k))
				val []byte
				err error
			)

			val, err = restored.Get(key)
			switch {
			case errors.Is(err, ErrNotFound):
				missing++
			case err != nil:
				t.Fatalf("backup %d get %q: %v", i, key, err)
			default:
				var idx = bytes.IndexByte(val, ':')
				if idx <= 0 {
					t.Fatalf("backup %d key %q malformed value %q", i, key, val)
				}
				var tag = string(val[:idx+1])
				if seenTag == "" {
					seenTag = tag
				}
				if tag != seenTag {
					t.Fatalf("backup %d torn batch: key %q has %q, want %q", i, key, tag, seenTag)
				}
			}
		}

		if missing != 0 && missing != groupSize {
			t.Fatalf("backup %d partial batch: missing %d of %d keys", i, missing, groupSize)
		}
		if err := restored.Close(); err != nil {
			t.Fatalf("close restored backup %d: %v", i, err)
		}
	}
}

func Test_Store_BackupToDir_ChecksumScrubbing(t *testing.T) {
	var (
		srcDir = filepath.Join(t.TempDir(), "src")
		s      = openTestStoreWithOptions(t, srcDir, Options{
			VerifyValueChecksum: false,
			SyncMode:            SyncFull,
		})
	)

	var extVal = bytes.Repeat([]byte{'z'}, valuelog.InlineLimit+128)
	if err := s.Put([]byte("corrupt-key"), extVal); err != nil {
		t.Fatal(err)
	}

	// Locate the active generation's values.log and flip a byte in the payload.
	var manifestBytes, err = os.ReadFile(filepath.Join(srcDir, currentFile))
	if err != nil {
		t.Fatal(err)
	}

	var (
		genName    = strings.TrimSpace(string(manifestBytes))
		valLogPath = filepath.Join(srcDir, genName, valueFile)
		data       []byte
	)

	if data, err = os.ReadFile(valLogPath); err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("expected non-empty values.log")
	}

	data[len(data)-1] ^= 0xff
	if err = os.WriteFile(valLogPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	var dstDir = filepath.Join(t.TempDir(), "backup-corrupt")
	err = s.BackupToDir(dstDir)
	if !errors.Is(err, valuelog.ErrInvalidRecord) {
		t.Fatalf("BackupToDir on corrupted value log = %v, want %v", err, valuelog.ErrInvalidRecord)
	}

	// Verify failed backup cleaned up its files inside dstDir.
	var entries []os.DirEntry
	if entries, err = os.ReadDir(dstDir); err != nil {
		t.Fatalf("ReadDir after failed backup: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed backup left %d entries in %q, want 0", len(entries), dstDir)
	}
}

func Test_Store_BackupToDir_Errors(t *testing.T) {
	var (
		srcDir = filepath.Join(t.TempDir(), "src")
		s      = openTestStore(t, srcDir)
	)

	// Empty dstDir.
	if err := s.BackupToDir(""); err == nil {
		t.Fatal("BackupToDir(\"\") = nil, want error")
	}

	// Non-empty dstDir must fail without clobbering existing files.
	var (
		nonEmptyDir  = t.TempDir()
		sentinelPath = filepath.Join(nonEmptyDir, "keep.txt")
		sentinelBody = []byte("do-not-clobber")
	)

	if err := os.WriteFile(sentinelPath, sentinelBody, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.BackupToDir(nonEmptyDir); err == nil {
		t.Fatal("BackupToDir on non-empty dir = nil, want error")
	}

	var got, err = os.ReadFile(sentinelPath)
	if err != nil {
		t.Fatalf("sentinel file removed or unreadable: %v", err)
	}
	if !bytes.Equal(got, sentinelBody) {
		t.Fatalf("sentinel file modified: got %q, want %q", got, sentinelBody)
	}

	// Closed store must return ErrClosed.
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = s.BackupToDir(filepath.Join(t.TempDir(), "closed-backup")); !errors.Is(err, ErrClosed) {
		t.Fatalf("BackupToDir on closed store = %v, want ErrClosed", err)
	}
}
