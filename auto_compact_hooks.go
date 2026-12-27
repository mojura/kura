package kura

// AutoCompactHooks controls attempts by the store's automatic compactor.
// Both hooks are optional and run under the compaction lock, outside writer locks. They must
// return promptly and must not call Compact, Close, or other maintenance on
// the same store. Close waits for a running hook.
type AutoCompactHooks struct {
	// Before can refuse an attempt before any replacement files are created.
	// A later qualifying write can trigger another attempt.
	Before func() error

	// After receives each attempt's result, including a refusal from Before.
	// ErrClosed can indicate shutdown. An error can follow publication.
	After func(error)
}
