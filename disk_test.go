package kura

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func Test_disk_commit(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "index")
	d := openTestDisk(t, path, true)
	if d.meta != (superblock{pageCount: 2}) || d.nextOffset != dataStart {
		t.Fatalf("initial metadata = %+v, next page = %d", d.meta, d.nextOffset)
	}

	var pages [2 * pageSize]byte
	pages[0] = 11
	pages[pageSize] = 22
	if err := d.commit(dataStart, pages[:]); err != nil {
		t.Fatal(err)
	}

	var latest = d.nextOffset
	pages[0] = 33
	if err := d.commit(latest, pages[:pageSize]); err != nil {
		t.Fatal(err)
	}

	if d.metaOffset != 0 {
		t.Fatalf("superblock offset after two commits = %d, want 0", d.metaOffset)
	}

	closeTestDisk(t, d)
	d = openTestDisk(t, path, false)
	defer closeTestDisk(t, d)
	if d.meta != (superblock{txID: 2, rootPageOffset: latest, pageCount: 5}) {
		t.Fatalf("recovered metadata = %+v", d.meta)
	}

	for i, want := range []byte{11, 22, 33} {
		p, err := d.read(uint64(dataStart + i*pageSize))
		if err != nil {
			t.Fatal(err)
		}

		if p[0] != want {
			t.Errorf("page %d begins with %d, want %d", i, p[0], want)
		}
	}
}

func Test_disk_recover(t *testing.T) {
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
		{name: "new root page truncated", truncateTo: dataStart + pageSize + 1, wantTxID: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var path = filepath.Join(t.TempDir(), "index")
			d := openTestDisk(t, path, true)
			var pages [pageSize]byte
			if err := d.commit(d.nextOffset, pages[:]); err != nil {
				t.Fatal(err)
			}

			if err := d.commit(d.nextOffset, pages[:]); err != nil {
				t.Fatal(err)
			}

			if tt.damage != nil {
				var offset = d.metaOffset
				if tt.older {
					offset = pageSize - offset
				}

				if _, err := d.file.WriteAt(tt.damage, int64(offset)+tt.damageAt); err != nil {
					t.Fatal(err)
				}
			}

			if tt.truncateTo != 0 {
				if err := d.file.Truncate(tt.truncateTo); err != nil {
					t.Fatal(err)
				}
			}

			closeTestDisk(t, d)
			d = openTestDisk(t, path, false)
			defer closeTestDisk(t, d)
			var root = dataStart + (tt.wantTxID-1)*pageSize
			if d.meta.txID != tt.wantTxID || d.meta.rootPageOffset != root {
				t.Fatalf("recovered metadata = %+v, want TxID %d, root %d", d.meta, tt.wantTxID, root)
			}

			if d.nextOffset != dataStart+2*pageSize {
				t.Fatalf("next page offset = %d, want %d", d.nextOffset, dataStart+2*pageSize)
			}
		})
	}
}

func Test_disk_rejectsInvalidSuperblocks(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "index")
	if err := os.WriteFile(path, make([]byte, dataStart), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := newDisk(path, false); !errors.Is(err, errInvalidSuperblocks) {
		t.Fatalf("newDisk error = %v, want %v", err, errInvalidSuperblocks)
	}
}

func Test_disk_commitAfterPartialTail(t *testing.T) {
	var path = filepath.Join(t.TempDir(), "index")
	d := openTestDisk(t, path, true)
	if _, err := d.file.WriteAt([]byte{42}, dataStart); err != nil {
		t.Fatal(err)
	}

	closeTestDisk(t, d)
	d = openTestDisk(t, path, false)
	if err := d.commit(0, nil); err != nil {
		t.Fatal(err)
	}

	closeTestDisk(t, d)
	d = openTestDisk(t, path, false)
	defer closeTestDisk(t, d)
	if d.meta != (superblock{txID: 1, pageCount: 2}) || d.nextOffset != dataStart+pageSize {
		t.Fatalf("recovered metadata = %+v, next page = %d", d.meta, d.nextOffset)
	}

	var p page
	p[0] = 99
	if err := d.commit(d.nextOffset, p[:]); err != nil {
		t.Fatal(err)
	}

	orphan, err := d.read(dataStart)
	if err != nil {
		t.Fatal(err)
	}

	if orphan[0] != 42 {
		t.Fatalf("orphan tail begins with %d, want 42", orphan[0])
	}
}

func Test_disk_rejectsInvalidOffsets(t *testing.T) {
	d := openTestDisk(t, filepath.Join(t.TempDir(), "index"), true)
	defer closeTestDisk(t, d)
	for _, offset := range []uint64{0, pageSize, dataStart + 1, ^uint64(0)} {
		if _, err := d.read(offset); !errors.Is(err, errInvalidPageOffset) {
			t.Errorf("read(%d) error = %v, want %v", offset, err, errInvalidPageOffset)
		}
	}

	if _, err := d.read(dataStart); !errors.Is(err, io.EOF) {
		t.Errorf("read beyond EOF error = %v, want %v", err, io.EOF)
	}

	var p page
	if err := d.commit(dataStart, p[:3]); !errors.Is(err, errInvalidCommit) {
		t.Errorf("commit partial page error = %v, want %v", err, errInvalidCommit)
	}

	if err := d.commit(dataStart+pageSize, p[:]); !errors.Is(err, errInvalidCommit) {
		t.Errorf("commit out-of-bounds root error = %v, want %v", err, errInvalidCommit)
	}
}

func openTestDisk(t *testing.T, path string, create bool) *disk {
	t.Helper()
	d, err := newDisk(path, create)
	if err != nil {
		t.Fatal(err)
	}

	return d
}

func closeTestDisk(t *testing.T, d *disk) {
	t.Helper()
	if err := d.close(); err != nil {
		t.Error(err)
	}
}
