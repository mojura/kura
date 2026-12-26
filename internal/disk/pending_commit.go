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

// SetGarbage adds pages retired by this edit and records cumulative dead log bytes.
func (p *PendingCommit) SetGarbage(retiredPages, deadValueBytes uint64) {
	p.meta.DeadPages += retiredPages
	p.meta.DeadValueBytes = deadValueBytes
}
