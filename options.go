package kura

// SyncMode controls how Store flushes committed writes to durable storage.
// The zero value is SyncFull.
type SyncMode uint8

const (
	// SyncFull enforces strict full crash durability on every commit using
	// F_FULLFSYNC on macOS (via os.File.Sync), fdatasync on Linux, and
	// os.File.Sync on other platforms. This is the default.
	SyncFull SyncMode = iota
	// SyncNormal enforces OS-crash-safe durability on every commit while
	// preserving the strict write+sync ordering barrier (value log and index
	// pages before the superblock). On macOS it uses syscall.Fsync without
	// F_FULLFSYNC disk-cache flushes (matching SQLite PRAGMA synchronous =
	// NORMAL); on Linux it uses fdatasync; on other platforms it uses
	// os.File.Sync.
	SyncNormal
	// SyncNone skips per-commit file syncs while preserving strict write
	// ordering (value log and index pages before the superblock). Intended for
	// ephemeral or bulk-load workloads.
	SyncNone
)

// Valid reports whether m is a recognized SyncMode.
func (m SyncMode) Valid() (ok bool) {
	return m <= SyncNone
}

// Options configures Store behavior. The zero value uses the defaults.
type Options struct {
	// VerifyValueChecksum verifies value-log CRC32C checksums on Get, View,
	// Read, and Iterator reads. When false (the default), hot reads still
	// validate record bounds, header lengths, and key association, while payload
	// corruption may go undetected until compaction or a verified read.
	// Compaction always verifies value-log checksums regardless of this setting.
	VerifyValueChecksum bool

	// SyncMode controls per-commit durability barriers. The zero value
	// (SyncFull) provides strict full durability.
	SyncMode SyncMode
}
