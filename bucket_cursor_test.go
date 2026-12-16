package kura

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
)

func collectBucketCursorForward(t *testing.T, c *BucketCursor) (out []string) {
	t.Helper()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		if v != nil {
			t.Fatalf("BucketCursor value = %v, want nil", v)
		}

		out = append(out, string(k))
	}

	if err := c.Err(); err != nil {
		t.Fatalf("BucketCursor forward Err = %v", err)
	}

	return out
}

func collectBucketCursorBackward(t *testing.T, c *BucketCursor) (out []string) {
	t.Helper()
	for k, v := c.Last(); k != nil; k, v = c.Prev() {
		if v != nil {
			t.Fatalf("BucketCursor value = %v, want nil", v)
		}

		out = append(out, string(k))
	}

	if err := c.Err(); err != nil {
		t.Fatalf("BucketCursor backward Err = %v", err)
	}

	return out
}

func Test_BucketCursor_Empty(t *testing.T) {
	var s = openTestStore(t, t.TempDir())

	// Direct keys only, no child buckets.
	if err := s.Put([]byte("k1"), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := s.Bucket("only-keys").Put([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}

	if has, err := s.Bucket("only-keys").HasBuckets(); err != nil || has {
		t.Fatalf("Bucket(only-keys).HasBuckets() = (%v, %v), want (false, nil)", has, err)
	}

	if has, err := s.Bucket("absent").HasBuckets(); err != nil || has {
		t.Fatalf("Bucket(absent).HasBuckets() = (%v, %v), want (false, nil)", has, err)
	}

	if err := s.View(func(tx *Tx) error {
		var has, err = tx.Bucket("only-keys").HasBuckets()
		if err != nil || has {
			return fmt.Errorf("tx.Bucket(only-keys).HasBuckets() = (%v, %v), want (false, nil)", has, err)
		}

		var c *BucketCursor
		if c, err = tx.Bucket("only-keys").BucketCursor(); err != nil {
			return err
		}
		defer func() { _ = c.Close() }()

		if k, v := c.First(); k != nil || v != nil {
			return fmt.Errorf("First = (%v, %v), want (nil, nil)", k, v)
		}
		if k, v := c.Last(); k != nil || v != nil {
			return fmt.Errorf("Last = (%v, %v), want (nil, nil)", k, v)
		}
		if k, v := c.Seek([]byte("a")); k != nil || v != nil {
			return fmt.Errorf("Seek = (%v, %v), want (nil, nil)", k, v)
		}
		if k, v := c.Next(); k != nil || v != nil {
			return fmt.Errorf("Next = (%v, %v), want (nil, nil)", k, v)
		}
		if k, v := c.Prev(); k != nil || v != nil {
			return fmt.Errorf("Prev = (%v, %v), want (nil, nil)", k, v)
		}

		return c.Err()
	}); err != nil {
		t.Fatal(err)
	}
}

func Test_BucketCursor_LexicographicOrder(t *testing.T) {
	var (
		s     = openTestStore(t, t.TempDir())
		names = []string{
			"",
			"\x00",
			"\x00\x00",
			"\x01",
			"a",
			"a\x00b",
			"aa",
			"b",
			"events",
			"orders",
			"users",
			"z",
			"\xff",
			"\xff\x00",
			"\xff\xff",
		}
	)

	// Mix direct keys in parent with child buckets of varying lengths and depths.
	if err := s.Bucket("parent").Put([]byte("direct-1"), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := s.Bucket("parent").Put([]byte("\x01direct-2"), []byte("v2")); err != nil {
		t.Fatal(err)
	}

	var largeVal = bytes.Repeat([]byte("V"), 512)
	for i, name := range names {
		var child = s.Bucket("parent", name)
		switch i % 3 {
		case 0:
			// Deeply nested only (no direct keys in child).
			if err := child.Bucket("nested", "deep").Put([]byte("k"), largeVal); err != nil {
				t.Fatal(err)
			}
		case 1:
			// Multiple direct keys.
			for j := range 5 {
				if err := child.Put([]byte(fmt.Sprintf("k-%02d", j)), []byte("val")); err != nil {
					t.Fatal(err)
				}
			}
		default:
			// Both direct keys and nested sub-buckets.
			if err := child.Put([]byte("direct"), largeVal); err != nil {
				t.Fatal(err)
			}
			if err := child.Bucket("sub").Put([]byte("sk"), []byte("sv")); err != nil {
				t.Fatal(err)
			}
		}
	}

	var wantAsc = slices.Clone(names)
	slices.Sort(wantAsc)
	var wantDesc = slices.Clone(wantAsc)
	slices.Reverse(wantDesc)

	if has, err := s.Bucket("parent").HasBuckets(); err != nil || !has {
		t.Fatalf("Store Bucket.HasBuckets() = (%v, %v), want (true, nil)", has, err)
	}

	// Standalone Bucket.BucketCursor forward.
	var c, err = s.Bucket("parent").BucketCursor()
	if err != nil {
		t.Fatal(err)
	}
	if got := collectBucketCursorForward(t, c); !slices.Equal(got, wantAsc) {
		t.Fatalf("standalone forward = %q, want %q", got, wantAsc)
	}
	_ = c.Close()

	// Standalone Bucket.BucketCursor backward.
	if c, err = s.Bucket("parent").BucketCursor(); err != nil {
		t.Fatal(err)
	}
	if got := collectBucketCursorBackward(t, c); !slices.Equal(got, wantDesc) {
		t.Fatalf("standalone backward = %q, want %q", got, wantDesc)
	}
	_ = c.Close()

	// TxBucket.BucketCursor forward, backward, Next-from-fresh, Prev-from-fresh, Seek, direction switches.
	if err = s.View(func(tx *Tx) error {
		var p = tx.Bucket("parent")
		var has, txErr = p.HasBuckets()
		if txErr != nil || !has {
			return fmt.Errorf("TxBucket.HasBuckets() = (%v, %v), want (true, nil)", has, txErr)
		}

		var tc *BucketCursor
		if tc, txErr = p.BucketCursor(); txErr != nil {
			return txErr
		}
		defer func() { _ = tc.Close() }()

		// Prev from unpositioned returns (nil, nil) and cursor stays repositionable.
		if k, v := tc.Prev(); k != nil || v != nil {
			return fmt.Errorf("initial Prev = (%q, %v), want (nil, nil)", k, v)
		}

		// Forward & backward on same tx cursor.
		if got := collectBucketCursorForward(t, tc); !slices.Equal(got, wantAsc) {
			return fmt.Errorf("tx forward = %q, want %q", got, wantAsc)
		}
		if got := collectBucketCursorBackward(t, tc); !slices.Equal(got, wantDesc) {
			return fmt.Errorf("tx backward = %q, want %q", got, wantDesc)
		}

		// Fresh cursor calling Next directly yields First.
		var tc2 *BucketCursor
		if tc2, txErr = p.BucketCursor(); txErr != nil {
			return txErr
		}
		defer func() { _ = tc2.Close() }()

		var gotNext []string
		for k, v := tc2.Next(); k != nil; k, v = tc2.Next() {
			if v != nil {
				return fmt.Errorf("Next value = %v, want nil", v)
			}

			gotNext = append(gotNext, string(k))
		}

		if !slices.Equal(gotNext, wantAsc) {
			return fmt.Errorf("fresh Next scan = %q, want %q", gotNext, wantAsc)
		}

		// Exhaustive Seek checks.
		var probes = [][]byte{
			nil,
			{},
			{0x00},
			{0x00, 0x00},
			{0x00, 0x01},
			[]byte("a"),
			[]byte("a\x00"),
			[]byte("a\x00a"),
			[]byte("a\x00b"),
			[]byte("a\x00c"),
			[]byte("ab"),
			[]byte("event"),
			[]byte("events"),
			[]byte("events0"),
			[]byte("order"),
			[]byte("orders"),
			[]byte("user"),
			[]byte("users"),
			[]byte("users0"),
			[]byte("zz"),
			{0xff},
			{0xff, 0x00},
			{0xff, 0x01},
			{0xff, 0xff},
			{0xff, 0xff, 0x00},
			{0xff, 0xff, 0xff},
		}

		for _, probe := range probes {
			var wantIdx = -1
			for i, name := range wantAsc {
				if bytes.Compare([]byte(name), probe) >= 0 {
					wantIdx = i
					break
				}
			}

			var k, v = tc.Seek(probe)
			if v != nil {
				return fmt.Errorf("Seek(%x) value = %v, want nil", probe, v)
			}

			switch wantIdx < 0 {
			case true:
				if k != nil {
					return fmt.Errorf("Seek(%x) = %q, want nil", probe, k)
				}
			default:
				if k == nil || string(k) != wantAsc[wantIdx] {
					return fmt.Errorf("Seek(%x) = %q, want %q", probe, k, wantAsc[wantIdx])
				}

				// Verify Next and Prev from Seek position.
				if wantIdx+1 < len(wantAsc) {
					var nk, _ = tc.Next()
					if nk == nil || string(nk) != wantAsc[wantIdx+1] {
						return fmt.Errorf("Seek(%x)->Next = %q, want %q", probe, nk, wantAsc[wantIdx+1])
					}

					// Reverse back to wantIdx.
					var pk, _ = tc.Prev()
					if pk == nil || string(pk) != wantAsc[wantIdx] {
						return fmt.Errorf("Seek(%x)->Next->Prev = %q, want %q", probe, pk, wantAsc[wantIdx])
					}
				}

				if wantIdx > 0 {
					var pk, _ = tc.Prev()
					if pk == nil || string(pk) != wantAsc[wantIdx-1] {
						return fmt.Errorf("Seek(%x)->Prev = %q, want %q", probe, pk, wantAsc[wantIdx-1])
					}

					// Reverse forward back to wantIdx.
					var nk, _ = tc.Next()
					if nk == nil || string(nk) != wantAsc[wantIdx] {
						return fmt.Errorf("Seek(%x)->Prev->Next = %q, want %q", probe, nk, wantAsc[wantIdx])
					}
				}
			}
		}

		return tc.Err()
	}); err != nil {
		t.Fatal(err)
	}
}

func Test_BucketCursor_TxOverlayAndDeletes(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	for _, name := range []string{"alpha", "beta", "gamma", "delta"} {
		if err := s.Bucket("root", name).Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.Update(func(tx *Tx) error {
		var r = tx.Bucket("root")

		// Delete "beta" via DeleteBucket, delete "delta"'s sole key, add "ab" (new length 2) and "omega" (len 5).
		if err := r.DeleteBucket("beta"); err != nil {
			return err
		}
		if err := r.Bucket("delta").Delete([]byte("k1")); err != nil {
			return err
		}
		if err := r.Bucket("ab", "nested").Put([]byte("nk"), []byte("nv")); err != nil {
			return err
		}
		if err := r.Bucket("omega").Put([]byte("ok"), []byte("ov")); err != nil {
			return err
		}

		var want = []string{"ab", "alpha", "gamma", "omega"}
		var wantRev = slices.Clone(want)
		slices.Reverse(wantRev)

		var has, err = r.HasBuckets()
		if err != nil || !has {
			return fmt.Errorf("HasBuckets() = (%v, %v), want (true, nil)", has, err)
		}

		var c *BucketCursor
		if c, err = r.BucketCursor(); err != nil {
			return err
		}
		defer func() { _ = c.Close() }()

		if got := collectBucketCursorForward(t, c); !slices.Equal(got, want) {
			return fmt.Errorf("RYOW forward = %q, want %q", got, want)
		}
		if got := collectBucketCursorBackward(t, c); !slices.Equal(got, wantRev) {
			return fmt.Errorf("RYOW backward = %q, want %q", got, wantRev)
		}

		// Now delete ALL remaining buckets in the same tx.
		for _, name := range want {
			if err = r.DeleteBucket(name); err != nil {
				return err
			}
		}

		if has, err = r.HasBuckets(); err != nil || has {
			return fmt.Errorf("HasBuckets() after deleting all = (%v, %v), want (false, nil)", has, err)
		}

		var c2 *BucketCursor
		if c2, err = r.BucketCursor(); err != nil {
			return err
		}
		defer func() { _ = c2.Close() }()

		if got := collectBucketCursorForward(t, c2); len(got) != 0 {
			return fmt.Errorf("RYOW empty forward = %q, want empty", got)
		}

		// Re-create a deleted bucket in the same tx.
		if err = r.Bucket("beta").Put([]byte("reborn"), []byte("yes")); err != nil {
			return err
		}

		if has, err = r.HasBuckets(); err != nil || !has {
			return fmt.Errorf("HasBuckets() after recreate = (%v, %v), want (true, nil)", has, err)
		}

		var c3 *BucketCursor
		if c3, err = r.BucketCursor(); err != nil {
			return err
		}
		defer func() { _ = c3.Close() }()

		if got := collectBucketCursorForward(t, c3); !slices.Equal(got, []string{"beta"}) {
			return fmt.Errorf("RYOW recreate = %q, want [beta]", got)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func Test_BucketCursor_ClosedAndErrors(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	if err := s.Bucket("a").Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}

	var escaped *BucketCursor
	if err := s.View(func(tx *Tx) error {
		var err error
		escaped, err = tx.BucketCursor()
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if k, v := escaped.First(); k != nil || v != nil || !errors.Is(escaped.Err(), ErrTxClosed) {
		t.Fatalf("escaped cursor First = (%v, %v, %v), want (nil, nil, ErrTxClosed)", k, v, escaped.Err())
	}

	// Nil receivers.
	var (
		nilStore  *Store
		nilBucket *Bucket
		nilTx     *Tx
		nilTxB    *TxBucket
	)

	if _, err := nilStore.BucketCursor(); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Store.BucketCursor = %v, want ErrClosed", err)
	}
	if _, err := nilStore.HasBuckets(); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Store.HasBuckets = %v, want ErrClosed", err)
	}
	if _, err := nilBucket.BucketCursor(); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Bucket.BucketCursor = %v, want ErrClosed", err)
	}
	if _, err := nilBucket.HasBuckets(); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Bucket.HasBuckets = %v, want ErrClosed", err)
	}
	if _, err := nilTx.BucketCursor(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil Tx.BucketCursor = %v, want ErrTxClosed", err)
	}
	if _, err := nilTx.HasBuckets(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil Tx.HasBuckets = %v, want ErrTxClosed", err)
	}
	if _, err := nilTxB.BucketCursor(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil TxBucket.BucketCursor = %v, want ErrTxClosed", err)
	}
	if _, err := nilTxB.HasBuckets(); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil TxBucket.HasBuckets = %v, want ErrTxClosed", err)
	}

	// Malformed key framing returns error via Err().
	if err := s.writeRaw([]tree.Mutation{{Key: []byte{bucketSegmentSep, 0x05, 'a', 'b'}, Value: []byte("bad")}}); err != nil {
		t.Fatal(err)
	}

	var c, err = s.BucketCursor()
	if err != nil {
		t.Fatal(err)
	}
	if k, _ := c.First(); k != nil || c.Err() == nil {
		t.Fatalf("malformed BucketCursor.First = (%v, err=%v), want (nil, non-nil err)", k, c.Err())
	}

	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err = s.BucketCursor(); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Store.BucketCursor = %v, want ErrClosed", err)
	}
	if _, err = s.HasBuckets(); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Store.HasBuckets = %v, want ErrClosed", err)
	}
}

func Test_BucketCursor_OracleComparison(t *testing.T) {
	var (
		s   = openTestStore(t, t.TempDir())
		rng = rand.New(rand.NewSource(42))
	)

	alphabet := []byte{0x00, 0x01, 'a', 'b', 'c', 0xfe, 0xff}
	randName := func(maxLen int) string {
		var n = rng.Intn(maxLen + 1)
		var buf = make([]byte, n)
		for i := range buf {
			buf[i] = alphabet[rng.Intn(len(alphabet))]
		}

		return string(buf)
	}

	// Build a pool of varied bucket names so puts/deletes collide naturally.
	var pool = make([]string, 40)
	for i := range pool {
		pool[i] = randName(8)
	}

	verifyTx := func(tx *Tx) error {
		var p = tx.Bucket("p")
		var oracle []string
		if err := p.ScanBuckets(func(name string, _ *TxBucket) error {
			oracle = append(oracle, name)
			return nil
		}); err != nil {
			return err
		}

		slices.Sort(oracle)

		var has, err = p.HasBuckets()
		if err != nil {
			return err
		}
		if has != (len(oracle) > 0) {
			return fmt.Errorf("HasBuckets = %v, want %v (oracle=%q)", has, len(oracle) > 0, oracle)
		}

		var c *BucketCursor
		if c, err = p.BucketCursor(); err != nil {
			return err
		}
		defer func() { _ = c.Close() }()

		var gotFwd = collectBucketCursorForward(t, c)
		if !slices.Equal(gotFwd, oracle) {
			return fmt.Errorf("forward = %q, want %q", gotFwd, oracle)
		}

		var wantRev = slices.Clone(oracle)
		slices.Reverse(wantRev)
		var gotRev = collectBucketCursorBackward(t, c)
		if !slices.Equal(gotRev, wantRev) {
			return fmt.Errorf("backward = %q, want %q", gotRev, wantRev)
		}

		// Random Seeks + random Next/Prev walks.
		for range 15 {
			var probe = []byte(randName(9))
			var idx = -1
			for i, name := range oracle {
				if bytes.Compare([]byte(name), probe) >= 0 {
					idx = i
					break
				}
			}

			var k, _ = c.Seek(probe)
			if idx < 0 {
				if k != nil {
					return fmt.Errorf("Seek(%x) = %q, want nil", probe, k)
				}

				continue
			}

			if k == nil || string(k) != oracle[idx] {
				return fmt.Errorf("Seek(%x) = %q, want %q", probe, k, oracle[idx])
			}

			var pos = idx
			for range 6 {
				switch rng.Intn(2) {
				case 0:
					pos++
					k, _ = c.Next()
				default:
					pos--
					k, _ = c.Prev()
				}

				if pos < 0 || pos >= len(oracle) {
					if k != nil {
						return fmt.Errorf("walk out of bounds got %q, want nil", k)
					}

					break
				}

				if k == nil || string(k) != oracle[pos] {
					return fmt.Errorf("walk pos=%d got %q, want %q", pos, k, oracle[pos])
				}
			}
		}

		return c.Err()
	}

	for round := range 25 {
		if err := s.Update(func(tx *Tx) error {
			var p = tx.Bucket("p")
			for range 12 {
				var name = pool[rng.Intn(len(pool))]
				var key = []byte(fmt.Sprintf("k-%d", rng.Intn(3)))
				switch rng.Intn(4) {
				case 0:
					if err := p.Bucket(name).Put(key, []byte("v")); err != nil {
						return err
					}
				case 1:
					if err := p.Bucket(name, "sub").Put(key, []byte("sv")); err != nil {
						return err
					}
				case 2:
					if err := p.Bucket(name).Delete(key); err != nil {
						return err
					}
				default:
					if err := p.DeleteBucket(name); err != nil {
						return err
					}
				}
			}

			// Verify RYOW inside the transaction.
			return verifyTx(tx)
		}); err != nil {
			t.Fatalf("round %d Update: %v", round, err)
		}

		// Verify committed snapshot in View.
		if err := s.View(verifyTx); err != nil {
			t.Fatalf("round %d View: %v", round, err)
		}
	}
}

type failingTreeReader struct {
	base   tree.Reader
	failAt int
	calls  int
	err    error
}

func (r *failingTreeReader) read(offset uint64) (p *disk.Page, err error) {
	r.calls++
	if r.failAt > 0 && r.calls >= r.failAt {
		return nil, r.err
	}

	return r.base(offset)
}

func Test_BucketCursor_ClosedAndTxClosed(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	if err := s.Bucket("p", "a").Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := s.Bucket("p", "b").Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}

	// Standalone cursor after Close returns (nil, nil) with nil Err on all navigation methods.
	var c, err = s.Bucket("p").BucketCursor()
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}

	if k, v := c.First(); k != nil || v != nil {
		t.Fatalf("closed First = (%v, %v), want (nil, nil)", k, v)
	}
	if k, v := c.Last(); k != nil || v != nil {
		t.Fatalf("closed Last = (%v, %v), want (nil, nil)", k, v)
	}
	if k, v := c.Seek([]byte("a")); k != nil || v != nil {
		t.Fatalf("closed Seek = (%v, %v), want (nil, nil)", k, v)
	}
	if k, v := c.Next(); k != nil || v != nil {
		t.Fatalf("closed Next = (%v, %v), want (nil, nil)", k, v)
	}
	if k, v := c.Prev(); k != nil || v != nil {
		t.Fatalf("closed Prev = (%v, %v), want (nil, nil)", k, v)
	}
	if c.Err() != nil {
		t.Fatalf("closed Err = %v, want nil", c.Err())
	}

	// Transaction-scoped cursors return ErrTxClosed after the transaction ends.
	type navCase struct {
		name string
		call func(c *BucketCursor) (key, value []byte)
	}

	var cases = []navCase{
		{name: "First", call: func(c *BucketCursor) ([]byte, []byte) { return c.First() }},
		{name: "Last", call: func(c *BucketCursor) ([]byte, []byte) { return c.Last() }},
		{name: "Seek", call: func(c *BucketCursor) ([]byte, []byte) { return c.Seek([]byte("a")) }},
		{name: "Next", call: func(c *BucketCursor) ([]byte, []byte) { return c.Next() }},
		{name: "Prev", call: func(c *BucketCursor) ([]byte, []byte) { return c.Prev() }},
	}

	for _, tc := range cases {
		t.Run("tx_closed_"+tc.name, func(t *testing.T) {
			var leaked *BucketCursor
			if err := s.View(func(tx *Tx) error {
				var cErr error
				if leaked, cErr = tx.Bucket("p").BucketCursor(); cErr != nil {
					return cErr
				}

				return nil
			}); err != nil {
				t.Fatal(err)
			}

			if k, v := tc.call(leaked); k != nil || v != nil {
				t.Fatalf("closed tx %s = (%v, %v), want (nil, nil)", tc.name, k, v)
			}
			if !errors.Is(leaked.Err(), ErrTxClosed) {
				t.Fatalf("closed tx %s Err = %v, want ErrTxClosed", tc.name, leaked.Err())
			}
		})
	}
}

func Test_BucketCursor_ReadErrorPropagation(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	for _, name := range []string{"a", "bb", "ccc", "d", "ee"} {
		if err := s.Bucket("p", name).Put([]byte("k"), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}

	var (
		view      = s.live.Load()
		parentPfx = encodeBucketPrefix(nil, "p")
		injected  = errors.New("injected tree read error")
	)

	makeFaultCursor := func(t *testing.T, failAt int, overlay []txOverlayEntry) (c *BucketCursor, fr *failingTreeReader) {
		t.Helper()
		fr = &failingTreeReader{
			base:   view.generation.read,
			failAt: failAt,
			err:    injected,
		}
		var it, err = tree.MakeIterator(fr.read, 0, nil)
		if err != nil {
			t.Fatal(err)
		}

		var childStart, childEnd = bucketChildBounds(parentPfx)
		return &BucketCursor{
			generation:  view.generation,
			root:        view.root,
			iter:        it,
			childStart:  childStart,
			childEnd:    childEnd,
			overlay:     overlay,
			activeGroup: -1,
		}, fr
	}

	// Error during ensureGroups on First, Last, Seek.
	for _, op := range []string{"First", "Last", "Seek"} {
		t.Run("ensureGroups_"+op, func(t *testing.T) {
			var c, _ = makeFaultCursor(t, 1, nil)
			var k []byte
			switch op {
			case "First":
				k, _ = c.First()
			case "Last":
				k, _ = c.Last()
			default:
				k, _ = c.Seek([]byte("b"))
			}

			if k != nil || !errors.Is(c.Err(), injected) {
				t.Fatalf("%s = (%v, %v), want (nil, injected)", op, k, c.Err())
			}
		})
	}

	// Error after ensureGroups succeeds: First (groupFirst), Last (groupLast),
	// Seek (groupSeekGTE short and long target), Next (forward and reversed),
	// Prev (backward and reversed, short and long key).
	var navTests = []struct {
		name string
		run  func(t *testing.T, c *BucketCursor, fr *failingTreeReader) (k []byte)
	}{
		{
			name: "First_groupFirst",
			run: func(t *testing.T, c *BucketCursor, fr *failingTreeReader) []byte {
				if err := c.ensureGroups(); err != nil {
					t.Fatal(err)
				}
				fr.failAt = fr.calls + 1
				var k, _ = c.First()
				return k
			},
		},
		{
			name: "Last_groupLast",
			run: func(t *testing.T, c *BucketCursor, fr *failingTreeReader) []byte {
				if err := c.ensureGroups(); err != nil {
					t.Fatal(err)
				}
				fr.failAt = fr.calls + 1
				var k, _ = c.Last()
				return k
			},
		},
		{
			name: "Seek_short_target",
			run: func(t *testing.T, c *BucketCursor, fr *failingTreeReader) []byte {
				if err := c.ensureGroups(); err != nil {
					t.Fatal(err)
				}
				fr.failAt = fr.calls + 1
				var k, _ = c.Seek([]byte("b"))
				return k
			},
		},
		{
			name: "Seek_long_target",
			run: func(t *testing.T, c *BucketCursor, fr *failingTreeReader) []byte {
				if err := c.ensureGroups(); err != nil {
					t.Fatal(err)
				}
				fr.failAt = fr.calls + 1
				var k, _ = c.Seek([]byte("aaaa"))
				return k
			},
		},
		{
			name: "Next_forward",
			run: func(t *testing.T, c *BucketCursor, fr *failingTreeReader) []byte {
				if k, _ := c.First(); k == nil {
					t.Fatal("expected First to succeed")
				}
				fr.failAt = fr.calls + 1
				var k, _ = c.Next()
				return k
			},
		},
		{
			name: "Next_from_backward",
			run: func(t *testing.T, c *BucketCursor, fr *failingTreeReader) []byte {
				if k, _ := c.Last(); k == nil {
					t.Fatal("expected Last to succeed")
				}
				fr.failAt = fr.calls + 1
				var k, _ = c.Next()
				return k
			},
		},
		{
			name: "Prev_backward_short",
			run: func(t *testing.T, c *BucketCursor, fr *failingTreeReader) []byte {
				if k, _ := c.Last(); k == nil {
					t.Fatal("expected Last to succeed")
				}
				fr.failAt = fr.calls + 1
				var k, _ = c.Prev()
				return k
			},
		},
		{
			name: "Prev_from_forward_long",
			run: func(t *testing.T, c *BucketCursor, fr *failingTreeReader) []byte {
				if k, _ := c.Seek([]byte("ccc")); k == nil {
					t.Fatal("expected Seek(ccc) to succeed")
				}
				fr.failAt = fr.calls + 1
				var k, _ = c.Prev()
				return k
			},
		},
	}

	for _, tc := range navTests {
		t.Run(tc.name, func(t *testing.T) {
			var c, fr = makeFaultCursor(t, 0, nil)
			if k := tc.run(t, c, fr); k != nil || !errors.Is(c.Err(), injected) {
				t.Fatalf("%s = (%v, %v), want (nil, injected)", tc.name, k, c.Err())
			}
		})
	}

	// Overlay error paths in firstRawKeyInRange and lastRawKeyInRange, plus edge bounds.
	t.Run("overlay_and_range_edges", func(t *testing.T) {
		var ov = []txOverlayEntry{
			{key: frameBucketKey(encodeBucketPrefix(parentPfx, "z"), []byte("k")), value: []byte("v")},
		}

		var c, _ = makeFaultCursor(t, 1, ov)
		if _, err := c.firstRawKeyInRange(c.childStart, c.childEnd); !errors.Is(err, injected) {
			t.Fatalf("firstRawKeyInRange overlay err = %v, want injected", err)
		}
		if _, err := c.lastRawKeyInRange(c.childStart, c.childEnd); !errors.Is(err, injected) {
			t.Fatalf("lastRawKeyInRange overlay err = %v, want injected", err)
		}

		// start >= end returns (nil, nil) immediately.
		var cOk, _ = makeFaultCursor(t, 0, nil)
		if raw, err := cOk.firstRawKeyInRange(cOk.childEnd, cOk.childEnd); err != nil || raw != nil {
			t.Fatalf("firstRawKeyInRange(end, end) = (%v, %v), want (nil, nil)", raw, err)
		}
		if raw, err := cOk.lastRawKeyInRange(cOk.childEnd, cOk.childEnd); err != nil || raw != nil {
			t.Fatalf("lastRawKeyInRange(end, end) = (%v, %v), want (nil, nil)", raw, err)
		}

		// lastRawKeyInRange with end == nil (both without and with overlay).
		if raw, err := cOk.lastRawKeyInRange(cOk.childStart, nil); err != nil || raw == nil {
			t.Fatalf("lastRawKeyInRange(start, nil) = (%v, %v), want non-nil key", raw, err)
		}
		var cOv, _ = makeFaultCursor(t, 0, ov)
		if raw, err := cOv.lastRawKeyInRange(cOv.childStart, nil); err != nil || raw == nil {
			t.Fatalf("lastRawKeyInRange(start, nil) with overlay = (%v, %v), want non-nil key", raw, err)
		}

		// ensureGroups stops when group end >= childEnd.
		var cBound, _ = makeFaultCursor(t, 0, nil)
		cBound.childEnd = prefixEnd(append(bytes.Clone(cBound.childStart), 0x01))
		if err := cBound.ensureGroups(); err != nil {
			t.Fatalf("ensureGroups bounded err = %v", err)
		}
		if len(cBound.groups) != 1 {
			t.Fatalf("ensureGroups bounded groups = %d, want 1", len(cBound.groups))
		}
	})
}

func Test_HasBuckets_EdgeCases(t *testing.T) {
	// Nil receivers return ErrClosed / ErrTxClosed.
	var (
		nilStore    *Store
		nilBucket   *Bucket
		nilTx       *Tx
		nilTxBucket *TxBucket
	)

	if has, err := nilStore.HasBuckets(); has || !errors.Is(err, ErrClosed) {
		t.Fatalf("nilStore.HasBuckets() = (%v, %v), want (false, ErrClosed)", has, err)
	}
	if has, err := nilBucket.HasBuckets(); has || !errors.Is(err, ErrClosed) {
		t.Fatalf("nilBucket.HasBuckets() = (%v, %v), want (false, ErrClosed)", has, err)
	}
	if has, err := nilTx.HasBuckets(); has || !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nilTx.HasBuckets() = (%v, %v), want (false, ErrTxClosed)", has, err)
	}
	if has, err := nilTxBucket.HasBuckets(); has || !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nilTxBucket.HasBuckets() = (%v, %v), want (false, ErrTxClosed)", has, err)
	}

	var s = openTestStore(t, t.TempDir())

	// Populate bucket "b" with a child, while bucket "a" has only a direct key.
	// Scanning for children of "a" finds a tree entry >= childEnd (from bucket "b").
	if err := s.Bucket("a").Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := s.Bucket("b", "child").Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}

	if has, err := s.Bucket("a").HasBuckets(); err != nil || has {
		t.Fatalf("Bucket(a).HasBuckets() = (%v, %v), want (false, nil)", has, err)
	}
	if has, err := s.Bucket("b").HasBuckets(); err != nil || !has {
		t.Fatalf("Bucket(b).HasBuckets() = (%v, %v), want (true, nil)", has, err)
	}

	// Inside a writable Tx, verify:
	// 1. Pending writes outside the queried bucket's child range are ignored.
	// 2. Tree entry >= childEnd returns false.
	// 3. Deleting the only child in overlay returns false.
	// 4. Adding a child in overlay returns true.
	if err := s.Update(func(tx *Tx) error {
		// Pending write in unrelated bucket "z" (outside "a"'s child range).
		if err := tx.Bucket("z").Put([]byte("k"), []byte("v")); err != nil {
			return err
		}

		if has, err := tx.Bucket("a").HasBuckets(); err != nil || has {
			return fmt.Errorf("tx.Bucket(a).HasBuckets() with unrelated pending = (%v, %v), want (false, nil)", has, err)
		}

		// Delete "b/child"'s only key -> "b" has no buckets in overlay.
		if err := tx.Bucket("b", "child").Delete([]byte("k")); err != nil {
			return err
		}
		if has, err := tx.Bucket("b").HasBuckets(); err != nil || has {
			return fmt.Errorf("tx.Bucket(b).HasBuckets() after deleting child = (%v, %v), want (false, nil)", has, err)
		}

		// Add a new child under "a" in overlay -> true.
		if err := tx.Bucket("a", "sub").Put([]byte("k"), []byte("v")); err != nil {
			return err
		}
		if has, err := tx.Bucket("a").HasBuckets(); err != nil || !has {
			return fmt.Errorf("tx.Bucket(a).HasBuckets() after adding child = (%v, %v), want (true, nil)", has, err)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func Benchmark_BucketCursor_Seek_8192(b *testing.B) {
	const numBuckets = 8192

	var dir = b.TempDir()
	var s, err = NewStoreWithOptions(dir, Options{SyncMode: SyncNone, DisableAutoCompact: true})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })

	var batch = NewBatch()
	var parent = batch.Bucket("parent")
	var targets = make([][]byte, numBuckets)
	for i := range numBuckets {
		var name = fmt.Sprintf("bucket-%05d", i)
		targets[i] = []byte(name)
		var child = parent.Bucket(name)
		for j := range 4 {
			child.Put([]byte(fmt.Sprintf("k-%d", j)), []byte("value"))
		}
	}

	if err = s.Apply(batch); err != nil {
		b.Fatal(err)
	}

	b.Run("ReuseCursor", func(b *testing.B) {
		if err = s.View(func(tx *Tx) error {
			var c, cErr = tx.Bucket("parent").BucketCursor()
			if cErr != nil {
				return cErr
			}
			defer func() { _ = c.Close() }()

			// Warm group discovery once.
			if k, _ := c.First(); k == nil {
				return errors.New("expected non-empty bucket cursor")
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var target = targets[i%numBuckets]
				var k, _ = c.Seek(target)
				if !bytes.Equal(k, target) {
					return fmt.Errorf("Seek(%q) = %q", target, k)
				}
			}

			return nil
		}); err != nil {
			b.Fatal(err)
		}
	})

	b.Run("NewCursorAndSeek", func(b *testing.B) {
		if err = s.View(func(tx *Tx) error {
			var p = tx.Bucket("parent")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var target = targets[i%numBuckets]
				var c, cErr = p.BucketCursor()
				if cErr != nil {
					return cErr
				}

				var k, _ = c.Seek(target)
				if !bytes.Equal(k, target) {
					_ = c.Close()
					return fmt.Errorf("Seek(%q) = %q", target, k)
				}

				_ = c.Close()
			}

			return nil
		}); err != nil {
			b.Fatal(err)
		}
	})
}
