package disk

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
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
