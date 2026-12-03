package disk

import (
	"bytes"
	"encoding/binary"
	"testing"
)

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
