package disk

// PendingCommit holds validated commit state staged before superblock publication.
type PendingCommit struct {
	meta        Metadata
	end         uint64
	reusedPages uint64
	usedRuns    int
	remRun      pageRun
	allocGen    uint64
	staged      bool
}
