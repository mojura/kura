package tree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Builder_BuildLevels(t *testing.T) {
	type buildCase struct {
		name      string
		count     int
		keySize   int
		useEmpty  bool
		wantDepth int
	}

	var tests = []buildCase{
		{
			name:      "empty",
			count:     0,
			wantDepth: 0,
		},
		{
			name:      "single leaf with empty key",
			count:     5,
			keySize:   16,
			useEmpty:  true,
			wantDepth: 1,
		},
		{
			name:      "multi-level branches and buffer flush",
			count:     300,
			keySize:   1000,
			wantDepth: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				pages  = make(map[uint64]*disk.Page)
				writes int
			)

			var b = MakeBuilder(func(offset uint64, data []byte) error {
				writes++
				if offset%disk.PageSize != 0 || len(data)%disk.PageSize != 0 {
					t.Fatalf("unaligned write offset=%d len=%d", offset, len(data))
				}

				for i := 0; i < len(data); i += disk.PageSize {
					var p disk.Page
					copy(p[:], data[i:i+disk.PageSize])
					pages[offset+uint64(i)] = &p
				}

				return nil
			})

			var entries = make([]Entry, tt.count)
			for i := range tt.count {
				var (
					key []byte
					val []byte
					ref valuelog.Ref
				)

				switch {
				case tt.useEmpty && i == 0:
					key = []byte{}
				default:
					key = make([]byte, tt.keySize)
					binary.BigEndian.PutUint32(key, uint32(i+1))
				}

				switch i%5 == 0 {
				case true:
					ref = valuelog.Ref{Offset: uint64(i+1) * 64, Length: valuelog.InlineLimit + 10}
				default:
					val = bytes.Repeat([]byte{byte(i)}, 32)
				}

				if err := b.Add(key, val, ref); err != nil {
					t.Fatalf("Add(%d) error = %v", i, err)
				}

				entries[i] = Entry{Key: key, Value: val, Ref: ref}
			}

			var root, end, err = b.Finish()
			if err != nil {
				t.Fatalf("Finish() error = %v", err)
			}

			if tt.count == 0 {
				if root != 0 || end != disk.DataStart || writes != 0 {
					t.Fatalf("empty build got root=%d end=%d writes=%d, want 0, %d, 0", root, end, writes, disk.DataStart)
				}

				return
			}

			if root == 0 || end <= disk.DataStart {
				t.Fatalf("Finish() returned root=%d end=%d", root, end)
			}

			var read Reader = func(offset uint64) (*disk.Page, error) {
				var p, ok = pages[offset]
				if !ok {
					return nil, errInvalidNode
				}

				return p, nil
			}

			// Verify tree depth matches expectation.
			var (
				depth = 1
				cur   = root
			)

			for {
				var n Node
				if n, err = read.ReadNode(cur); err != nil {
					t.Fatalf("ReadNode(%d) error = %v", cur, err)
				}
				if !n.IsBranch() {
					break
				}

				depth++
				if cur, err = n.Child(0, cur); err != nil {
					t.Fatalf("Child(0) error = %v", err)
				}
			}

			if depth != tt.wantDepth {
				t.Fatalf("tree depth = %d, want %d", depth, tt.wantDepth)
			}

			// Verify full iterator scan and point lookups.
			var it Iterator
			if it, err = MakeIterator(read, root, nil); err != nil {
				t.Fatalf("MakeIterator() error = %v", err)
			}

			for i, want := range entries {
				var got, found, nextErr = it.Next()
				if nextErr != nil || !found {
					t.Fatalf("Next(%d) = (%v, %t, %v)", i, got, found, nextErr)
				}
				if !bytes.Equal(got.Key, want.Key) || !bytes.Equal(got.Value, want.Value) || got.Ref != want.Ref {
					t.Fatalf("entry %d mismatch: got %+v, want %+v", i, got, want)
				}
			}

			if _, found, nextErr := it.Next(); nextErr != nil || found {
				t.Fatalf("exhausted iterator = (%t, %v), want (false, nil)", found, nextErr)
			}

			for _, idx := range []int{0, tt.count / 2, tt.count - 1} {
				var want = entries[idx]
				var got, found, getErr = read.Get(root, want.Key)
				if getErr != nil || !found || !bytes.Equal(got.Key, want.Key) || !bytes.Equal(got.Value, want.Value) || got.Ref != want.Ref {
					t.Fatalf("Get(%d) = (%+v, %t, %v), want %+v", idx, got, found, getErr, want)
				}
			}
		})
	}
}

func Test_Builder_InvalidCells(t *testing.T) {
	type invalidCase struct {
		name  string
		setup func(*Builder) error
	}

	var noopWrite = func(uint64, []byte) error { return nil }

	var tests = []invalidCase{
		{
			name: "oversized key",
			setup: func(b *Builder) error {
				return b.Add(make([]byte, MaxKeySize+1), nil, valuelog.Ref{})
			},
		},
		{
			name: "oversized inline value",
			setup: func(b *Builder) error {
				return b.Add([]byte("k"), make([]byte, valuelog.InlineLimit+1), valuelog.Ref{})
			},
		},
		{
			name: "external ref length at inline limit",
			setup: func(b *Builder) error {
				return b.Add([]byte("k"), nil, valuelog.Ref{Offset: 64, Length: valuelog.InlineLimit})
			},
		},
		{
			name: "external ref with inline value",
			setup: func(b *Builder) error {
				return b.Add([]byte("k"), []byte("v"), valuelog.Ref{Offset: 64, Length: valuelog.InlineLimit + 1})
			},
		},
		{
			name: "non-zero offset with zero length",
			setup: func(b *Builder) error {
				return b.Add([]byte("k"), nil, valuelog.Ref{Offset: 64, Length: 0})
			},
		},
		{
			name: "duplicate empty key flushed on Finish",
			setup: func(b *Builder) error {
				if err := b.Add([]byte{}, []byte("1"), valuelog.Ref{}); err != nil {
					return err
				}
				if err := b.Add([]byte{}, []byte("2"), valuelog.Ref{}); err != nil {
					return err
				}

				_, _, err := b.Finish()
				return err
			},
		},
		{
			name: "unsorted key flushed during Add",
			setup: func(b *Builder) error {
				var bigVal = make([]byte, valuelog.InlineLimit)
				for i := range 60 {
					var key = make([]byte, 8)
					binary.BigEndian.PutUint64(key, uint64(i+10))
					if err := b.Add(key, bigVal, valuelog.Ref{}); err != nil {
						return err
					}
				}

				// Out-of-order key triggers packNode failure when leaf flushes.
				if err := b.Add([]byte{0}, bigVal, valuelog.Ref{}); err != nil {
					return err
				}

				// Trigger flushLeaf on next oversized leaf.
				for i := range 60 {
					var key = make([]byte, 8)
					binary.BigEndian.PutUint64(key, uint64(i+100))
					if err := b.Add(key, bigVal, valuelog.Ref{}); err != nil {
						return err
					}
				}

				_, _, err := b.Finish()
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b = MakeBuilder(noopWrite)
			if err := tt.setup(&b); !errors.Is(err, errInvalidNode) {
				t.Fatalf("error = %v, want %v", err, errInvalidNode)
			}
		})
	}
}

func Test_Builder_WriteErrors(t *testing.T) {
	var writeErr = errors.New("disk write failed")

	t.Run("error during Finish flushPages", func(t *testing.T) {
		var b = MakeBuilder(func(uint64, []byte) error {
			return writeErr
		})

		if err := b.Add([]byte("a"), []byte("1"), valuelog.Ref{}); err != nil {
			t.Fatal(err)
		}

		if _, _, err := b.Finish(); !errors.Is(err, writeErr) {
			t.Fatalf("Finish() error = %v, want %v", err, writeErr)
		}
	})

	t.Run("error during Add buffer flush", func(t *testing.T) {
		var b = MakeBuilder(func(uint64, []byte) error {
			return writeErr
		})

		// Each entry is ~1073 bytes (3 entries per leaf). 65 leaves exceed compactPageBuffer (64 pages).
		var (
			val = make([]byte, valuelog.InlineLimit)
			err error
		)

		for i := range 200 {
			var key = make([]byte, 1000)
			binary.BigEndian.PutUint32(key, uint32(i+1))
			if err = b.Add(key, val, valuelog.Ref{}); err != nil {
				break
			}
		}

		if !errors.Is(err, writeErr) {
			t.Fatalf("Add() error = %v, want %v", err, writeErr)
		}
	})

	t.Run("error during Finish writeBranches buffer flush", func(t *testing.T) {
		var calls int
		var b = MakeBuilder(func(uint64, []byte) error {
			calls++
			// Fail on the second flush (inside writeBranches when pages buffer fills again).
			if calls == 2 {
				return writeErr
			}

			return nil
		})

		// 380 entries -> 127 leaves: 64 leaves flush during Add (calls==1),
		// remaining 63 leaves + branches fill the buffer during Finish writeBranches (calls==2).
		var val = make([]byte, valuelog.InlineLimit)
		for i := range 380 {
			var key = make([]byte, 1000)
			binary.BigEndian.PutUint32(key, uint32(i+1))
			if err := b.Add(key, val, valuelog.Ref{}); err != nil {
				t.Fatalf("Add(%d) unexpected error = %v", i, err)
			}
		}

		if _, _, err := b.Finish(); !errors.Is(err, writeErr) {
			t.Fatalf("Finish() error = %v, want %v", err, writeErr)
		}
	})

	t.Run("invalid offset returns ErrInvalidCommit", func(t *testing.T) {
		var b = MakeBuilder(func(uint64, []byte) error { return nil })
		b.end = math.MaxInt64

		if err := b.Add([]byte("a"), []byte("1"), valuelog.Ref{}); err != nil {
			t.Fatal(err)
		}

		if _, _, err := b.Finish(); !errors.Is(err, disk.ErrInvalidCommit) {
			t.Fatalf("Finish() error = %v, want %v", err, disk.ErrInvalidCommit)
		}
	})
}
