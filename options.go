package kura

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
