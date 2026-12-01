package disk

import "testing"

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
