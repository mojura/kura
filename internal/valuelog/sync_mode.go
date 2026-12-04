package valuelog

// SyncMode controls how Log flushes appended records to durable storage.
type SyncMode uint8

const (
	// SyncFull flushes writes using full durability barriers (F_FULLFSYNC on
	// macOS, fdatasync on Linux, os.File.Sync elsewhere).
	SyncFull SyncMode = iota
	// SyncNormal flushes writes to OS-crash-safe storage (fsync without
	// F_FULLFSYNC on macOS, fdatasync on Linux, os.File.Sync elsewhere).
	SyncNormal
	// SyncNone skips per-commit file syncs while preserving write ordering.
	SyncNone
)

// Valid reports whether m is a recognized SyncMode.
func (m SyncMode) Valid() (ok bool) {
	return m <= SyncNone
}
