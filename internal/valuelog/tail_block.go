package valuelog

// tailBlock caches an immutable prefix [0, len(data)) of one 64 KiB block in
// the trailing unmapped segment.
type tailBlock struct {
	segIdx uint64
	data   []byte
}
