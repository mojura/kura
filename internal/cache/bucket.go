package cache

func newCacheBucket(count int) (out *cacheBucket) {
	if count == 1 {
		// Publish the slice header and its only entry in one allocation.
		var singleton struct {
			frames cacheBucket
			entry  [1]*cacheFrame
		}

		singleton.frames = singleton.entry[:]
		return &singleton.frames
	}

	var frames = make(cacheBucket, count)
	return &frames
}

type cacheBucket []*cacheFrame
