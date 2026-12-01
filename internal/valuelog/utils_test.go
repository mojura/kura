package valuelog

import (
	"path/filepath"
	"testing"
)

func openTestLog(t testing.TB) (v *Log) {
	t.Helper()
	var err error
	if v, err = NewLog(filepath.Join(t.TempDir(), "values.log"), true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := v.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	return v
}
