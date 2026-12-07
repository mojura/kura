package disk

import (
	"slices"
	"testing"
)

func Test_MakePageAllocator(t *testing.T) {
	type testcase struct {
		name       string
		free       []uint64
		nextOffset uint64
		count      int
		want       []uint64
	}

	var tests = []testcase{
		{
			name:       "nil free list bumps nextOffset",
			free:       nil,
			nextOffset: DataStart,
			count:      3,
			want: []uint64{
				DataStart,
				DataStart + PageSize,
				DataStart + 2*PageSize,
			},
		},
		{
			name:       "empty free list bumps nextOffset",
			free:       []uint64{},
			nextOffset: DataStart + 4*PageSize,
			count:      2,
			want: []uint64{
				DataStart + 4*PageSize,
				DataStart + 5*PageSize,
			},
		},
		{
			name: "unsorted and duplicate free offsets coalesce and spill to nextOffset",
			free: []uint64{
				DataStart + 5*PageSize,
				DataStart + 1*PageSize,
				DataStart + 2*PageSize,
				DataStart + 1*PageSize,
				DataStart + 6*PageSize,
			},
			nextOffset: DataStart + 10*PageSize,
			count:      6,
			want: []uint64{
				DataStart + 5*PageSize,
				DataStart + 6*PageSize,
				DataStart + 1*PageSize,
				DataStart + 2*PageSize,
				DataStart + 10*PageSize,
				DataStart + 11*PageSize,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var origFree = slices.Clone(tt.free)
			var alloc = MakePageAllocator(tt.free, tt.nextOffset)
			var got = make([]uint64, tt.count)
			for i := range got {
				got[i] = alloc.Next()
			}

			if !slices.Equal(got, tt.want) {
				t.Fatalf("allocated offsets = %v, want %v", got, tt.want)
			}
			if !slices.Equal(tt.free, origFree) {
				t.Fatalf("MakePageAllocator mutated input slice: got %v, want %v", tt.free, origFree)
			}
		})
	}
}
