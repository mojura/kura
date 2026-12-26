package disk

import "testing"

func Test_Metadata_CompactionHints(t *testing.T) {
	t.Parallel()

	var (
		original = Metadata{TxID: 4, Root: DataStart, PageCount: 10, DeadPages: 3, DeadValueBytes: 200}
		page     Page
		got      Metadata
	)

	original.encode(&page)
	if !got.decode(&page, 10) || got != original {
		t.Fatalf("round trip: %+v", got)
	}

	var (
		next  = Metadata{TxID: 5, Root: DataStart + PageSize, PageCount: 10}
		newer Page
	)

	next.encode(&newer)
	// An old writer or a torn extension can leave another root's counters.
	copy(newer[36:], page[36:])
	if !got.decode(&newer, 10) || got != next {
		t.Fatalf("stale hints: %+v", got)
	}

	page[48] ^= 1
	original.DeadPages = 0
	original.DeadValueBytes = 0
	if !got.decode(&page, 10) || got != original {
		t.Fatalf("damaged hints: %+v", got)
	}

	next.DeadPages = next.PageCount
	next.DeadValueBytes = 17
	next.encode(&newer)
	next.DeadPages = 0
	if !got.decode(&newer, 10) || got != next {
		t.Fatalf("impossible page count: %+v", got)
	}

	clear(page[36:])
	if !got.decode(&page, 10) || got != original {
		t.Fatalf("legacy header: %+v", got)
	}
}
