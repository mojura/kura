package disk

// PendingCommit holds validated commit state staged before superblock publication.
type PendingCommit struct {
	meta   Metadata
	end    uint64
	staged bool
}
