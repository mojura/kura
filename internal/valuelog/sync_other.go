//go:build !darwin && !linux

package valuelog

import "os"

func syncFile(file *os.File, mode SyncMode) (err error) {
	switch mode {
	case SyncNone:
		return nil
	default:
		return file.Sync()
	}
}
