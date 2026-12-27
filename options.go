package kura

const (
	defaultAutoCompactMinBytes  int64   = 16 << 20
	defaultAutoCompactDeadRatio float64 = 0.5
)

// Options configures Store behavior. The zero value uses the defaults.
type Options struct {
	// VerifyValueChecksum verifies value-log CRC32C checksums on Get, View,
	// Read, and Cursor reads. When false (the default), hot reads still
	// validate record bounds, header lengths, and key association, while payload
	// corruption may go undetected until compaction or a verified read.
	// Compaction always verifies value-log checksums regardless of this setting.
	VerifyValueChecksum bool

	// SyncMode controls per-commit durability barriers. The zero value
	// (SyncFull) provides strict full durability.
	SyncMode SyncMode

	// DisableAutoCompact disables automatic background compaction when true.
	DisableAutoCompact bool

	// AutoCompactMinBytes sets the minimum combined index and value-log size in
	// bytes before automatic compaction can trigger. When <= 0, it defaults to
	// 16 MiB.
	AutoCompactMinBytes int64

	// AutoCompactDeadRatio sets the minimum ratio of estimated dead bytes
	// (retired index pages and unreachable value-log records) to combined
	// index and value-log size required to trigger automatic compaction.
	// When <= 0, it defaults to 0.5. Values above 1 are clamped to 1.
	AutoCompactDeadRatio float64

	// AutoCompactHooks is copied at open and applies only to automatic compaction.
	AutoCompactHooks *AutoCompactHooks
}
