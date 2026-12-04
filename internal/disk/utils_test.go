package disk

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
)

func Test_mergeFreeRuns(t *testing.T) {
	var existing = []pageRun{
		{start: DataStart + PageSize, count: 2},
		{start: DataStart + 4*PageSize, count: 0}, // skipped tombstone
		{start: DataStart + 6*PageSize, count: 1},
	}
	var added = []uint64{
		DataStart + 7*PageSize,
		DataStart + 3*PageSize, // bridges existing[0] (1,2) and (6,1) if 4,5 also present
		DataStart + 3*PageSize, // duplicate
		DataStart + 2*PageSize, // overlaps existing[0]
		DataStart + 9*PageSize,
	}

	got, total := mergeFreeRuns(nil, existing, added)
	var want = []pageRun{
		{start: DataStart + PageSize, count: 3},   // 1, 2, 3
		{start: DataStart + 6*PageSize, count: 2}, // 6, 7
		{start: DataStart + 9*PageSize, count: 1}, // 9
	}
	if total != 6 || !slices.Equal(got, want) {
		t.Fatalf("mergeFreeRuns = (%+v, %d), want (%+v, 6)", got, total, want)
	}
}

func openTestDisk(t *testing.T, path string, create bool) (d *File) {
	t.Helper()
	var err error
	if d, err = NewFile(path, create); err != nil {
		t.Fatal(err)
	}

	return d
}

func closeTestDisk(t *testing.T, d *File) {
	t.Helper()
	if err := d.Close(); err != nil {
		t.Error(err)
	}
}

func makePatternPages(startOffset uint64, count int) (pages []byte) {
	pages = make([]byte, count*PageSize)
	for i := range count {
		var pageOffset = startOffset + uint64(i)*PageSize
		var at = i * PageSize
		binary.LittleEndian.PutUint64(pages[at:], pageOffset)
		binary.LittleEndian.PutUint64(pages[at+PageSize-8:], ^pageOffset)
	}

	return pages
}

func commitPagesTo(t testing.TB, d *File, targetEnd uint64) {
	t.Helper()
	var start = d.NextOffset()
	if targetEnd <= start {
		return
	}

	var count = int((targetEnd - start) / PageSize)
	var pages = makePatternPages(start, count)
	if err := d.Commit(targetEnd-PageSize, pages); err != nil {
		t.Fatal(err)
	}
}

func segmentCount(d *File) (count int) {
	if table := d.segments.Load(); table != nil {
		return len(*table)
	}

	return 0
}

func assertDiskPage(t testing.TB, d *File, offset uint64, wantMapped bool) {
	t.Helper()
	var want Page
	binary.LittleEndian.PutUint64(want[:], offset)
	binary.LittleEndian.PutUint64(want[PageSize-8:], ^offset)

	mapped, ok := d.ReadMapped(offset)
	if ok != wantMapped {
		t.Fatalf("ReadMapped(%d) ok = %t, want %t", offset, ok, wantMapped)
	}
	if ok && !bytes.Equal(mapped[:], want[:]) {
		t.Fatalf("ReadMapped(%d) content mismatch", offset)
	}

	got, err := d.Read(offset)
	if err != nil {
		t.Fatalf("Read(%d) error = %v", offset, err)
	}
	if !bytes.Equal(got[:], want[:]) {
		t.Fatalf("Read(%d) content mismatch", offset)
	}
	if ok && got != mapped {
		t.Fatalf("Read(%d) did not return mapped page pointer", offset)
	}
}
