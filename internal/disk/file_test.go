package disk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func Test_NewFile_preservesExistingIndex(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "index")
	var original = []byte("existing index")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}

	if d, err := NewFile(path, true); !errors.Is(err, os.ErrExist) {
		if d != nil {
			closeTestDisk(t, d)
		}
		t.Fatalf("create existing index: %v, want %v", err, os.ErrExist)
	}

	var data []byte
	var err error
	if data, err = os.ReadFile(path); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("existing index contents = %q, error = %v", data, err)
	}
}

func Test_File_Commit(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "index")
	d := openTestDisk(t, path, true)
	if d.meta != (Metadata{PageCount: 2}) || d.nextOffset != DataStart {
		t.Fatalf("initial metadata = %+v, next page = %d", d.meta, d.nextOffset)
	}

	var pages [2 * PageSize]byte
	pages[0] = 11
	pages[PageSize] = 22
	if err := d.Commit(DataStart, pages[:]); err != nil {
		t.Fatal(err)
	}

	var latest = d.nextOffset
	pages[0] = 33
	if err := d.Commit(latest, pages[:PageSize]); err != nil {
		t.Fatal(err)
	}

	if d.metaOffset != 0 {
		t.Fatalf("superblock offset after two commits = %d, want 0", d.metaOffset)
	}

	closeTestDisk(t, d)
	d = openTestDisk(t, path, false)
	defer closeTestDisk(t, d)
	if d.meta != (Metadata{TxID: 2, Root: latest, PageCount: 5}) {
		t.Fatalf("recovered metadata = %+v", d.meta)
	}

	for i, want := range []byte{11, 22, 33} {
		p, err := d.Read(uint64(DataStart + i*PageSize))
		if err != nil {
			t.Fatal(err)
		}

		if p[0] != want {
			t.Errorf("page %d begins with %d, want %d", i, p[0], want)
		}
	}
}

func Test_File_recover(t *testing.T) {
	var tests = []struct {
		name       string
		damage     []byte
		damageAt   int64
		older      bool
		truncateTo int64
		wantTxID   uint64
	}{
		{name: "both valid", wantTxID: 2},
		{name: "damaged checksum", damage: make([]byte, 4), damageAt: 32, wantTxID: 1},
		{name: "torn update", damage: []byte(metaMagic + "\x03\x00\x00\x00"), older: true, wantTxID: 2},
		{name: "new root page truncated", truncateTo: DataStart + PageSize + 1, wantTxID: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(subtest *testing.T) {
			var path = filepath.Join(subtest.TempDir(), "index")
			d := openTestDisk(subtest, path, true)
			var pages [PageSize]byte
			if err := d.Commit(d.nextOffset, pages[:]); err != nil {
				subtest.Fatal(err)
			}

			if err := d.Commit(d.nextOffset, pages[:]); err != nil {
				subtest.Fatal(err)
			}

			if tt.damage != nil {
				var offset = d.metaOffset
				if tt.older {
					offset = PageSize - offset
				}

				if _, err := d.file.WriteAt(tt.damage, int64(offset)+tt.damageAt); err != nil {
					subtest.Fatal(err)
				}
			}

			if tt.truncateTo != 0 {
				if err := d.file.Truncate(tt.truncateTo); err != nil {
					subtest.Fatal(err)
				}
			}

			closeTestDisk(subtest, d)
			d = openTestDisk(subtest, path, false)
			defer closeTestDisk(subtest, d)
			var root = DataStart + (tt.wantTxID-1)*PageSize
			if d.meta.TxID != tt.wantTxID || d.meta.Root != root {
				subtest.Fatalf("recovered metadata = %+v, want TxID %d, root %d", d.meta, tt.wantTxID, root)
			}

			if d.nextOffset != DataStart+2*PageSize {
				subtest.Fatalf("next page offset = %d, want %d", d.nextOffset, DataStart+2*PageSize)
			}
		})
	}
}

func Test_File_rejectsInvalidSuperblocks(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "index")
	if err := os.WriteFile(path, make([]byte, DataStart), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := NewFile(path, false); !errors.Is(err, errInvalidSuperblocks) {
		t.Fatalf("newDisk error = %v, want %v", err, errInvalidSuperblocks)
	}
}

func Test_File_formatVersionGuard(t *testing.T) {
	type testcase struct {
		name        string
		slot0Magic  string
		slot1Magic  string
		keepValid0  bool
		keepValid1  bool
		wantErr     error
		wantContain string
		wantTxID    uint64
	}

	var tests = []testcase{
		{
			name:        "older format KURA0001",
			slot0Magic:  "KURA0001",
			slot1Magic:  "KURA0001",
			wantErr:     ErrUnsupportedFormatVersion,
			wantContain: "KURA0001",
		},
		{
			name:        "future format KURA0003",
			slot0Magic:  "KURA0003",
			slot1Magic:  "KURA0003",
			wantErr:     ErrUnsupportedFormatVersion,
			wantContain: "KURA0003",
		},
		{
			name:        "unsupported magic in slot 1 only",
			slot0Magic:  "\x00\x00\x00\x00\x00\x00\x00\x00",
			slot1Magic:  "KURA0001",
			wantErr:     ErrUnsupportedFormatVersion,
			wantContain: "KURA0001",
		},
		{
			name:       "garbage bytes",
			slot0Magic: "GARBAGE!",
			slot1Magic: "GARBAGE!",
			wantErr:    errInvalidSuperblocks,
		},
		{
			name:       "non-digit KURA prefix",
			slot0Magic: "KURAxxxx",
			slot1Magic: "KURAxxxx",
			wantErr:    errInvalidSuperblocks,
		},
		{
			name:       "zero bytes",
			slot0Magic: "\x00\x00\x00\x00\x00\x00\x00\x00",
			slot1Magic: "\x00\x00\x00\x00\x00\x00\x00\x00",
			wantErr:    errInvalidSuperblocks,
		},
		{
			name:       "valid slot 0 with mismatched slot 1",
			keepValid0: true,
			slot1Magic: "KURA0001",
			wantTxID:   2,
		},
		{
			name:       "mismatched slot 0 with valid slot 1",
			slot0Magic: "KURA0003",
			keepValid1: true,
			wantTxID:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var path = filepath.Join(t.TempDir(), "index")
			d := openTestDisk(t, path, true)
			var page [PageSize]byte
			if err := d.Commit(d.nextOffset, page[:]); err != nil {
				t.Fatal(err)
			}
			if err := d.Commit(d.nextOffset, page[:]); err != nil {
				t.Fatal(err)
			}

			if !tt.keepValid0 {
				if _, err := d.file.WriteAt([]byte(tt.slot0Magic), 0); err != nil {
					t.Fatal(err)
				}
			}
			if !tt.keepValid1 {
				if _, err := d.file.WriteAt([]byte(tt.slot1Magic), PageSize); err != nil {
					t.Fatal(err)
				}
			}

			closeTestDisk(t, d)

			reopened, err := NewFile(path, false)
			if tt.wantErr != nil {
				if reopened != nil {
					closeTestDisk(t, reopened)
				}
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("NewFile error = %v, want %v", err, tt.wantErr)
				}
				if tt.wantContain != "" && !strings.Contains(err.Error(), tt.wantContain) {
					t.Fatalf("NewFile error = %q, want substring %q", err.Error(), tt.wantContain)
				}
				return
			}

			if err != nil {
				t.Fatalf("NewFile unexpected error: %v", err)
			}
			defer closeTestDisk(t, reopened)
			if reopened.Metadata().TxID != tt.wantTxID {
				t.Fatalf("recovered TxID = %d, want %d", reopened.Metadata().TxID, tt.wantTxID)
			}
		})
	}
}

func Test_File_CommitAfterPartialTail(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "index")
	d := openTestDisk(t, path, true)
	if _, err := d.file.WriteAt([]byte{42}, DataStart); err != nil {
		t.Fatal(err)
	}

	closeTestDisk(t, d)
	d = openTestDisk(t, path, false)
	if err := d.Commit(0, nil); err != nil {
		t.Fatal(err)
	}

	closeTestDisk(t, d)
	d = openTestDisk(t, path, false)
	defer closeTestDisk(t, d)
	if d.meta != (Metadata{TxID: 1, PageCount: 2}) || d.nextOffset != DataStart+PageSize {
		t.Fatalf("recovered metadata = %+v, next page = %d", d.meta, d.nextOffset)
	}

	var p Page
	p[0] = 99
	if err := d.Commit(d.nextOffset, p[:]); err != nil {
		t.Fatal(err)
	}

	orphan, err := d.Read(DataStart)
	if err != nil {
		t.Fatal(err)
	}

	if orphan[0] != 42 {
		t.Fatalf("orphan tail begins with %d, want 42", orphan[0])
	}
}

func Test_File_rejectsInvalidOffsets(t *testing.T) {
	d := openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
	defer closeTestDisk(t, d)
	for _, offset := range []uint64{0, PageSize, DataStart + 1, ^uint64(0)} {
		if _, err := d.Read(offset); !errors.Is(err, errInvalidPageOffset) {
			t.Errorf("read(%d) error = %v, want %v", offset, err, errInvalidPageOffset)
		}
	}

	if _, err := d.Read(DataStart); !errors.Is(err, io.EOF) {
		t.Errorf("read beyond EOF error = %v, want %v", err, io.EOF)
	}

	var p Page
	if err := d.Commit(DataStart, p[:3]); !errors.Is(err, ErrInvalidCommit) {
		t.Errorf("commit partial page error = %v, want %v", err, ErrInvalidCommit)
	}

	if err := d.Commit(DataStart+PageSize, p[:]); !errors.Is(err, ErrInvalidCommit) {
		t.Errorf("commit out-of-bounds root error = %v, want %v", err, ErrInvalidCommit)
	}
}

func Test_File_SegmentedMmapBoundaries(t *testing.T) {
	var (
		path   = filepath.Join(t.TempDir(), "index")
		d      = openTestDisk(t, path, true)
		closed bool
	)

	t.Cleanup(func() {
		if !closed {
			closeTestDisk(t, d)
		}
	})

	if segmentCount(d) != 0 {
		t.Fatalf("initial mapped segments = %d, want 0", segmentCount(d))
	}

	// Grow to 1 page short of segment 0 boundary (4 MiB - 4 KiB).
	commitPagesTo(t, d, segmentSize-PageSize)
	if segmentCount(d) != 0 {
		t.Fatalf("mapped segments before 4 MiB = %d, want 0", segmentCount(d))
	}
	assertDiskPage(t, d, DataStart, false)
	assertDiskPage(t, d, segmentSize-2*PageSize, false)

	// Commit the page at pageID 1023 (4 MiB - 4 KiB), completing segment 0.
	commitPagesTo(t, d, segmentSize)
	if segmentCount(d) != 1 {
		t.Fatalf("mapped segments at 4 MiB = %d, want 1", segmentCount(d))
	}

	// Superblock pages must never be exposed through ReadMapped or Read.
	for _, sbOffset := range []uint64{0, PageSize} {
		if _, ok := d.ReadMapped(sbOffset); ok {
			t.Fatalf("ReadMapped(%d) exposed superblock page", sbOffset)
		}
		if _, err := d.Read(sbOffset); !errors.Is(err, errInvalidPageOffset) {
			t.Fatalf("Read(%d) error = %v, want %v", sbOffset, err, errInvalidPageOffset)
		}
	}

	assertDiskPage(t, d, DataStart, true)
	assertDiskPage(t, d, segmentSize-PageSize, true)

	// Write pageID 1024 at 4 MiB (start of segment 1): unmapped tail.
	commitPagesTo(t, d, segmentSize+PageSize)
	if segmentCount(d) != 1 {
		t.Fatalf("mapped segments with segment 1 tail = %d, want 1", segmentCount(d))
	}
	assertDiskPage(t, d, segmentSize, false)

	// Grow across segment 1 and leave a 3-page unmapped tail in segment 2.
	commitPagesTo(t, d, 2*segmentSize+3*PageSize)
	if segmentCount(d) != 2 {
		t.Fatalf("mapped segments after 2*segmentSize = %d, want 2", segmentCount(d))
	}

	var checkOffsets = []struct {
		name   string
		offset uint64
		mapped bool
	}{
		{name: "segment 0 first data page", offset: DataStart, mapped: true},
		{name: "segment 0 last page (page 1023)", offset: segmentSize - PageSize, mapped: true},
		{name: "segment 1 first page (page 1024)", offset: segmentSize, mapped: true},
		{name: "segment 1 last page (page 2047)", offset: 2*segmentSize - PageSize, mapped: true},
		{name: "unmapped tail first page (page 2048)", offset: 2 * segmentSize, mapped: false},
		{name: "unmapped tail last page", offset: 2*segmentSize + 2*PageSize, mapped: false},
	}

	for _, tt := range checkOffsets {
		t.Run("open/"+tt.name, func(t *testing.T) {
			assertDiskPage(t, d, tt.offset, tt.mapped)
		})
	}

	closed = true
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if segmentCount(d) != 0 {
		t.Fatal("segments remained mapped after Close")
	}
	if _, ok := d.ReadMapped(DataStart); ok {
		t.Fatal("ReadMapped succeeded after Close")
	}
	if _, err := d.Read(DataStart); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Read after Close returned %v, want os.ErrClosed", err)
	}

	// Reopen and verify segment mappings and tail recovery.
	reopened := openTestDisk(t, path, false)
	defer closeTestDisk(t, reopened)
	if segmentCount(reopened) != 2 {
		t.Fatalf("reopened mapped segments = %d, want 2", segmentCount(reopened))
	}

	for _, tt := range checkOffsets {
		t.Run("reopened/"+tt.name, func(t *testing.T) {
			assertDiskPage(t, reopened, tt.offset, tt.mapped)
		})
	}

	// Grow reopened file across segment 2 and verify newly mapped pages.
	commitPagesTo(t, reopened, 3*segmentSize)
	if segmentCount(reopened) != 3 {
		t.Fatalf("reopened grown mapped segments = %d, want 3", segmentCount(reopened))
	}
	assertDiskPage(t, reopened, 2*segmentSize, true)
	assertDiskPage(t, reopened, 3*segmentSize-PageSize, true)
}

func Test_File_CommitBuiltMultiSegment(t *testing.T) {
	var (
		path = filepath.Join(t.TempDir(), "index")
		d    = openTestDisk(t, path, true)
		end  = uint64(2*segmentSize + 5*PageSize)
	)

	var pages = makePatternPages(DataStart, int((end-DataStart)/PageSize))
	if err := d.WritePages(DataStart, pages); err != nil {
		closeTestDisk(t, d)
		t.Fatal(err)
	}
	if err := d.CommitBuilt(end-PageSize, end); err != nil {
		closeTestDisk(t, d)
		t.Fatal(err)
	}
	if segmentCount(d) != 2 {
		closeTestDisk(t, d)
		t.Fatalf("mapped segments after CommitBuilt = %d, want 2", segmentCount(d))
	}

	assertDiskPage(t, d, DataStart, true)
	assertDiskPage(t, d, segmentSize-PageSize, true)
	assertDiskPage(t, d, segmentSize, true)
	assertDiskPage(t, d, 2*segmentSize-PageSize, true)
	assertDiskPage(t, d, 2*segmentSize, false)
	assertDiskPage(t, d, end-PageSize, false)
	closeTestDisk(t, d)

	reopened := openTestDisk(t, path, false)
	defer closeTestDisk(t, reopened)
	if segmentCount(reopened) != 2 {
		t.Fatalf("reopened mapped segments after CommitBuilt = %d, want 2", segmentCount(reopened))
	}
	assertDiskPage(t, reopened, segmentSize, true)
	assertDiskPage(t, reopened, end-PageSize, false)
}

func Test_File_RecoverPartialTailMmap(t *testing.T) {
	var (
		path = filepath.Join(t.TempDir(), "index")
		d    = openTestDisk(t, path, true)
	)

	commitPagesTo(t, d, segmentSize+PageSize)
	if _, err := d.file.WriteAt([]byte{7, 8, 9}, segmentSize+PageSize); err != nil {
		closeTestDisk(t, d)
		t.Fatal(err)
	}
	closeTestDisk(t, d)

	reopened := openTestDisk(t, path, false)
	defer closeTestDisk(t, reopened)
	if segmentCount(reopened) != 1 {
		t.Fatalf("reopened mapped segments with partial tail = %d, want 1", segmentCount(reopened))
	}
	if reopened.NextOffset() != segmentSize+2*PageSize {
		t.Fatalf("NextOffset = %d, want %d", reopened.NextOffset(), segmentSize+2*PageSize)
	}

	assertDiskPage(t, reopened, DataStart, true)
	assertDiskPage(t, reopened, segmentSize-PageSize, true)
	assertDiskPage(t, reopened, segmentSize, false)

	// Grow from recovered nextOffset across segment 1 and verify both segments.
	commitPagesTo(t, reopened, 2*segmentSize)
	if segmentCount(reopened) != 2 {
		t.Fatalf("mapped segments after recovery growth = %d, want 2", segmentCount(reopened))
	}
	assertDiskPage(t, reopened, segmentSize+2*PageSize, true)
	assertDiskPage(t, reopened, 2*segmentSize-PageSize, true)
}

func Test_File_MmapFailureFallback(t *testing.T) {
	t.Run("fail at segment 0", func(t *testing.T) {
		var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		defer closeTestDisk(t, d)
		d.mapFn = func(offset int64, length int) ([]byte, error) {
			return nil, syscall.ENOMEM
		}

		commitPagesTo(t, d, segmentSize+2*PageSize)
		if segmentCount(d) != 0 || !d.mapDisabled {
			t.Fatalf("segments=%d, mapDisabled=%t, want 0 and true", segmentCount(d), d.mapDisabled)
		}
		if d.nextMapSize.Load() != math.MaxUint64 {
			t.Fatalf("nextMapSize=%d, want MaxUint64", d.nextMapSize.Load())
		}

		assertDiskPage(t, d, DataStart, false)
		assertDiskPage(t, d, segmentSize, false)
	})

	t.Run("fail at segment 1 preserves segment 0", func(t *testing.T) {
		var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		defer closeTestDisk(t, d)
		d.mapFn = func(offset int64, length int) ([]byte, error) {
			if offset > 0 {
				return nil, syscall.ENOMEM
			}

			return mapFileSegment(d.file, offset, length)
		}

		commitPagesTo(t, d, segmentSize)
		if segmentCount(d) != 1 || d.mapDisabled {
			t.Fatalf("segments=%d, mapDisabled=%t, want 1 and false", segmentCount(d), d.mapDisabled)
		}

		commitPagesTo(t, d, 2*segmentSize+PageSize)
		if segmentCount(d) != 1 || !d.mapDisabled {
			t.Fatalf("segments=%d, mapDisabled=%t, want 1 and true", segmentCount(d), d.mapDisabled)
		}

		assertDiskPage(t, d, DataStart, true)
		assertDiskPage(t, d, segmentSize-PageSize, true)
		assertDiskPage(t, d, segmentSize, false)
		assertDiskPage(t, d, 2*segmentSize, false)
	})
}

func Test_File_ConcurrentReadersMultiSegmentGrowth(t *testing.T) {
	var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
	defer closeTestDisk(t, d)

	// Seed pages across segment 0 boundary before starting concurrent readers.
	commitPagesTo(t, d, segmentSize-2*PageSize)
	var offsets = []uint64{DataStart, DataStart + PageSize, segmentSize - 3*PageSize}
	var (
		stop = make(chan struct{})
		wg   sync.WaitGroup
	)

	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					var offset = offsets[(i+id)%len(offsets)]
					p, err := d.Read(offset)
					if err != nil {
						t.Errorf("reader %d offset %d error = %v", id, offset, err)
						return
					}
					if got := binary.LittleEndian.Uint64(p[:8]); got != offset {
						t.Errorf("reader %d offset %d header = %d", id, offset, got)
						return
					}
				}
			}
		}(r)
	}

	for target := uint64(segmentSize); target <= 3*segmentSize+64*PageSize; target += 64 * PageSize {
		commitPagesTo(t, d, target)
	}

	close(stop)
	wg.Wait()
	if segmentCount(d) != 3 {
		t.Fatalf("mapped segment count = %d, want 3", segmentCount(d))
	}
	assertDiskPage(t, d, segmentSize-PageSize, true)
	assertDiskPage(t, d, 2*segmentSize, true)
	assertDiskPage(t, d, 3*segmentSize-PageSize, true)
	assertDiskPage(t, d, 3*segmentSize, false)
}

func Test_File_StageAndPublishCommit(t *testing.T) {
	var (
		path = filepath.Join(t.TempDir(), "index")
		d    = openTestDisk(t, path, true)
	)

	t.Cleanup(func() {
		closeTestDisk(t, d)
	})

	var syncCalls int
	d.syncFn = func() error {
		syncCalls++
		return d.file.Sync()
	}

	var beforeSuperblocks = readDiskSuperblocks(t, path)
	var count = int((segmentSize - DataStart) / PageSize)
	var pages = makePatternPages(DataStart, count)
	pending, err := d.StageCommit(segmentSize-PageSize, pages)
	if err != nil {
		t.Fatal(err)
	}
	if syncCalls != 1 {
		t.Fatalf("StageCommit sync calls = %d, want 1", syncCalls)
	}
	if d.Metadata() != (Metadata{PageCount: 2}) || d.metaOffset != 0 || d.NextOffset() != DataStart {
		t.Fatalf("StageCommit mutated metadata state: meta=%+v, metaOffset=%d, nextOffset=%d", d.Metadata(), d.metaOffset, d.NextOffset())
	}
	if d.written != segmentSize || segmentCount(d) != 0 {
		t.Fatalf("StageCommit mapping state: written=%d, segments=%d", d.written, segmentCount(d))
	}
	if got := readDiskSuperblocks(t, path); !bytes.Equal(got, beforeSuperblocks) {
		t.Fatal("StageCommit modified on-disk superblocks before PublishCommit")
	}

	if err = d.PublishCommit(pending); err != nil {
		t.Fatal(err)
	}
	if syncCalls != 2 {
		t.Fatalf("total sync calls after PublishCommit = %d, want 2", syncCalls)
	}
	if d.Metadata() != (Metadata{TxID: 1, Root: segmentSize - PageSize, PageCount: segmentSize / PageSize}) ||
		d.metaOffset != PageSize || d.NextOffset() != segmentSize || segmentCount(d) != 1 {
		t.Fatalf("PublishCommit state mismatch: meta=%+v, metaOffset=%d, nextOffset=%d, segments=%d",
			d.Metadata(), d.metaOffset, d.NextOffset(), segmentCount(d))
	}
	assertDiskPage(t, d, DataStart, true)
	assertDiskPage(t, d, segmentSize-PageSize, true)

	// Empty-page commit (e.g., deleting all entries to root=0) skips data sync.
	syncCalls = 0
	pending, err = d.StageCommit(0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if syncCalls != 0 {
		t.Fatalf("empty-page StageCommit sync calls = %d, want 0", syncCalls)
	}
	if err = d.PublishCommit(pending); err != nil {
		t.Fatal(err)
	}
	if syncCalls != 1 {
		t.Fatalf("empty-page PublishCommit sync calls = %d, want 1", syncCalls)
	}

	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestDisk(t, path, false)
	if reopened.Metadata() != (Metadata{TxID: 2, Root: 0, PageCount: segmentSize / PageSize}) {
		closeTestDisk(t, reopened)
		t.Fatalf("reopened metadata = %+v", reopened.Metadata())
	}
	d = reopened
}

func Test_File_StageCommitFailure(t *testing.T) {
	t.Run("data sync failure", func(t *testing.T) {
		var (
			path        = filepath.Join(t.TempDir(), "index")
			d           = openTestDisk(t, path, true)
			errDataSync = errors.New("injected index data sync failure")
		)

		commitPagesTo(t, d, DataStart+PageSize)
		var (
			wantSuperblocks = readDiskSuperblocks(t, path)
			wantMeta        = d.Metadata()
			wantMetaOffset  = d.metaOffset
			wantNextOffset  = d.NextOffset()
		)

		d.syncFn = func() error {
			return errDataSync
		}

		var pages = makePatternPages(wantNextOffset, int((segmentSize-wantNextOffset)/PageSize))
		pending, err := d.StageCommit(segmentSize-PageSize, pages)
		if !errors.Is(err, errDataSync) || !errors.Is(d.WriteError(), errDataSync) {
			closeTestDisk(t, d)
			t.Fatalf("StageCommit error=%v, WriteError=%v, want %v", err, d.WriteError(), errDataSync)
		}
		if d.Metadata() != wantMeta || d.metaOffset != wantMetaOffset || d.NextOffset() != wantNextOffset || segmentCount(d) != 0 {
			closeTestDisk(t, d)
			t.Fatalf("failed StageCommit altered commit state: meta=%+v, metaOffset=%d, nextOffset=%d, segments=%d",
				d.Metadata(), d.metaOffset, d.NextOffset(), segmentCount(d))
		}
		if got := readDiskSuperblocks(t, path); !bytes.Equal(got, wantSuperblocks) {
			closeTestDisk(t, d)
			t.Fatal("failed StageCommit modified superblocks on disk")
		}
		if pubErr := d.PublishCommit(pending); !errors.Is(pubErr, errDataSync) {
			closeTestDisk(t, d)
			t.Fatalf("PublishCommit after failed stage = %v, want %v", pubErr, errDataSync)
		}

		closeTestDisk(t, d)
		reopened := openTestDisk(t, path, false)
		defer closeTestDisk(t, reopened)
		if reopened.Metadata() != wantMeta || reopened.NextOffset() != segmentSize {
			t.Fatalf("reopened meta=%+v, nextOffset=%d, want meta=%+v, nextOffset=%d",
				reopened.Metadata(), reopened.NextOffset(), wantMeta, segmentSize)
		}
		// Physical EOF reached segmentSize before data sync failed, so segment 0 maps safely below NextOffset.
		assertDiskPage(t, reopened, DataStart, true)
		commitPagesTo(t, reopened, segmentSize+PageSize)
	})

	t.Run("aborted before publish preserves superblock and allows recovery or reuse", func(t *testing.T) {
		var (
			path = filepath.Join(t.TempDir(), "index")
			d    = openTestDisk(t, path, true)
		)

		commitPagesTo(t, d, DataStart+PageSize)
		var (
			wantSuperblocks = readDiskSuperblocks(t, path)
			wantMeta        = d.Metadata()
			wantMetaOffset  = d.metaOffset
			wantNextOffset  = d.NextOffset()
		)

		// Stage a multi-page commit crossing segment 0, then abort before PublishCommit.
		var pages = makePatternPages(wantNextOffset, int((segmentSize+PageSize-wantNextOffset)/PageSize))
		if _, err := d.StageCommit(segmentSize, pages); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if d.Metadata() != wantMeta || d.metaOffset != wantMetaOffset || d.NextOffset() != wantNextOffset || d.WriteError() != nil || segmentCount(d) != 0 {
			closeTestDisk(t, d)
			t.Fatalf("aborted StageCommit altered state: meta=%+v, metaOffset=%d, nextOffset=%d, writeErr=%v, segments=%d",
				d.Metadata(), d.metaOffset, d.NextOffset(), d.WriteError(), segmentCount(d))
		}
		if got := readDiskSuperblocks(t, path); !bytes.Equal(got, wantSuperblocks) {
			closeTestDisk(t, d)
			t.Fatal("aborted StageCommit touched superblocks")
		}

		// Retry on the open File across segment 0 boundary, then reopen.
		var retryPages = makePatternPages(wantNextOffset, int((segmentSize-wantNextOffset)/PageSize))
		if err := d.Commit(segmentSize-PageSize, retryPages); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if segmentCount(d) != 1 {
			closeTestDisk(t, d)
			t.Fatalf("segment count after retry = %d, want 1", segmentCount(d))
		}
		assertDiskPage(t, d, DataStart, true)
		assertDiskPage(t, d, segmentSize-PageSize, true)

		closeTestDisk(t, d)
		reopened := openTestDisk(t, path, false)
		defer closeTestDisk(t, reopened)
		if reopened.Metadata() != (Metadata{TxID: 2, Root: segmentSize - PageSize, PageCount: segmentSize / PageSize}) {
			t.Fatalf("reopened metadata after retry = %+v", reopened.Metadata())
		}
		assertDiskPage(t, reopened, DataStart, true)
		assertDiskPage(t, reopened, segmentSize-PageSize, true)
	})

	t.Run("publish superblock sync failure", func(t *testing.T) {
		var (
			path        = filepath.Join(t.TempDir(), "index")
			d           = openTestDisk(t, path, true)
			errMetaSync = errors.New("injected superblock sync failure")
			calls       int
		)

		commitPagesTo(t, d, DataStart+PageSize)
		var (
			wantMeta       = d.Metadata()
			wantMetaOffset = d.metaOffset
			wantNextOffset = d.NextOffset()
		)

		d.syncFn = func() error {
			calls++
			if calls == 2 {
				return errMetaSync
			}
			return d.file.Sync()
		}

		var pages = makePatternPages(wantNextOffset, int((segmentSize-wantNextOffset)/PageSize))
		pending, err := d.StageCommit(segmentSize-PageSize, pages)
		if err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if err = d.PublishCommit(pending); !errors.Is(err, errMetaSync) || !errors.Is(d.WriteError(), errMetaSync) {
			closeTestDisk(t, d)
			t.Fatalf("PublishCommit error=%v, WriteError=%v, want %v", err, d.WriteError(), errMetaSync)
		}
		if d.Metadata() != wantMeta || d.metaOffset != wantMetaOffset || d.NextOffset() != wantNextOffset || segmentCount(d) != 0 {
			closeTestDisk(t, d)
			t.Fatalf("failed PublishCommit mutated memory state: meta=%+v, metaOffset=%d, nextOffset=%d, segments=%d",
				d.Metadata(), d.metaOffset, d.NextOffset(), segmentCount(d))
		}

		closeTestDisk(t, d)
		reopened := openTestDisk(t, path, false)
		defer closeTestDisk(t, reopened)
		if reopened.Metadata().TxID != 1 && reopened.Metadata().TxID != 2 {
			t.Fatalf("reopened TxID = %d, want 1 or 2", reopened.Metadata().TxID)
		}
		assertDiskPage(t, reopened, reopened.Metadata().Root, true)
	})

	t.Run("rejects invalid and stale pending commits", func(t *testing.T) {
		var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		defer closeTestDisk(t, d)

		if err := d.PublishCommit(PendingCommit{}); !errors.Is(err, ErrInvalidCommit) {
			t.Fatalf("zero PendingCommit error = %v, want %v", err, ErrInvalidCommit)
		}

		var pages [PageSize]byte
		pending, err := d.StageCommit(DataStart, pages[:])
		if err != nil {
			t.Fatal(err)
		}
		if err = d.PublishCommit(pending); err != nil {
			t.Fatal(err)
		}
		if err = d.PublishCommit(pending); !errors.Is(err, ErrInvalidCommit) {
			t.Fatalf("stale PendingCommit error = %v, want %v", err, ErrInvalidCommit)
		}
	})
}

func Test_File_PageRecyclingAndCoalescing(t *testing.T) {
	t.Run("large runs and coalesced writes", func(t *testing.T) {
		var (
			path = filepath.Join(t.TempDir(), "index")
			d    = openTestDisk(t, path, true)
		)

		commitPagesTo(t, d, DataStart+400*PageSize)
		var beforeNext = d.NextOffset()

		// Reclaim a fragmented 3-page run (<128) plus two large runs (130 and 140 pages),
		// with reverse order and a duplicate inside the 130-page run.
		var reclaim = []uint64{
			DataStart + 1*PageSize,
			DataStart + 2*PageSize,
			DataStart + 3*PageSize,
			DataStart + 200*PageSize, // duplicate
		}
		for i := 329; i >= 200; i-- {
			reclaim = append(reclaim, DataStart+uint64(i)*PageSize)
		}

		for i := 10; i < 150; i++ {
			reclaim = append(reclaim, DataStart+uint64(i)*PageSize)
		}

		if err := d.Reclaim(reclaim); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if d.FreePages() != 273 {
			closeTestDisk(t, d)
			t.Fatalf("FreePages = %d, want 273", d.FreePages())
		}

		for _, bad := range []uint64{0, PageSize, DataStart + 1, beforeNext} {
			if err := d.Reclaim([]uint64{bad}); err == nil {
				closeTestDisk(t, d)
				t.Fatalf("Reclaim(%d) succeeded, want error", bad)
			}
		}

		type writeSpan struct {
			offset uint64
			pages  int
		}

		var spans []writeSpan
		d.writeFn = func(offset uint64, pages []byte) error {
			spans = append(spans, writeSpan{offset: offset, pages: len(pages) / PageSize})
			var n int
			n, writeErr := d.file.WriteAt(pages, int64(offset))
			if n > 0 {
				d.written = max(d.written, offset+uint64(n))
			}

			return writeErr
		}

		// Allocate 145 pages: consumes largest run (140 pages) + 5 pages from 130-page run.
		var alloc = d.MakeAllocator()
		var offsets = make([]uint64, 145)
		for i := range offsets {
			offsets[i] = alloc.Next()
		}

		var wantOffsets = make([]uint64, 0, 145)
		for i := 10; i < 150; i++ {
			wantOffsets = append(wantOffsets, DataStart+uint64(i)*PageSize)
		}

		for i := 200; i < 205; i++ {
			wantOffsets = append(wantOffsets, DataStart+uint64(i)*PageSize)
		}

		if !slices.Equal(offsets, wantOffsets) {
			closeTestDisk(t, d)
			t.Fatalf("allocated offsets mismatch")
		}

		var pages = make([]byte, len(offsets)*PageSize)
		for i, off := range offsets {
			binary.LittleEndian.PutUint64(pages[i*PageSize:], off+0x100)
			binary.LittleEndian.PutUint64(pages[i*PageSize+PageSize-8:], ^(off + 0x100))
		}

		if _, err := d.StageCommitPages(offsets[144], offsets[:144], pages); !errors.Is(err, ErrInvalidCommit) {
			closeTestDisk(t, d)
			t.Fatalf("mismatched offsets/pages error = %v, want ErrInvalidCommit", err)
		}

		var wrongOrder = slices.Clone(offsets)
		wrongOrder[0], wrongOrder[1] = wrongOrder[1], wrongOrder[0]
		if _, err := d.StageCommitPages(offsets[144], wrongOrder, pages); !errors.Is(err, ErrInvalidCommit) {
			closeTestDisk(t, d)
			t.Fatalf("wrong free order error = %v, want ErrInvalidCommit", err)
		}

		pending, err := d.StageCommitPages(offsets[144], offsets, pages)
		if err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}

		var wantSpans = []writeSpan{
			{offset: DataStart + 10*PageSize, pages: 140},
			{offset: DataStart + 200*PageSize, pages: 5},
		}
		if !slices.Equal(spans, wantSpans) {
			closeTestDisk(t, d)
			t.Fatalf("coalesced write spans = %v, want %v", spans, wantSpans)
		}

		if d.FreePages() != 273 || d.NextOffset() != beforeNext {
			closeTestDisk(t, d)
			t.Fatalf("StageCommitPages mutated free=%d or nextOffset=%d", d.FreePages(), d.NextOffset())
		}

		if err = d.PublishCommit(pending); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if d.FreePages() != 128 || d.NextOffset() != beforeNext || d.Metadata().PageCount != 402 {
			closeTestDisk(t, d)
			t.Fatalf("after PublishCommit: free=%d, next=%d, meta=%+v", d.FreePages(), d.NextOffset(), d.Metadata())
		}

		// Extend the remaining 125-page run back to 128 pages, reuse all 128 + append 12 pages.
		spans = spans[:0]
		if err = d.Reclaim([]uint64{
			DataStart + 202*PageSize,
			DataStart + 203*PageSize,
			DataStart + 204*PageSize,
		}); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if d.FreePages() != 131 {
			closeTestDisk(t, d)
			t.Fatalf("FreePages after extend = %d, want 131", d.FreePages())
		}

		alloc = d.MakeAllocator()
		offsets = make([]uint64, 140)
		for i := range offsets {
			offsets[i] = alloc.Next()
		}

		wantOffsets = wantOffsets[:0]
		for i := 202; i < 330; i++ {
			wantOffsets = append(wantOffsets, DataStart+uint64(i)*PageSize)
		}

		for i := range 12 {
			wantOffsets = append(wantOffsets, beforeNext+uint64(i)*PageSize)
		}

		if !slices.Equal(offsets, wantOffsets) {
			closeTestDisk(t, d)
			t.Fatalf("extended-run offsets mismatch")
		}

		pages = make([]byte, len(offsets)*PageSize)
		for i, off := range offsets {
			binary.LittleEndian.PutUint64(pages[i*PageSize:], off+0x200)
			binary.LittleEndian.PutUint64(pages[i*PageSize+PageSize-8:], ^(off + 0x200))
		}

		if pending, err = d.StageCommitPages(offsets[139], offsets, pages); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}

		wantSpans = []writeSpan{
			{offset: DataStart + 202*PageSize, pages: 128},
			{offset: beforeNext, pages: 12},
		}
		if !slices.Equal(spans, wantSpans) {
			closeTestDisk(t, d)
			t.Fatalf("second coalesced spans = %v, want %v", spans, wantSpans)
		}
		if err = d.PublishCommit(pending); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}

		var wantEnd = beforeNext + 12*PageSize
		if d.NextOffset() != wantEnd || d.Metadata().PageCount != 414 || d.FreePages() != 3 {
			closeTestDisk(t, d)
			t.Fatalf("after second PublishCommit: next=%d, meta=%+v, free=%d", d.NextOffset(), d.Metadata(), d.FreePages())
		}

		closeTestDisk(t, d)
		reopened := openTestDisk(t, path, false)
		defer closeTestDisk(t, reopened)
		if reopened.NextOffset() != wantEnd || reopened.Metadata().PageCount != 414 || reopened.FreePages() != 0 {
			t.Fatalf("reopened state: next=%d, meta=%+v, free=%d", reopened.NextOffset(), reopened.Metadata(), reopened.FreePages())
		}

		for _, off := range []uint64{offsets[0], offsets[127], offsets[128], offsets[139]} {
			p, readErr := reopened.Read(off)
			if readErr != nil || binary.LittleEndian.Uint64(p[:8]) != off+0x200 {
				t.Fatalf("reopened reused page %d = (%x, %v)", off, p[:8], readErr)
			}
		}

		// New commit after reopen must append at preserved high-water mark without colliding.
		commitPagesTo(t, reopened, wantEnd+PageSize)
		if reopened.NextOffset() != wantEnd+PageSize {
			t.Fatalf("post-reopen nextOffset = %d, want %d", reopened.NextOffset(), wantEnd+PageSize)
		}
	})

	t.Run("headroom reclaims smaller runs", func(t *testing.T) {
		var (
			path = filepath.Join(t.TempDir(), "index")
			d    = openTestDisk(t, path, true)
		)

		defer closeTestDisk(t, d)
		commitPagesTo(t, d, DataStart+162*PageSize)
		var beforeNext = d.NextOffset()

		// Reclaim 8 runs of 10 pages + 1 run of 64 pages = 144 free vs 18 live (>= 8x headroom).
		var reclaim []uint64
		for i := range 8 {
			var base = DataStart + uint64(i*12)*PageSize
			for j := range 10 {
				reclaim = append(reclaim, base+uint64(j)*PageSize)
			}
		}

		for i := 97; i <= 160; i++ {
			reclaim = append(reclaim, DataStart+uint64(i)*PageSize)
		}

		if err := d.Reclaim(reclaim); err != nil {
			t.Fatal(err)
		}

		var alloc = d.MakeAllocator()
		var offsets = make([]uint64, 74)
		for i := range offsets {
			offsets[i] = alloc.Next()
		}

		var pages = make([]byte, len(offsets)*PageSize)
		for i, off := range offsets {
			binary.LittleEndian.PutUint64(pages[i*PageSize:], off+0x300)
		}

		pending, err := d.StageCommitPages(offsets[73], offsets, pages)
		if err != nil {
			t.Fatal(err)
		}
		if err = d.PublishCommit(pending); err != nil {
			t.Fatal(err)
		}
		if d.NextOffset() != beforeNext || d.FreePages() != 70 {
			t.Fatalf("after headroom reuse: next=%d (want %d), free=%d (want 70)", d.NextOffset(), beforeNext, d.FreePages())
		}
	})

	t.Run("parallel coalesced writes", func(t *testing.T) {
		var (
			path = filepath.Join(t.TempDir(), "index")
			d    = openTestDisk(t, path, true)
		)

		commitPagesTo(t, d, DataStart+1600*PageSize)
		var beforeNext = d.NextOffset()

		// Reclaim 9 non-contiguous 128-page runs (>= parallelWriteRuns).
		var reclaim = make([]uint64, 0, 9*128)
		for runIdx := range 9 {
			var base = DataStart + uint64(runIdx*150)*PageSize
			for j := range 128 {
				reclaim = append(reclaim, base+uint64(j)*PageSize)
			}
		}

		if err := d.Reclaim(reclaim); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}

		var alloc = d.MakeAllocator()
		var offsets = make([]uint64, 9*128+8)
		for i := range offsets {
			offsets[i] = alloc.Next()
		}

		var pages = make([]byte, len(offsets)*PageSize)
		for i, off := range offsets {
			binary.LittleEndian.PutUint64(pages[i*PageSize:], off+0x400)
			binary.LittleEndian.PutUint64(pages[i*PageSize+PageSize-8:], ^(off + 0x400))
		}

		pending, err := d.StageCommitPages(offsets[len(offsets)-1], offsets, pages)
		if err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if err = d.PublishCommit(pending); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if d.NextOffset() != beforeNext+8*PageSize || d.FreePages() != 0 {
			closeTestDisk(t, d)
			t.Fatalf("after parallel commit: next=%d, free=%d", d.NextOffset(), d.FreePages())
		}

		closeTestDisk(t, d)
		reopened := openTestDisk(t, path, false)
		defer closeTestDisk(t, reopened)
		for i := 0; i < len(offsets); i += 64 {
			var off = offsets[i]
			p, readErr := reopened.Read(off)
			if readErr != nil || binary.LittleEndian.Uint64(p[:8]) != off+0x400 {
				t.Fatalf("parallel page %d mismatch: err=%v", off, readErr)
			}
		}
	})

	t.Run("stale pending after reclaim rejected", func(t *testing.T) {
		var (
			path = filepath.Join(t.TempDir(), "index")
			d    = openTestDisk(t, path, true)
		)

		defer closeTestDisk(t, d)
		commitPagesTo(t, d, DataStart+150*PageSize)

		var reclaim = make([]uint64, 130)
		for i := range reclaim {
			reclaim[i] = DataStart + uint64(i)*PageSize
		}

		if err := d.Reclaim(reclaim); err != nil {
			t.Fatal(err)
		}

		var alloc = d.MakeAllocator()
		var off = alloc.Next()
		var page [PageSize]byte
		pending, err := d.StageCommitPages(off, []uint64{off}, page[:])
		if err != nil {
			t.Fatal(err)
		}
		if err = d.Reclaim([]uint64{DataStart + 140*PageSize}); err != nil {
			t.Fatal(err)
		}
		if err = d.PublishCommit(pending); !errors.Is(err, ErrInvalidCommit) {
			t.Fatalf("PublishCommit after Reclaim error = %v, want ErrInvalidCommit", err)
		}
	})
}

func Test_File_StageCommitPagesFailurePreservesFreeList(t *testing.T) {
	t.Run("publish sync failure preserves free list", func(t *testing.T) {
		var (
			path        = filepath.Join(t.TempDir(), "index")
			d           = openTestDisk(t, path, true)
			errMetaSync = errors.New("injected superblock sync error")
		)

		commitPagesTo(t, d, DataStart+140*PageSize)
		var reclaim = make([]uint64, 130)
		for i := range reclaim {
			reclaim[i] = DataStart + uint64(i)*PageSize
		}

		if err := d.Reclaim(reclaim); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}

		var calls int
		d.syncFn = func() error {
			calls++
			if calls == 2 {
				return errMetaSync
			}
			return d.file.Sync()
		}

		var alloc = d.MakeAllocator()
		var offsets = []uint64{alloc.Next()}
		var pages = makePatternPages(offsets[0], 1)
		pending, err := d.StageCommitPages(offsets[0], offsets, pages)
		if err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if err = d.PublishCommit(pending); !errors.Is(err, errMetaSync) || !errors.Is(d.WriteError(), errMetaSync) {
			closeTestDisk(t, d)
			t.Fatalf("PublishCommit error=%v, WriteError=%v", err, d.WriteError())
		}
		if d.FreePages() != 130 {
			closeTestDisk(t, d)
			t.Fatalf("failed PublishCommit consumed free pages: got %d, want 130", d.FreePages())
		}

		closeTestDisk(t, d)
		reopened := openTestDisk(t, path, false)
		defer closeTestDisk(t, reopened)
		if reopened.Metadata().TxID != 1 && reopened.Metadata().TxID != 2 {
			t.Fatalf("unexpected TxID = %d", reopened.Metadata().TxID)
		}
	})

	t.Run("aborted stage preserves free list for retry", func(t *testing.T) {
		var (
			path = filepath.Join(t.TempDir(), "index")
			d    = openTestDisk(t, path, true)
		)

		commitPagesTo(t, d, DataStart+140*PageSize)
		var reclaim = make([]uint64, 130)
		for i := range reclaim {
			reclaim[i] = DataStart + uint64(i)*PageSize
		}

		if err := d.Reclaim(reclaim); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}

		var alloc = d.MakeAllocator()
		var offsets = []uint64{alloc.Next()}
		var pages = makePatternPages(offsets[0], 1)
		if _, err := d.StageCommitPages(offsets[0], offsets, pages); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if d.FreePages() != 130 {
			closeTestDisk(t, d)
			t.Fatalf("aborted stage changed FreePages to %d, want 130", d.FreePages())
		}

		// Retry using the intact free list.
		alloc = d.MakeAllocator()
		offsets = []uint64{alloc.Next(), alloc.Next()}
		pages = makePatternPages(offsets[0], 2)
		pending, err := d.StageCommitPages(offsets[1], offsets, pages)
		if err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if err = d.PublishCommit(pending); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if d.FreePages() != 128 || d.Metadata().Root != DataStart+PageSize {
			closeTestDisk(t, d)
			t.Fatalf("retry state: free=%d, meta=%+v", d.FreePages(), d.Metadata())
		}
		closeTestDisk(t, d)
	})
}

func Test_File_RecycleMappedSegment(t *testing.T) {
	var (
		path = filepath.Join(t.TempDir(), "index")
		d    = openTestDisk(t, path, true)
	)

	defer closeTestDisk(t, d)
	commitPagesTo(t, d, segmentSize)
	if segmentCount(d) != 1 {
		t.Fatalf("mapped segments = %d, want 1", segmentCount(d))
	}

	var target = uint64(DataStart + 10*PageSize)
	var reclaim = make([]uint64, minAllocRunPages)
	for i := range reclaim {
		reclaim[i] = target + uint64(i)*PageSize
	}

	if err := d.Reclaim(reclaim); err != nil {
		t.Fatal(err)
	}

	var alloc = d.MakeAllocator()
	var off = alloc.Next()
	if off != target {
		t.Fatalf("allocated offset = %d, want %d", off, target)
	}

	var page [PageSize]byte
	binary.LittleEndian.PutUint64(page[:], off+99)
	binary.LittleEndian.PutUint64(page[PageSize-8:], ^(off + 99))
	pending, err := d.StageCommitPages(off, []uint64{off}, page[:])
	if err != nil {
		t.Fatal(err)
	}
	if err = d.PublishCommit(pending); err != nil {
		t.Fatal(err)
	}

	mapped, ok := d.ReadMapped(off)
	if !ok {
		t.Fatalf("ReadMapped(%d) = false after recycling", off)
	}
	if !bytes.Equal(mapped[:], page[:]) {
		t.Fatalf("ReadMapped(%d) did not reflect pwrite to MAP_SHARED segment", off)
	}
}

func readDiskSuperblocks(t *testing.T, path string) (data []byte) {
	t.Helper()
	var (
		f   *os.File
		err error
	)

	if f, err = os.Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	data = make([]byte, DataStart)
	if _, err = io.ReadFull(f, data); err != nil {
		t.Fatal(err)
	}

	return data
}

func Test_File_SyncMode(t *testing.T) {
	var invalidPath = filepath.Join(t.TempDir(), "invalid-index")
	if _, err := NewFileWithSyncMode(invalidPath, true, SyncMode(99)); !errors.Is(err, ErrInvalidSyncMode) {
		t.Fatalf("NewFileWithSyncMode(invalid) error = %v, want %v", err, ErrInvalidSyncMode)
	}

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
			var path = filepath.Join(t.TempDir(), "index")
			d, err := NewFileWithSyncMode(path, true, tc.mode)
			if err != nil {
				t.Fatal(err)
			}

			var (
				page [PageSize]byte
				off  = d.NextOffset()
			)

			binary.LittleEndian.PutUint64(page[:], 0xdeadbeef)
			if err = d.Commit(off, page[:]); err != nil {
				t.Fatal(err)
			}
			if err = d.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := NewFileWithSyncMode(path, false, tc.mode)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := reopened.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})

			if reopened.Metadata().Root != off {
				t.Fatalf("reopened root = %d, want %d", reopened.Metadata().Root, off)
			}

			got, err := reopened.Read(off)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got[:], page[:]) {
				t.Fatal("reopened page content mismatch")
			}
		})
	}
}

func Test_File_SingleValidSuperblockReopenAndRecycleWindow(t *testing.T) {
	var tests = []struct {
		name      string
		tearSlot0 bool
	}{
		{name: "publish sync error leaves prior slot intact", tearSlot0: false},
		{name: "torn slot 0 falls back to prior slot", tearSlot0: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				path        = filepath.Join(t.TempDir(), "index")
				d           = openTestDisk(t, path, true)
				errMetaSync = errors.New("injected superblock sync failure")
			)

			// TxID 1 (Slot 1): pages [DataStart, DataStart+140*PageSize).
			var pages = makePatternPages(DataStart, 140)
			if err := d.Commit(DataStart, pages); err != nil {
				closeTestDisk(t, d)
				t.Fatal(err)
			}

			// TxID 2 (Slot 0): new page outside TxID 1's range.
			var page2 = makePatternPages(DataStart+140*PageSize, 1)
			if err := d.Commit(DataStart+140*PageSize, page2); err != nil {
				closeTestDisk(t, d)
				t.Fatal(err)
			}
			closeTestDisk(t, d)

			// Tear Slot 1 so reopen boots with Slot 0 as the only valid superblock on disk.
			var rawFile, err = os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}

			var torn [32]byte
			_, wErr := rawFile.WriteAt(torn[:], PageSize)
			if err = errors.Join(wErr, rawFile.Close()); err != nil {
				t.Fatal(err)
			}

			d = openTestDisk(t, path, false)
			if d.Metadata().TxID != 2 || d.metaOffset != 0 || d.FreePages() != 0 {
				closeTestDisk(t, d)
				t.Fatalf("single-slot reopen state: meta=%+v, metaOffset=%d, free=%d", d.Metadata(), d.metaOffset, d.FreePages())
			}

			// TxID 3 (Slot 1): appends new page and replaces TxID 2, restoring 2 valid superblocks.
			var page3 = makePatternPages(DataStart+141*PageSize, 1)
			if err = d.Commit(DataStart+141*PageSize, page3); err != nil {
				closeTestDisk(t, d)
				t.Fatal(err)
			}
			if d.Metadata().TxID != 3 || d.metaOffset != PageSize {
				closeTestDisk(t, d)
				t.Fatalf("after TxID 3: meta=%+v, metaOffset=%d", d.Metadata(), d.metaOffset)
			}

			// Reclaim pages from TxID 1/2 (unused by TxID 3).
			var reclaim = make([]uint64, 140)
			for i := range reclaim {
				reclaim[i] = DataStart + uint64(i)*PageSize
			}

			if err = d.Reclaim(reclaim); err != nil {
				closeTestDisk(t, d)
				t.Fatal(err)
			}

			var (
				alloc    = d.MakeAllocator()
				recycled = alloc.Next()
				recPage  [PageSize]byte
			)

			binary.LittleEndian.PutUint64(recPage[:], 0xbeefcafe)
			var syncCalls int
			d.syncFn = func() error {
				syncCalls++
				if syncCalls == 1 {
					return d.file.Sync()
				}
				if tt.tearSlot0 {
					var bad = [16]byte{0xff, 0xff, 0xff, 0xff}
					if _, tearErr := d.file.WriteAt(bad[:], 0); tearErr != nil {
						return tearErr
					}
				}
				return errMetaSync
			}

			pending, err := d.StageCommitPages(recycled, []uint64{recycled}, recPage[:])
			if err != nil {
				closeTestDisk(t, d)
				t.Fatal(err)
			}

			if err = d.PublishCommit(pending); !errors.Is(err, errMetaSync) || !errors.Is(d.WriteError(), errMetaSync) {
				closeTestDisk(t, d)
				t.Fatalf("PublishCommit error=%v, WriteError=%v, want %v", err, d.WriteError(), errMetaSync)
			}
			if d.FreePages() != 140 || d.Metadata().TxID != 3 {
				closeTestDisk(t, d)
				t.Fatalf("failed PublishCommit mutated state: free=%d, meta=%+v", d.FreePages(), d.Metadata())
			}

			// Subsequent writes and reclaims must fail closed until reopen.
			if err = d.Reclaim([]uint64{DataStart + 140*PageSize}); !errors.Is(err, errMetaSync) {
				closeTestDisk(t, d)
				t.Fatalf("Reclaim after WriteError = %v, want %v", err, errMetaSync)
			}
			if _, err = d.StageCommit(0, nil); !errors.Is(err, errMetaSync) {
				closeTestDisk(t, d)
				t.Fatalf("StageCommit after WriteError = %v, want %v", err, errMetaSync)
			}
			if err = d.PublishCommit(pending); !errors.Is(err, errMetaSync) {
				closeTestDisk(t, d)
				t.Fatalf("PublishCommit after WriteError = %v, want %v", err, errMetaSync)
			}

			closeTestDisk(t, d)
			reopened := openTestDisk(t, path, false)
			defer closeTestDisk(t, reopened)
			switch tt.tearSlot0 {
			case true:
				if reopened.Metadata() != (Metadata{TxID: 3, Root: DataStart + 141*PageSize, PageCount: 144}) {
					t.Fatalf("reopened metadata = %+v, want TxID=3", reopened.Metadata())
				}
				assertDiskPage(t, reopened, DataStart+141*PageSize, false)
			default:
				var gotMeta = reopened.Metadata()
				if gotMeta.TxID != 3 && gotMeta.TxID != 4 {
					t.Fatalf("reopened TxID = %d, want 3 or 4", gotMeta.TxID)
				}
				switch gotMeta.TxID {
				case 4:
					p, readErr := reopened.Read(recycled)
					if readErr != nil || binary.LittleEndian.Uint64(p[:8]) != 0xbeefcafe {
						t.Fatalf("reopened TxID=4 recycled page mismatch: err=%v", readErr)
					}
				default:
					assertDiskPage(t, reopened, DataStart+141*PageSize, false)
				}
			}
		})
	}
}

func Test_File_Counters(t *testing.T) {
	var (
		path = filepath.Join(t.TempDir(), "index")
		d    = openTestDisk(t, path, true)
	)

	if d.TxID() != 0 || d.PageCount() != 2 || d.FreePageCount() != 0 {
		closeTestDisk(t, d)
		t.Fatalf("initial counters = (%d, %d, %d), want (0, 2, 0)", d.TxID(), d.PageCount(), d.FreePageCount())
	}

	var (
		pages = makePatternPages(DataStart, 140)
		first PendingCommit
		err   error
	)

	if first, err = d.StageCommit(DataStart+130*PageSize, pages); err != nil {
		closeTestDisk(t, d)
		t.Fatal(err)
	}

	first.SetGarbage(130, 17)
	if err = d.PublishCommit(first); err != nil {
		closeTestDisk(t, d)
		t.Fatal(err)
	}

	if d.TxID() != 1 || d.PageCount() != 142 || d.FreePageCount() != 0 {
		closeTestDisk(t, d)
		t.Fatalf("after commit counters = (%d, %d, %d), want (1, 142, 0)", d.TxID(), d.PageCount(), d.FreePageCount())
	}

	var reclaim = make([]uint64, 130)
	for i := range reclaim {
		reclaim[i] = DataStart + uint64(i)*PageSize
	}

	if err = d.Reclaim(reclaim); err != nil {
		closeTestDisk(t, d)
		t.Fatal(err)
	}

	if d.TxID() != 1 || d.PageCount() != 142 || d.FreePageCount() != 130 {
		closeTestDisk(t, d)
		t.Fatalf("after reclaim counters = (%d, %d, %d), want (1, 142, 130)", d.TxID(), d.PageCount(), d.FreePageCount())
	}

	var (
		alloc   = d.MakeAllocator()
		offsets = []uint64{alloc.Next(), alloc.Next()}
		reused  = makePatternPages(offsets[0], len(offsets))
		pending PendingCommit
	)

	if pending, err = d.StageCommitPages(offsets[1], offsets, reused); err != nil {
		closeTestDisk(t, d)
		t.Fatal(err)
	}

	pending.SetGarbage(1, 23)
	if err = d.PublishCommit(pending); err != nil {
		closeTestDisk(t, d)
		t.Fatal(err)
	}

	if d.TxID() != 2 || d.PageCount() != 142 || d.FreePageCount() != 128 {
		closeTestDisk(t, d)
		t.Fatalf("after recycle counters = (%d, %d, %d), want (2, 142, 128)", d.TxID(), d.PageCount(), d.FreePageCount())
	}

	closeTestDisk(t, d)
	reopened := openTestDisk(t, path, false)
	defer closeTestDisk(t, reopened)
	if m := reopened.Metadata(); m.DeadPages != 129 || m.DeadValueBytes != 23 {
		t.Fatalf("compaction hints after reuse: %+v", m)
	}

	if reopened.TxID() != 2 || reopened.PageCount() != 142 || reopened.FreePageCount() != 0 {
		t.Fatalf("reopened counters = (%d, %d, %d), want (2, 142, 0)", reopened.TxID(), reopened.PageCount(), reopened.FreePageCount())
	}
}

func Test_File_SetFaultHooks(t *testing.T) {
	t.Run("hooks called on success", func(t *testing.T) {
		var (
			path            = filepath.Join(t.TempDir(), "index")
			d               = openTestDisk(t, path, true)
			writeCalls      int
			syncCalls       int
			superblockCalls int
			pages           = makePatternPages(DataStart, 2)
		)

		defer closeTestDisk(t, d)
		d.SetFaultHooks(
			func(offset uint64, data []byte) error {
				writeCalls++
				if offset != DataStart || !bytes.Equal(data, pages) {
					t.Fatalf("writeFn got offset=%d len=%d, want offset=%d len=%d", offset, len(data), DataStart, len(pages))
				}
				_, err := d.file.WriteAt(data, int64(offset))
				return err
			},
			func() error {
				syncCalls++
				return d.file.Sync()
			},
			func(offset uint64, page []byte, write func([]byte) (int, error)) error {
				superblockCalls++
				if offset != PageSize || len(page) != PageSize {
					t.Fatalf("superblockWriteFn got offset=%d len=%d", offset, len(page))
				}
				_, err := write(page)
				return err
			},
		)

		if err := d.Commit(DataStart, pages); err != nil {
			t.Fatal(err)
		}
		if writeCalls != 1 || syncCalls != 2 || superblockCalls != 1 {
			t.Fatalf("hook calls = (write=%d, sync=%d, superblock=%d), want (1, 2, 1)", writeCalls, syncCalls, superblockCalls)
		}
	})

	t.Run("hook errors fail closed", func(t *testing.T) {
		var (
			errWrite      = errors.New("injected write error")
			errSuperblock = errors.New("injected superblock error")
		)

		t.Run("writeFn error", func(t *testing.T) {
			var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
			defer closeTestDisk(t, d)
			d.SetFaultHooks(
				func(uint64, []byte) error { return errWrite },
				nil,
				nil,
			)

			var page [PageSize]byte
			if err := d.Commit(DataStart, page[:]); !errors.Is(err, errWrite) || !errors.Is(d.WriteError(), errWrite) {
				t.Fatalf("Commit error=%v, WriteError=%v, want %v", err, d.WriteError(), errWrite)
			}
		})

		t.Run("superblockWriteFn error", func(t *testing.T) {
			var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
			defer closeTestDisk(t, d)
			d.SetFaultHooks(
				nil,
				nil,
				func(uint64, []byte, func([]byte) (int, error)) error { return errSuperblock },
			)

			var page [PageSize]byte
			if err := d.Commit(DataStart, page[:]); !errors.Is(err, errSuperblock) || !errors.Is(d.WriteError(), errSuperblock) {
				t.Fatalf("Commit error=%v, WriteError=%v, want %v", err, d.WriteError(), errSuperblock)
			}
		})
	})
}

func Test_File_BlockWrites(t *testing.T) {
	var (
		d          = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		errBlocked = errors.New("uncertain publication")
		page       [PageSize]byte
	)

	defer closeTestDisk(t, d)
	d.BlockWrites(errBlocked)
	if !errors.Is(d.WriteError(), errBlocked) {
		t.Fatalf("WriteError = %v, want %v", d.WriteError(), errBlocked)
	}
	if err := d.Reclaim([]uint64{DataStart}); !errors.Is(err, errBlocked) {
		t.Fatalf("Reclaim = %v, want %v", err, errBlocked)
	}
	if _, err := d.StageCommit(DataStart, page[:]); !errors.Is(err, errBlocked) {
		t.Fatalf("StageCommit = %v, want %v", err, errBlocked)
	}
	if _, err := d.StageCommitPages(DataStart, []uint64{DataStart}, page[:]); !errors.Is(err, errBlocked) {
		t.Fatalf("StageCommitPages = %v, want %v", err, errBlocked)
	}
	if err := d.PublishCommit(PendingCommit{staged: true}); !errors.Is(err, errBlocked) {
		t.Fatalf("PublishCommit = %v, want %v", err, errBlocked)
	}
	if err := d.Commit(DataStart, page[:]); !errors.Is(err, errBlocked) {
		t.Fatalf("Commit = %v, want %v", err, errBlocked)
	}
	if err := d.CommitBuilt(0, DataStart); !errors.Is(err, errBlocked) {
		t.Fatalf("CommitBuilt = %v, want %v", err, errBlocked)
	}
}

func Test_File_CommitBuilt(t *testing.T) {
	t.Run("empty index succeeds", func(t *testing.T) {
		var (
			path = filepath.Join(t.TempDir(), "index")
			d    = openTestDisk(t, path, true)
		)

		if err := d.CommitBuilt(0, DataStart); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}
		if d.TxID() != 2 || d.PageCount() != 2 || d.NextOffset() != DataStart {
			closeTestDisk(t, d)
			t.Fatalf("after CommitBuilt(0, DataStart): tx=%d, pages=%d, next=%d", d.TxID(), d.PageCount(), d.NextOffset())
		}
		closeTestDisk(t, d)

		reopened := openTestDisk(t, path, false)
		defer closeTestDisk(t, reopened)
		if reopened.Metadata() != (Metadata{TxID: 2, Root: 0, PageCount: 2}) {
			t.Fatalf("reopened metadata = %+v", reopened.Metadata())
		}
	})

	t.Run("invalid arguments return ErrInvalidCommit", func(t *testing.T) {
		type testcase struct {
			name string
			prep func(t *testing.T, d *File)
			root uint64
			end  uint64
		}

		var tests = []testcase{
			{
				name: "unaligned end",
				root: DataStart,
				end:  DataStart + 1,
			},
			{
				name: "end below DataStart",
				root: 0,
				end:  PageSize,
			},
			{
				name: "end exceeds MaxInt64",
				root: 0,
				end:  uint64(math.MaxInt64) + 1,
			},
			{
				name: "root out of range",
				root: DataStart + PageSize,
				end:  DataStart + PageSize,
			},
			{
				name: "non-fresh nextOffset",
				prep: func(t *testing.T, d *File) {
					var page [PageSize]byte
					if err := d.Commit(DataStart, page[:]); err != nil {
						t.Fatal(err)
					}
				},
				root: DataStart,
				end:  DataStart + 2*PageSize,
			},
			{
				name: "non-fresh TxID with DataStart offset",
				prep: func(t *testing.T, d *File) {
					if err := d.Commit(0, nil); err != nil {
						t.Fatal(err)
					}
				},
				root: 0,
				end:  DataStart,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
				defer closeTestDisk(t, d)
				if tt.prep != nil {
					tt.prep(t, d)
				}
				if err := d.CommitBuilt(tt.root, tt.end); !errors.Is(err, ErrInvalidCommit) {
					t.Fatalf("CommitBuilt(%d, %d) = %v, want ErrInvalidCommit", tt.root, tt.end, err)
				}
			})
		}
	})

	t.Run("writeErr guard", func(t *testing.T) {
		var (
			d          = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
			errBlocked = errors.New("blocked")
		)

		defer closeTestDisk(t, d)
		d.BlockWrites(errBlocked)
		if err := d.CommitBuilt(0, DataStart); !errors.Is(err, errBlocked) {
			t.Fatalf("CommitBuilt = %v, want %v", err, errBlocked)
		}
	})

	t.Run("syncData hook error", func(t *testing.T) {
		var (
			d           = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
			errDataSync = errors.New("injected data sync error")
			pages       = makePatternPages(DataStart, 1)
		)

		defer closeTestDisk(t, d)
		if err := d.WritePages(DataStart, pages); err != nil {
			t.Fatal(err)
		}

		d.SetFaultHooks(nil, func() error { return errDataSync }, nil)
		if err := d.CommitBuilt(DataStart, DataStart+PageSize); !errors.Is(err, errDataSync) || !errors.Is(d.WriteError(), errDataSync) {
			t.Fatalf("CommitBuilt error=%v, WriteError=%v, want %v", err, d.WriteError(), errDataSync)
		}
	})

	t.Run("publish superblock error", func(t *testing.T) {
		var (
			d          = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
			errPublish = errors.New("injected publish error")
			pages      = makePatternPages(DataStart, 1)
		)

		defer closeTestDisk(t, d)
		if err := d.WritePages(DataStart, pages); err != nil {
			t.Fatal(err)
		}

		d.SetFaultHooks(
			nil,
			nil,
			func(uint64, []byte, func([]byte) (int, error)) error { return errPublish },
		)
		if err := d.CommitBuilt(DataStart, DataStart+PageSize); !errors.Is(err, errPublish) || !errors.Is(d.WriteError(), errPublish) {
			t.Fatalf("CommitBuilt error=%v, WriteError=%v, want %v", err, d.WriteError(), errPublish)
		}
	})
}

func Test_File_recover_truncated(t *testing.T) {
	type testcase struct {
		name string
		size int
	}

	var tests = []testcase{
		{name: "empty file", size: 0},
		{name: "single superblock page", size: PageSize},
		{name: "one byte short of DataStart", size: DataStart - 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var path = filepath.Join(t.TempDir(), "index")
			if err := os.WriteFile(path, make([]byte, tt.size), 0o600); err != nil {
				t.Fatal(err)
			}

			var d, err = NewFile(path, false)
			if d != nil {
				closeTestDisk(t, d)
			}
			if !errors.Is(err, errInvalidSuperblocks) {
				t.Fatalf("NewFile error = %v, want %v", err, errInvalidSuperblocks)
			}
		})
	}
}

func Test_File_EdgeErrors(t *testing.T) {
	t.Run("Reclaim empty and invalid offsets", func(t *testing.T) {
		var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		defer closeTestDisk(t, d)
		if err := d.Reclaim(nil); err != nil {
			t.Fatalf("Reclaim(nil) = %v, want nil", err)
		}
		for _, off := range []uint64{0, PageSize, DataStart + 1, d.Metadata().PageCount * PageSize} {
			if err := d.Reclaim([]uint64{off}); !errors.Is(err, errInvalidPageOffset) {
				t.Fatalf("Reclaim(%d) = %v, want %v", off, err, errInvalidPageOffset)
			}
		}
	})

	t.Run("StageCommit overflow and coalesced write errors", func(t *testing.T) {
		var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		defer closeTestDisk(t, d)
		var origNext = d.nextOffset
		d.nextOffset = math.MaxInt64 - PageSize + 1
		var page [PageSize]byte
		if _, err := d.StageCommit(0, page[:]); !errors.Is(err, ErrInvalidCommit) {
			t.Fatalf("StageCommit overflow = %v, want ErrInvalidCommit", err)
		}
		d.nextOffset = origNext

		var errWrite = errors.New("coalesced write fail")
		d.SetFaultHooks(func(uint64, []byte) error { return errWrite }, nil, nil)
		if _, err := d.StageCommitPages(DataStart, []uint64{DataStart}, page[:]); !errors.Is(err, errWrite) {
			t.Fatalf("StageCommitPages sequential error = %v, want %v", err, errWrite)
		}
	})

	t.Run("parallel coalesced write error and closed file errors", func(t *testing.T) {
		var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		commitPagesTo(t, d, DataStart+1600*PageSize)

		var reclaim = make([]uint64, 0, 9*128)
		for runIdx := range 9 {
			var base = DataStart + uint64(runIdx*150)*PageSize
			for j := range 128 {
				reclaim = append(reclaim, base+uint64(j)*PageSize)
			}
		}

		if err := d.Reclaim(reclaim); err != nil {
			closeTestDisk(t, d)
			t.Fatal(err)
		}

		var alloc = d.MakeAllocator()
		var offsets = make([]uint64, 9*128)
		for i := range offsets {
			offsets[i] = alloc.Next()
		}

		var pages = make([]byte, len(offsets)*PageSize)
		if err := d.file.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := d.StageCommitPages(offsets[0], offsets, pages); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("parallel StageCommitPages on closed file = %v, want os.ErrClosed", err)
		}
		if err := d.Close(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Close on closed file = %v, want os.ErrClosed", err)
		}
	})

	t.Run("mapSegments guards", func(t *testing.T) {
		var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		commitPagesTo(t, d, segmentSize)
		// targetCount <= curCount updates nextMapSize without error.
		d.mapSegments(segmentSize)
		if d.nextMapSize.Load() != 2*segmentSize {
			closeTestDisk(t, d)
			t.Fatalf("nextMapSize = %d, want %d", d.nextMapSize.Load(), 2*segmentSize)
		}
		// mapFn error disables further mapping.
		d.mapFn = func(int64, int) ([]byte, error) {
			return nil, errors.New("stop")
		}
		d.mapSegments(2 * segmentSize)
		if !d.mapDisabled {
			closeTestDisk(t, d)
			t.Fatal("expected mapDisabled after mapFn error")
		}
		// mapSegments after Close is a no-op.
		closeTestDisk(t, d)
		d.mapSegments(2 * segmentSize)
	})

	t.Run("mapCommitted stat fallback", func(t *testing.T) {
		var d = openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
		defer closeTestDisk(t, d)
		var pages = makePatternPages(DataStart, int((segmentSize-DataStart)/PageSize))
		if _, err := d.file.WriteAt(pages, DataStart); err != nil {
			t.Fatal(err)
		}
		d.written = DataStart
		d.mapCommitted(segmentSize)
		if segmentCount(d) != 1 {
			t.Fatalf("mapped segments = %d, want 1", segmentCount(d))
		}
	})
}
