package valuelog

import (
	"bytes"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func Test_crc32Combine(t *testing.T) {
	type testcase struct {
		name string
		len1 int
		len2 int
	}

	var tests = []testcase{
		{name: "both_empty", len1: 0, len2: 0},
		{name: "first_empty", len1: 0, len2: 65},
		{name: "second_empty", len1: 6, len2: 0},
		{name: "one_byte", len1: 6, len2: 1},
		{name: "inline_limit_minus_one", len1: 10, len2: InlineLimit - 1},
		{name: "inline_limit", len1: 10, len2: InlineLimit},
		{name: "inline_boundary_plus_one", len1: 10, len2: InlineLimit + 1},
		{name: "four_kb", len1: 6, len2: 4 << 10},
		{name: "sixty_four_kb", len1: 17, len2: 64 << 10},
		{name: "one_mb", len1: 6, len2: 1 << 20},
		{name: "four_mb_plus_one", len1: 17, len2: (4 << 20) + 1},
	}

	var rng = rand.New(rand.NewPCG(42, 99))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				part1    = make([]byte, tt.len1)
				part2    = make([]byte, tt.len2)
				combined = make([]byte, tt.len1+tt.len2)
			)

			fillRandom(rng, part1)
			fillRandom(rng, part2)
			copy(combined, part1)
			copy(combined[tt.len1:], part2)

			var (
				crc1 = crc32.Checksum(part1, castagnoliTable)
				crc2 = crc32.Checksum(part2, castagnoliTable)
				got  = crc32Combine(crc1, crc2, int64(len(part2)))
				want = crc32.Checksum(combined, castagnoliTable)
			)

			if got != want {
				t.Fatalf("crc32Combine(%x, %x, %d) = %x, want %x", crc1, crc2, len(part2), got, want)
			}
		})
	}

	t.Run("random_lengths", func(t *testing.T) {
		for range 128 {
			var (
				len1     = rng.IntN(64)
				len2     = rng.IntN(8 << 10)
				part1    = make([]byte, len1)
				part2    = make([]byte, len2)
				combined = make([]byte, len1+len2)
			)

			fillRandom(rng, part1)
			fillRandom(rng, part2)
			copy(combined, part1)
			copy(combined[len1:], part2)

			var (
				crc1 = crc32.Checksum(part1, castagnoliTable)
				crc2 = crc32.Checksum(part2, castagnoliTable)
				got  = crc32Combine(crc1, crc2, int64(len(part2)))
				want = crc32.Checksum(combined, castagnoliTable)
			)

			if got != want {
				t.Fatalf("len1=%d len2=%d: got %x, want %x", len1, len2, got, want)
			}
		}
	})
}

func Test_StreamWriter_CommitAndRead(t *testing.T) {
	type testcase struct {
		name   string
		key    []byte
		chunks []int
	}

	var tests = []testcase{
		{
			name:   "exact_min_external_single_chunk",
			key:    []byte("k1"),
			chunks: []int{InlineLimit + 1},
		},
		{
			name:   "empty_key_multi_chunk",
			key:    nil,
			chunks: []int{17, 33, 19, 1024},
		},
		{
			name:   "long_key_above_stack_buffer",
			key:    bytes.Repeat([]byte{'k'}, streamKeyStackSize+37),
			chunks: []int{0, 128, 0, 4096, 513},
		},
		{
			name:   "multi_segment_payload",
			key:    []byte("big-blob"),
			chunks: []int{2 << 20, 2<<20 + 777, 1 << 20},
		},
	}

	var (
		path = filepath.Join(t.TempDir(), "values.log")
		rng  = rand.New(rand.NewPCG(7, 13))
	)

	v, err := NewLog(path, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := v.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				sw       *StreamWriter
				expected bytes.Buffer
				startOff = v.Size()
			)

			if sw, err = v.BeginStream(tt.key); err != nil {
				t.Fatal(err)
			}

			for _, sz := range tt.chunks {
				var chunk = make([]byte, sz)
				fillRandom(rng, chunk)
				expected.Write(chunk)

				n, writeErr := sw.Write(chunk)
				if writeErr != nil || n != sz {
					t.Fatalf("Write(%d) = (%d, %v)", sz, n, writeErr)
				}
				// Committed size must not advance before Commit.
				if v.Size() != startOff {
					t.Fatalf("log size advanced before Commit: got %d, want %d", v.Size(), startOff)
				}
			}

			ref, commitErr := sw.Commit()
			if commitErr != nil {
				t.Fatal(commitErr)
			}

			var want = expected.Bytes()
			if ref.Offset != startOff || ref.Length != uint32(len(want)) {
				t.Fatalf("ref = %+v, want {Offset:%d Length:%d}", ref, startOff, len(want))
			}

			// Verify via Log.Read with checksum verification.
			got, readErr := v.Read(tt.key, ref, true)
			if readErr != nil {
				t.Fatalf("Read error: %v", readErr)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("Read mismatch: got %d bytes, want %d", len(got), len(want))
			}

			// Verify via Log.ReadView with checksum verification.
			var scratch []byte
			view, viewErr := v.ReadView(tt.key, ref, &scratch, true)
			if viewErr != nil {
				t.Fatalf("ReadView error: %v", viewErr)
			}
			if !bytes.Equal(view, want) {
				t.Fatalf("ReadView mismatch: got %d bytes, want %d", len(view), len(want))
			}

			// Verify via OpenValueSection (SectionReader / ReadAt) with checksum verification.
			mapped, section, secErr := v.OpenValueSection(tt.key, ref, true)
			if secErr != nil {
				t.Fatalf("OpenValueSection error: %v", secErr)
			}
			switch section {
			case nil:
				if !bytes.Equal(mapped, want) {
					t.Fatalf("OpenValueSection mapped mismatch")
				}
			default:
				var secBytes []byte
				if secBytes, secErr = io.ReadAll(section); secErr != nil {
					t.Fatalf("section ReadAll error: %v", secErr)
				}
				if !bytes.Equal(secBytes, want) {
					t.Fatalf("OpenValueSection section mismatch")
				}
			}

			// Writes and commits after Commit must fail with os.ErrClosed.
			if _, wErr := sw.Write([]byte("x")); !errors.Is(wErr, os.ErrClosed) {
				t.Fatalf("Write after Commit = %v, want os.ErrClosed", wErr)
			}
			if _, cErr := sw.Commit(); !errors.Is(cErr, os.ErrClosed) {
				t.Fatalf("Commit after Commit = %v, want os.ErrClosed", cErr)
			}
		})
	}
}

func Test_StreamWriter_Abort(t *testing.T) {
	var (
		path = filepath.Join(t.TempDir(), "values.log")
		v    *Log
		err  error
	)

	if v, err = NewLog(path, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := v.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var (
		firstKey = []byte("first")
		firstVal = bytes.Repeat([]byte{'a'}, 256)
	)

	firstRef, err := v.Append(firstKey, firstVal)
	if err != nil {
		t.Fatal(err)
	}

	var sizeBefore = v.Size()

	sw, err := v.BeginStream([]byte("aborted"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sw.Write(bytes.Repeat([]byte{'x'}, 4096)); err != nil {
		t.Fatal(err)
	}
	if v.Size() != sizeBefore {
		t.Fatalf("size changed before Commit: got %d, want %d", v.Size(), sizeBefore)
	}

	if err = sw.Abort(); err != nil {
		t.Fatal(err)
	}
	// Second Abort is a no-op.
	if err = sw.Abort(); err != nil {
		t.Fatalf("second Abort error: %v", err)
	}
	if v.Size() != sizeBefore {
		t.Fatalf("size after Abort = %d, want %d", v.Size(), sizeBefore)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if uint64(info.Size()) != sizeBefore {
		t.Fatalf("file size after Abort = %d, want %d", info.Size(), sizeBefore)
	}

	// Subsequent append works cleanly at the exact prior offset.
	var (
		nextKey = []byte("next")
		nextVal = bytes.Repeat([]byte{'b'}, 512)
	)

	nextRef, err := v.Append(nextKey, nextVal)
	if err != nil {
		t.Fatal(err)
	}
	if nextRef.Offset != sizeBefore {
		t.Fatalf("nextRef.Offset = %d, want %d", nextRef.Offset, sizeBefore)
	}

	assertLogRead(t, v, firstKey, firstRef, firstVal)
	assertLogRead(t, v, nextKey, nextRef, nextVal)
}

func Test_StreamWriter_InlineLimitReject(t *testing.T) {
	var v = openTestLog(t)
	sw, err := v.BeginStream([]byte("small"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err = sw.Write(bytes.Repeat([]byte{'s'}, InlineLimit)); err != nil {
		t.Fatal(err)
	}
	if _, err = sw.Commit(); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("Commit at InlineLimit = %v, want ErrInvalidRecord", err)
	}
	if err = sw.Abort(); err != nil {
		t.Fatalf("Abort after rejected Commit = %v", err)
	}
	if v.Size() != 0 {
		t.Fatalf("size after Abort = %d, want 0", v.Size())
	}
}

func Test_StreamWriter_ErrorPaths(t *testing.T) {
	t.Run("oversized key rejected", func(t *testing.T) {
		var v = openTestLog(t)
		if _, err := v.BeginStream(make([]byte, math.MaxUint16+1)); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("BeginStream(oversized key) = %v, want %v", err, ErrInvalidRecord)
		}
	})

	t.Run("offset overflow rejected", func(t *testing.T) {
		var v = openTestLog(t)
		v.size.Store(math.MaxInt64 - 2)
		if _, err := v.BeginStream([]byte("overflow")); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("BeginStream(overflow) = %v, want %v", err, ErrInvalidRecord)
		}
	})

	t.Run("write overflow past MaxUint32 rejected", func(t *testing.T) {
		var v = openTestLog(t)
		sw, err := v.BeginStream([]byte("key"))
		if err != nil {
			t.Fatal(err)
		}

		sw.valLen = math.MaxUint32 - 4
		if _, err = sw.Write([]byte("12345")); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("Write overflow = %v, want %v", err, ErrInvalidRecord)
		}
		if err = sw.Abort(); err != nil {
			t.Fatalf("Abort = %v", err)
		}
	})

	t.Run("commit under InlineLimit rejected", func(t *testing.T) {
		type testcase struct {
			name string
			size int
		}

		var tests = []testcase{
			{name: "zero bytes", size: 0},
			{name: "one byte", size: 1},
			{name: "exact InlineLimit", size: InlineLimit},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var v = openTestLog(t)
				sw, err := v.BeginStream([]byte("small"))
				if err != nil {
					t.Fatal(err)
				}

				if tt.size > 0 {
					if _, err = sw.Write(bytes.Repeat([]byte{'a'}, tt.size)); err != nil {
						t.Fatal(err)
					}
				}
				if _, err = sw.Commit(); !errors.Is(err, ErrInvalidRecord) {
					t.Fatalf("Commit(%d bytes) = %v, want %v", tt.size, err, ErrInvalidRecord)
				}
				if err = sw.Abort(); err != nil {
					t.Fatalf("first Abort = %v", err)
				}
				if err = sw.Abort(); err != nil {
					t.Fatalf("double Abort = %v", err)
				}
			})
		}
	})

	t.Run("closed log file errors", func(t *testing.T) {
		var path = filepath.Join(t.TempDir(), "values.log")
		v, err := NewLog(path, true)
		if err != nil {
			t.Fatal(err)
		}

		sw, err := v.BeginStream([]byte("k"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = sw.Write(bytes.Repeat([]byte{'x'}, InlineLimit+1)); err != nil {
			t.Fatal(err)
		}
		if err = v.Close(); err != nil {
			t.Fatal(err)
		}

		if _, err = v.BeginStream([]byte("closed")); !errors.Is(err, os.ErrClosed) || !strings.Contains(err.Error(), "begin value stream") {
			t.Fatalf("BeginStream on closed file = %v, want wrapped os.ErrClosed", err)
		}
		if _, err = sw.Write([]byte("more")); !errors.Is(err, os.ErrClosed) || !strings.Contains(err.Error(), "write value stream") {
			t.Fatalf("Write on closed file = %v, want wrapped os.ErrClosed", err)
		}
		if _, err = sw.Commit(); !errors.Is(err, os.ErrClosed) || !strings.Contains(err.Error(), "commit value stream header") {
			t.Fatalf("Commit on closed file = %v, want wrapped os.ErrClosed", err)
		}
		if err = sw.Abort(); !errors.Is(err, os.ErrClosed) || !strings.Contains(err.Error(), "abort value stream") {
			t.Fatalf("Abort on closed file = %v, want wrapped os.ErrClosed", err)
		}
	})
}

func fillRandom(rng *rand.Rand, dst []byte) {
	var i int
	for i+8 <= len(dst) {
		var u = rng.Uint64()
		dst[i] = byte(u)
		dst[i+1] = byte(u >> 8)
		dst[i+2] = byte(u >> 16)
		dst[i+3] = byte(u >> 24)
		dst[i+4] = byte(u >> 32)
		dst[i+5] = byte(u >> 40)
		dst[i+6] = byte(u >> 48)
		dst[i+7] = byte(u >> 56)
		i += 8
	}

	for ; i < len(dst); i++ {
		dst[i] = byte(rng.Uint32())
	}
}
