package disk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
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
