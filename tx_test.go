package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func Test_Store_View(t *testing.T) {
	t.Run("reads_and_scans", func(t *testing.T) {
		var (
			s       = openTestStore(t, t.TempDir())
			users   = s.Bucket("users")
			nested  = s.Bucket("tenant", "acme", "roles")
			recRoot = testRecord{ID: 1, Name: "root-rec", Active: true, Payload: []byte("hello")}
			recUser = testRecord{ID: 2, Name: "alice", Active: true, Payload: bytes.Repeat([]byte("a"), 512)}
		)

		if err := s.Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}
		if err := s.Put([]byte("k2"), []byte("v2")); err != nil {
			t.Fatal(err)
		}
		if err := s.PutValue([]byte("rec"), &recRoot); err != nil {
			t.Fatal(err)
		}
		if err := users.Put([]byte("u1"), []byte("alice")); err != nil {
			t.Fatal(err)
		}
		if err := users.PutValue([]byte("u2"), &recUser); err != nil {
			t.Fatal(err)
		}
		if err := nested.Put([]byte("admin"), []byte("yes")); err != nil {
			t.Fatal(err)
		}

		var err = s.View(func(tx *Tx) error {
			if tx.Writable() {
				return errors.New("expected read-only tx")
			}

			var got, getErr = tx.Get([]byte("k1"))
			if getErr != nil || !bytes.Equal(got, []byte("v1")) {
				return fmt.Errorf("tx.Get(k1) = (%q, %v), want (v1, nil)", got, getErr)
			}

			var decodedRoot testRecord
			if decErr := tx.GetValue([]byte("rec"), &decodedRoot); decErr != nil {
				return fmt.Errorf("tx.GetValue(rec): %w", decErr)
			}
			if !decodedRoot.equal(recRoot) {
				return fmt.Errorf("tx.GetValue(rec) = %+v, want %+v", decodedRoot, recRoot)
			}
			if decErr := tx.GetValue([]byte("rec"), nil); !errors.Is(decErr, ErrNilValue) {
				return fmt.Errorf("tx.GetValue(nil) = %v, want ErrNilValue", decErr)
			}
			if decErr := tx.GetValue([]byte("missing"), &decodedRoot); !errors.Is(decErr, ErrNotFound) {
				return fmt.Errorf("tx.GetValue(missing) = %v, want ErrNotFound", decErr)
			}

			var escaped io.ReadSeeker
			if readErr := tx.Read([]byte("k2"), func(r io.ReadSeeker) error {
				escaped = r
				var data, ioErr = io.ReadAll(r)
				if ioErr != nil {
					return ioErr
				}
				if !bytes.Equal(data, []byte("v2")) {
					return fmt.Errorf("tx.Read(k2) = %q, want v2", data)
				}
				return nil
			}); readErr != nil {
				return readErr
			}
			if _, readErr := escaped.Read(make([]byte, 1)); !errors.Is(readErr, ErrReaderClosed) {
				return fmt.Errorf("escaped reader = %v, want ErrReaderClosed", readErr)
			}

			// Bucket & nested bucket reads.
			var tb = tx.Bucket("users")
			if got, getErr = tb.Get([]byte("u1")); getErr != nil || !bytes.Equal(got, []byte("alice")) {
				return fmt.Errorf("tb.Get(u1) = (%q, %v), want (alice, nil)", got, getErr)
			}

			var decodedUser testRecord
			if decErr := tb.GetValue([]byte("u2"), &decodedUser); decErr != nil {
				return fmt.Errorf("tb.GetValue(u2): %w", decErr)
			}
			if !decodedUser.equal(recUser) {
				return fmt.Errorf("tb.GetValue(u2) mismatch")
			}

			if readErr := tx.Bucket("tenant").Bucket("acme", "roles").Read([]byte("admin"), func(r io.ReadSeeker) error {
				var data, ioErr = io.ReadAll(r)
				if ioErr != nil {
					return ioErr
				}
				if !bytes.Equal(data, []byte("yes")) {
					return fmt.Errorf("nested Read = %q, want yes", data)
				}
				return nil
			}); readErr != nil {
				return readErr
			}

			// Scan and ScanPrefix on root and bucket.
			var it, scanErr = tx.Scan(nil, nil)
			if scanErr != nil {
				return scanErr
			}
			if keys := collectCursorKeys(t, it); !slices.Equal(keys, []string{"k1", "k2", "rec"}) {
				return fmt.Errorf("tx.Scan = %q, want [k1 k2 rec]", keys)
			}

			if it, scanErr = tx.ScanPrefix([]byte("k")); scanErr != nil {
				return scanErr
			}
			if keys := collectCursorKeys(t, it); !slices.Equal(keys, []string{"k1", "k2"}) {
				return fmt.Errorf("tx.ScanPrefix = %q, want [k1 k2]", keys)
			}

			if it, scanErr = tb.Scan(nil, nil); scanErr != nil {
				return scanErr
			}
			if keys := collectCursorKeys(t, it); !slices.Equal(keys, []string{"u1", "u2"}) {
				return fmt.Errorf("tb.Scan = %q, want [u1 u2]", keys)
			}

			// ScanBuckets on root and nested bucket.
			var topBuckets []string
			if sbErr := tx.ScanBuckets(func(name string, _ *TxBucket) error {
				topBuckets = append(topBuckets, name)
				return nil
			}); sbErr != nil {
				return sbErr
			}
			if !slices.Equal(topBuckets, []string{"users", "tenant"}) {
				return fmt.Errorf("top ScanBuckets = %q, want [users tenant]", topBuckets)
			}

			var subBuckets []string
			if sbErr := tx.Bucket("tenant").ScanBuckets(func(name string, sub *TxBucket) error {
				subBuckets = append(subBuckets, name)
				return sub.ScanBuckets(func(child string, _ *TxBucket) error {
					subBuckets = append(subBuckets, name+"/"+child)
					return nil
				})
			}); sbErr != nil {
				return sbErr
			}
			if !slices.Equal(subBuckets, []string{"acme", "acme/roles"}) {
				return fmt.Errorf("nested ScanBuckets = %q, want [acme acme/roles]", subBuckets)
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("snapshot_isolation", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Put([]byte("a"), []byte("v1")); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("b1").Put([]byte("x"), []byte("old")); err != nil {
			t.Fatal(err)
		}

		var (
			entered = make(chan struct{})
			release = make(chan struct{})
			done    = make(chan error, 1)
		)

		go func() {
			done <- s.View(func(tx *Tx) error {
				var val, err = tx.Get([]byte("a"))
				if err != nil || !bytes.Equal(val, []byte("v1")) {
					return fmt.Errorf("initial Get(a) = (%q, %v)", val, err)
				}

				close(entered)
				<-release

				// Concurrent writes must not be visible inside this pinned View.
				if val, err = tx.Get([]byte("a")); err != nil || !bytes.Equal(val, []byte("v1")) {
					return fmt.Errorf("post-write Get(a) = (%q, %v), want v1", val, err)
				}
				if _, err = tx.Get([]byte("new-key")); !errors.Is(err, ErrNotFound) {
					return fmt.Errorf("post-write Get(new-key) = %v, want ErrNotFound", err)
				}
				if val, err = tx.Bucket("b1").Get([]byte("x")); err != nil || !bytes.Equal(val, []byte("old")) {
					return fmt.Errorf("post-write b1.Get(x) = (%q, %v), want old", val, err)
				}

				var buckets []string
				if err = tx.ScanBuckets(func(name string, _ *TxBucket) error {
					buckets = append(buckets, name)
					return nil
				}); err != nil {
					return err
				}
				if !slices.Equal(buckets, []string{"b1"}) {
					return fmt.Errorf("post-write ScanBuckets = %q, want [b1]", buckets)
				}

				return nil
			})
		}()

		<-entered

		if err := s.Put([]byte("a"), []byte("v2")); err != nil {
			t.Fatal(err)
		}
		if err := s.Update(func(tx *Tx) error {
			if err := tx.Put([]byte("new-key"), []byte("v3")); err != nil {
				return err
			}
			if err := tx.Bucket("b1").Delete([]byte("x")); err != nil {
				return err
			}
			return tx.Bucket("b2").Put([]byte("y"), []byte("new"))
		}); err != nil {
			t.Fatal(err)
		}

		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("writes_rejected", func(t *testing.T) {
		var (
			s   = openTestStore(t, t.TempDir())
			rec = testRecord{ID: 1, Name: "ro"}
		)

		var err = s.View(func(tx *Tx) error {
			var tb = tx.Bucket("ro")
			var checks = []struct {
				name string
				err  error
			}{
				{name: "Tx.Put", err: tx.Put([]byte("k"), []byte("v"))},
				{name: "Tx.PutValue", err: tx.PutValue([]byte("k"), &rec)},
				{name: "Tx.Delete", err: tx.Delete([]byte("k"))},
				{name: "TxBucket.Put", err: tb.Put([]byte("k"), []byte("v"))},
				{name: "TxBucket.PutValue", err: tb.PutValue([]byte("k"), &rec)},
				{name: "TxBucket.Delete", err: tb.Delete([]byte("k"))},
			}

			for _, c := range checks {
				if !errors.Is(c.err, ErrTxNotWritable) {
					return fmt.Errorf("%s = %v, want ErrTxNotWritable", c.name, c.err)
				}
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("closed_tx_guard", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Put([]byte("k"), []byte("v")); err != nil {
			t.Fatal(err)
		}

		var (
			escapedTx *Tx
			escapedB  *TxBucket
			escapedIt *Cursor
		)

		if err := s.View(func(tx *Tx) error {
			escapedTx = tx
			escapedB = tx.Bucket("b")
			var scanErr error
			escapedIt, scanErr = tx.Scan(nil, nil)
			return scanErr
		}); err != nil {
			t.Fatal(err)
		}

		assertTxClosed(t, escapedTx, escapedB, escapedIt)
	})

	t.Run("nil_fn_and_closed_store", func(t *testing.T) {
		var (
			s      = openTestStore(t, t.TempDir())
			nilPtr *Store
		)

		if err := s.View(nil); err != nil {
			t.Fatalf("View(nil) on open store = %v, want nil", err)
		}
		if err := nilPtr.View(func(*Tx) error { return nil }); !errors.Is(err, ErrClosed) {
			t.Fatalf("nil Store.View = %v, want ErrClosed", err)
		}

		var wantErr = errors.New("boom")
		if err := s.View(func(*Tx) error { return wantErr }); !errors.Is(err, wantErr) {
			t.Fatalf("View(error) = %v, want %v", err, wantErr)
		}

		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := s.View(nil); !errors.Is(err, ErrClosed) {
			t.Fatalf("View(nil) on closed store = %v, want ErrClosed", err)
		}
		if err := s.View(func(*Tx) error { return nil }); !errors.Is(err, ErrClosed) {
			t.Fatalf("View on closed store = %v, want ErrClosed", err)
		}
	})

	t.Run("panic_releases_tx", func(t *testing.T) {
		var (
			s         = openTestStore(t, t.TempDir())
			escapedTx *Tx
			recovered any
		)

		func() {
			defer func() {
				recovered = recover()
			}()

			_ = s.View(func(tx *Tx) error {
				escapedTx = tx
				panic("view panic")
			})
		}()

		if recovered != "view panic" {
			t.Fatalf("recovered = %v, want view panic", recovered)
		}
		if _, err := escapedTx.Get([]byte("k")); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("Get after panic = %v, want ErrTxClosed", err)
		}
	})
}

func Test_Store_Update(t *testing.T) {
	t.Run("atomic_commit", func(t *testing.T) {
		var (
			s   = openTestStore(t, t.TempDir())
			rec = testRecord{ID: 42, Name: "widget", Active: true, Payload: []byte("payload")}
		)

		if err := s.Put([]byte("drop"), []byte("gone")); err != nil {
			t.Fatal(err)
		}

		if err := s.Update(func(tx *Tx) error {
			if !tx.Writable() {
				return errors.New("expected writable tx")
			}
			if err := tx.Put([]byte("k1"), []byte("v1")); err != nil {
				return err
			}
			if err := tx.PutValue([]byte("rec"), &rec); err != nil {
				return err
			}
			if err := tx.Delete([]byte("drop")); err != nil {
				return err
			}

			var b = tx.Bucket("items", "active")
			if err := b.Put([]byte("i1"), []byte("one")); err != nil {
				return err
			}
			return b.PutValue([]byte("i2"), &rec)
		}); err != nil {
			t.Fatal(err)
		}

		assertStoreValue(t, s, []byte("k1"), []byte("v1"))
		if _, err := s.Get([]byte("drop")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(drop) = %v, want ErrNotFound", err)
		}

		var gotRec testRecord
		if err := s.GetValue([]byte("rec"), &gotRec); err != nil || !gotRec.equal(rec) {
			t.Fatalf("GetValue(rec) = (%+v, %v), want %+v", gotRec, err, rec)
		}

		var b = s.Bucket("items", "active")
		assertBucketValue(t, b, []byte("i1"), []byte("one"))
		var gotBucketRec testRecord
		if err := b.GetValue([]byte("i2"), &gotBucketRec); err != nil || !gotBucketRec.equal(rec) {
			t.Fatalf("Bucket.GetValue(i2) = (%+v, %v), want %+v", gotBucketRec, err, rec)
		}
	})

	t.Run("rollback_on_error", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Put([]byte("keep"), []byte("orig")); err != nil {
			t.Fatal(err)
		}

		var wantErr = errors.New("abort tx")
		var err = s.Update(func(tx *Tx) error {
			if err := tx.Put([]byte("keep"), []byte("changed")); err != nil {
				return err
			}
			if err := tx.Put([]byte("new"), []byte("val")); err != nil {
				return err
			}
			if err := tx.Bucket("b").Put([]byte("x"), []byte("y")); err != nil {
				return err
			}

			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("Update = %v, want %v", err, wantErr)
		}

		assertStoreValue(t, s, []byte("keep"), []byte("orig"))
		if _, err = s.Get([]byte("new")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(new) after rollback = %v, want ErrNotFound", err)
		}
		if _, err = s.Bucket("b").Get([]byte("x")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Bucket.Get(x) after rollback = %v, want ErrNotFound", err)
		}
	})

	t.Run("rollback_on_panic", func(t *testing.T) {
		var (
			s         = openTestStore(t, t.TempDir())
			escapedTx *Tx
			recovered any
		)

		if err := s.Put([]byte("keep"), []byte("orig")); err != nil {
			t.Fatal(err)
		}

		func() {
			defer func() {
				recovered = recover()
			}()

			_ = s.Update(func(tx *Tx) error {
				escapedTx = tx
				if err := tx.Put([]byte("keep"), []byte("mutated")); err != nil {
					return err
				}
				panic("update panic")
			})
		}()

		if recovered != "update panic" {
			t.Fatalf("recovered = %v, want update panic", recovered)
		}
		if err := escapedTx.Put([]byte("a"), []byte("b")); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("Put after panic = %v, want ErrTxClosed", err)
		}

		// Store must be unmodified and txMu must be unlocked.
		assertStoreValue(t, s, []byte("keep"), []byte("orig"))
		if err := s.Update(func(tx *Tx) error {
			return tx.Put([]byte("after"), []byte("ok"))
		}); err != nil {
			t.Fatalf("Update after panic failed: %v", err)
		}
		assertStoreValue(t, s, []byte("after"), []byte("ok"))
	})

	t.Run("read_your_own_writes", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		// Seed base snapshot.
		for _, kv := range []struct{ k, v string }{
			{"a", "base-a"},
			{"b", "base-b"},
			{"c", "base-c"},
			{"d", "base-d"},
		} {
			if err := s.Put([]byte(kv.k), []byte(kv.v)); err != nil {
				t.Fatal(err)
			}
		}

		if err := s.Bucket("empty-me").Put([]byte("only"), []byte("val")); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("keep-me").Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("keep-me").Put([]byte("k2"), []byte("v2")); err != nil {
			t.Fatal(err)
		}

		var err = s.Update(func(tx *Tx) error {
			// Overwrite b, delete c, add e and empty value z.
			var valBuf = []byte("tx-b")
			if err := tx.Put([]byte("b"), valBuf); err != nil {
				return err
			}
			// Mutating caller slice must not corrupt pending value.
			valBuf[0] = 'X'

			if err := tx.Delete([]byte("c")); err != nil {
				return err
			}
			if err := tx.Put([]byte("e"), []byte("tx-e")); err != nil {
				return err
			}
			if err := tx.Put([]byte("z"), nil); err != nil {
				return err
			}

			var rec = testRecord{ID: 99, Name: "staged", Active: true, Payload: bytes.Repeat([]byte("p"), 512)}
			if err := tx.PutValue([]byte("r"), &rec); err != nil {
				return err
			}

			// Point reads: Get, GetValue, Read.
			var got, getErr = tx.Get([]byte("b"))
			if getErr != nil || !bytes.Equal(got, []byte("tx-b")) {
				return fmt.Errorf("RYOW Get(b) = (%q, %v), want tx-b", got, getErr)
			}
			got[0] = 'Y'
			if got2, err2 := tx.Get([]byte("b")); err2 != nil || !bytes.Equal(got2, []byte("tx-b")) {
				return fmt.Errorf("RYOW Get(b) aliased pending buffer: %q", got2)
			}
			if _, getErr = tx.Get([]byte("c")); !errors.Is(getErr, ErrNotFound) {
				return fmt.Errorf("RYOW Get(c) = %v, want ErrNotFound", getErr)
			}
			if got, getErr = tx.Get([]byte("z")); getErr != nil || got == nil || len(got) != 0 {
				return fmt.Errorf("RYOW Get(z) = (%#v, %v), want empty non-nil", got, getErr)
			}

			var decoded testRecord
			if decErr := tx.GetValue([]byte("r"), &decoded); decErr != nil || !decoded.equal(rec) {
				return fmt.Errorf("RYOW GetValue(r) = (%+v, %v)", decoded, decErr)
			}

			if readErr := tx.Read([]byte("e"), func(r io.ReadSeeker) error {
				var data, ioErr = io.ReadAll(r)
				if ioErr != nil {
					return ioErr
				}
				if !bytes.Equal(data, []byte("tx-e")) {
					return fmt.Errorf("RYOW Read(e) = %q, want tx-e", data)
				}
				return nil
			}); readErr != nil {
				return readErr
			}
			if readErr := tx.Read([]byte("c"), func(io.ReadSeeker) error { return nil }); !errors.Is(readErr, ErrNotFound) {
				return fmt.Errorf("RYOW Read(c) = %v, want ErrNotFound", readErr)
			}

			// Scan merged order: a(base-a), b(tx-b), d(base-d), e(tx-e), r(...), z("").
			var it, scanErr = tx.Scan(nil, nil)
			if scanErr != nil {
				return scanErr
			}
			var gotPairs []string
			for kv, vv := it.Next(); kv != nil; kv, vv = it.Next() {
				var k = string(kv)
				if k == "r" {
					gotPairs = append(gotPairs, "r=rec")
					continue
				}

				gotPairs = append(gotPairs, k+"="+string(vv))
			}

			if err := errors.Join(it.Err(), it.Close()); err != nil {
				return err
			}

			var wantPairs = []string{"a=base-a", "b=tx-b", "d=base-d", "e=tx-e", "r=rec", "z="}
			if !slices.Equal(gotPairs, wantPairs) {
				return fmt.Errorf("RYOW Scan = %q, want %q", gotPairs, wantPairs)
			}

			// Seek across merged overlay (deleted key, overlay key, base key, backwards).
			if it, scanErr = tx.Scan(nil, nil); scanErr != nil {
				return scanErr
			}
			defer func() { _ = it.Close() }()

			var seekCases = []struct {
				target string
				wantOk bool
				wantK  string
				wantV  string
			}{
				{target: "c", wantOk: true, wantK: "d", wantV: "base-d"},
				{target: "e", wantOk: true, wantK: "e", wantV: "tx-e"},
				{target: "b", wantOk: true, wantK: "b", wantV: "tx-b"},
				{target: "a", wantOk: true, wantK: "a", wantV: "base-a"},
				{target: "zz", wantOk: false},
			}

			for _, sc := range seekCases {
				var k, _ = it.Seek([]byte(sc.target))
				var ok = k != nil
				if ok != sc.wantOk {
					return fmt.Errorf("Seek(%q) ok=%v, want %v (err=%v)", sc.target, ok, sc.wantOk, it.Err())
				}

				if !ok {
					continue
				}

				if string(it.Key()) != sc.wantK || string(it.Value()) != sc.wantV {
					return fmt.Errorf("Seek(%q) = (%q, %q), want (%q, %q)", sc.target, it.Key(), it.Value(), sc.wantK, sc.wantV)
				}
			}

			// Bucket RYOW: empty existing bucket, partially delete another, create new bucket.
			if err := tx.Bucket("empty-me").Delete([]byte("only")); err != nil {
				return err
			}
			if err := tx.Bucket("keep-me").Delete([]byte("k1")); err != nil {
				return err
			}
			if err := tx.Bucket("brand-new").Put([]byte("n1"), []byte("v1")); err != nil {
				return err
			}

			var buckets []string
			if err := tx.ScanBuckets(func(name string, _ *TxBucket) error {
				buckets = append(buckets, name)
				return nil
			}); err != nil {
				return err
			}
			// Framed order: uvarint length then name bytes:
			// len("keep-me")=7 < len("brand-new")=9.
			if !slices.Equal(buckets, []string{"keep-me", "brand-new"}) {
				return fmt.Errorf("RYOW ScanBuckets = %q, want [keep-me brand-new]", buckets)
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("closed_tx_guard_and_validation", func(t *testing.T) {
		var (
			s         = openTestStore(t, t.TempDir())
			escapedTx *Tx
			escapedB  *TxBucket
			escapedIt *Cursor
		)

		if err := s.Update(func(tx *Tx) error {
			escapedTx = tx
			escapedB = tx.Bucket("b")

			if err := tx.PutValue([]byte("k"), nil); !errors.Is(err, ErrNilValue) {
				return fmt.Errorf("PutValue(nil) = %v, want ErrNilValue", err)
			}
			if err := tx.Put(make([]byte, 2000), []byte("v")); !errors.Is(err, ErrKeyTooLarge) {
				return fmt.Errorf("Put(huge key) = %v, want ErrKeyTooLarge", err)
			}
			if err := tx.Delete(make([]byte, 2000)); !errors.Is(err, ErrKeyTooLarge) {
				return fmt.Errorf("Delete(huge key) = %v, want ErrKeyTooLarge", err)
			}
			if err := tx.Put([]byte("ok"), []byte("1")); err != nil {
				return err
			}

			var scanErr error
			escapedIt, scanErr = tx.Scan(nil, nil)
			return scanErr
		}); err != nil {
			t.Fatal(err)
		}

		assertTxClosed(t, escapedTx, escapedB, escapedIt)

		// Empty Update, nil fn, closed store, nil store.
		if err := s.Update(func(*Tx) error { return nil }); err != nil {
			t.Fatalf("empty Update = %v", err)
		}
		if err := s.Update(nil); err != nil {
			t.Fatalf("Update(nil) = %v", err)
		}

		var nilPtr *Store
		if err := nilPtr.Update(func(*Tx) error { return nil }); !errors.Is(err, ErrClosed) {
			t.Fatalf("nil Store.Update = %v, want ErrClosed", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := s.Update(nil); !errors.Is(err, ErrClosed) {
			t.Fatalf("Update(nil) on closed store = %v, want ErrClosed", err)
		}
		if err := s.Update(func(*Tx) error { return nil }); !errors.Is(err, ErrClosed) {
			t.Fatalf("Update on closed store = %v, want ErrClosed", err)
		}
	})
}

func Test_Store_Update_Serialization(t *testing.T) {
	const (
		workers = 8
		iters   = 25
	)

	var s, err = NewStoreWithOptions(t.TempDir(), Options{SyncMode: SyncNone})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var (
		counterKey = []byte("counter")
		wg         sync.WaitGroup
		errCh      = make(chan error, workers)
	)

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iters {
				if uErr := s.Update(func(tx *Tx) error {
					var (
						cur  uint64
						raw  []byte
						gErr error
					)

					raw, gErr = tx.Get(counterKey)
					switch {
					case errors.Is(gErr, ErrNotFound):
						cur = 0
					case gErr != nil:
						return gErr
					default:
						cur = binary.BigEndian.Uint64(raw)
					}

					var buf [8]byte
					binary.BigEndian.PutUint64(buf[:], cur+1)
					return tx.Put(counterKey, buf[:])
				}); uErr != nil {
					errCh <- uErr
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)

	for uErr := range errCh {
		t.Fatal(uErr)
	}

	var raw []byte
	if raw, err = s.Get(counterKey); err != nil {
		t.Fatal(err)
	}

	var got = binary.BigEndian.Uint64(raw)
	if got != workers*iters {
		t.Fatalf("counter = %d, want %d (lost updates detected)", got, workers*iters)
	}
}

func Test_Store_ConcurrentTransactions(t *testing.T) {
	var s, err = NewStoreWithOptions(t.TempDir(), Options{SyncMode: SyncNone})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	// Seed paired keys that Update always keeps equal.
	if err = s.Update(func(tx *Tx) error {
		if err := tx.Put([]byte("pair/a"), []byte("0")); err != nil {
			return err
		}
		return tx.Put([]byte("pair/b"), []byte("0"))
	}); err != nil {
		t.Fatal(err)
	}

	var (
		stop     atomic.Bool
		writerWG sync.WaitGroup
		readerWG sync.WaitGroup
		errCh    = make(chan error, 16)
	)

	report := func(e error) {
		select {
		case errCh <- e:
		default:
		}
		stop.Store(true)
	}

	// Concurrent Update writers keeping pair/a == pair/b.
	for w := range 3 {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			for i := range 30 {
				if stop.Load() {
					return
				}
				var val = []byte(fmt.Sprintf("%d-%d", id, i))
				if uErr := s.Update(func(tx *Tx) error {
					if err := tx.Put([]byte("pair/a"), val); err != nil {
						return err
					}
					if err := tx.Put([]byte("pair/b"), val); err != nil {
						return err
					}
					return tx.Bucket("log").Put([]byte(fmt.Sprintf("w%d/%03d", id, i)), val)
				}); uErr != nil {
					report(fmt.Errorf("Update: %w", uErr))
					return
				}
			}
		}(w)
	}

	// Concurrent Put and Apply writers on disjoint keys.
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		var batch = NewBatch()
		for i := range 60 {
			if stop.Load() {
				return
			}
			if pErr := s.Put([]byte(fmt.Sprintf("put/%03d", i%10)), []byte("p")); pErr != nil {
				report(fmt.Errorf("Put: %w", pErr))
				return
			}

			batch.Reset()
			batch.Put([]byte(fmt.Sprintf("apply/%03d", i%10)), []byte("a"))
			if aErr := s.Apply(batch); aErr != nil {
				report(fmt.Errorf("Apply: %w", aErr))
				return
			}
		}
	}()

	// Concurrent View readers verifying atomic visibility of pair/a == pair/b.
	for range 4 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for !stop.Load() {
				if vErr := s.View(func(tx *Tx) error {
					var a, errA = tx.Get([]byte("pair/a"))
					if errA != nil {
						return errA
					}
					var b, errB = tx.Get([]byte("pair/b"))
					if errB != nil {
						return errB
					}
					if !bytes.Equal(a, b) {
						return fmt.Errorf("torn snapshot: pair/a=%q != pair/b=%q", a, b)
					}

					var it, sErr = tx.ScanPrefix([]byte("pair/"))
					if sErr != nil {
						return sErr
					}
					var count int
					for k, _ := it.Next(); k != nil; k, _ = it.Next() {
						count++
					}

					if cErr := errors.Join(it.Err(), it.Close()); cErr != nil {
						return cErr
					}
					if count != 2 {
						return fmt.Errorf("pair scan count = %d, want 2", count)
					}

					return nil
				}); vErr != nil {
					report(fmt.Errorf("View: %w", vErr))
					return
				}
			}
		}()
	}

	writerWG.Wait()
	stop.Store(true)
	readerWG.Wait()
	close(errCh)

	for e := range errCh {
		t.Fatal(e)
	}
}

func assertTxClosed(t *testing.T, tx *Tx, b *TxBucket, it *Cursor) {
	t.Helper()

	if tx.Writable() {
		t.Fatal("closed tx reported Writable() == true")
	}

	var rec testRecord
	var checks = []struct {
		name string
		err  error
	}{
		{name: "Tx.Get", err: func() error { _, e := tx.Get([]byte("k")); return e }()},
		{name: "Tx.GetValue", err: tx.GetValue([]byte("k"), &rec)},
		{name: "Tx.Read", err: tx.Read([]byte("k"), func(io.ReadSeeker) error { return nil })},
		{name: "Tx.Put", err: tx.Put([]byte("k"), []byte("v"))},
		{name: "Tx.PutValue", err: tx.PutValue([]byte("k"), &rec)},
		{name: "Tx.Delete", err: tx.Delete([]byte("k"))},
		{name: "Tx.Scan", err: func() error { _, e := tx.Scan(nil, nil); return e }()},
		{name: "Tx.ScanPrefix", err: func() error { _, e := tx.ScanPrefix(nil); return e }()},
		{name: "Tx.ScanBuckets", err: tx.ScanBuckets(func(string, *TxBucket) error { return nil })},
		{name: "TxBucket.Get", err: func() error { _, e := b.Get([]byte("k")); return e }()},
		{name: "TxBucket.GetValue", err: b.GetValue([]byte("k"), &rec)},
		{name: "TxBucket.Read", err: b.Read([]byte("k"), func(io.ReadSeeker) error { return nil })},
		{name: "TxBucket.Put", err: b.Put([]byte("k"), []byte("v"))},
		{name: "TxBucket.PutValue", err: b.PutValue([]byte("k"), &rec)},
		{name: "TxBucket.Delete", err: b.Delete([]byte("k"))},
		{name: "TxBucket.Scan", err: func() error { _, e := b.Scan(nil, nil); return e }()},
		{name: "TxBucket.ScanPrefix", err: func() error { _, e := b.ScanPrefix(nil); return e }()},
		{name: "TxBucket.ScanBuckets", err: b.ScanBuckets(func(string, *TxBucket) error { return nil })},
	}

	for _, c := range checks {
		if !errors.Is(c.err, ErrTxClosed) {
			t.Errorf("%s after close = %v, want ErrTxClosed", c.name, c.err)
		}
	}

	if k, _ := it.Next(); k != nil {
		t.Error("escaped Cursor.Next() returned non-nil after tx close")
	}

	if !errors.Is(it.Err(), ErrTxClosed) {
		t.Errorf("escaped Cursor.Err() = %v, want ErrTxClosed", it.Err())
	}
}

func Test_Store_Update_RYOWRegressions(t *testing.T) {
	t.Run("insert_overwrite_verify_tx_and_txbucket", func(t *testing.T) {
		var (
			s    = openTestStore(t, t.TempDir())
			key  = []byte("item-1")
			rec1 = testRecord{ID: 1, Name: "initial", Active: false, Payload: []byte("small")}
			rec2 = testRecord{ID: 2, Name: "overwritten", Active: true, Payload: bytes.Repeat([]byte("z"), 256)}
		)

		var wantBytes, encErr = encodeTestRecord(rec2)
		if encErr != nil {
			t.Fatal(encErr)
		}

		verifyTarget := func(
			label string,
			putVal func([]byte, *testRecord) error,
			get func([]byte) ([]byte, error),
			getVal func([]byte, *testRecord) error,
			read func([]byte, func(io.ReadSeeker) error) error,
			scan func([]byte, []byte) (*Cursor, error),
			scanPrefix func([]byte) (*Cursor, error),
		) error {
			if err := putVal(key, &rec1); err != nil {
				return fmt.Errorf("%s initial PutValue: %w", label, err)
			}
			if err := putVal(key, &rec2); err != nil {
				return fmt.Errorf("%s overwrite PutValue: %w", label, err)
			}

			gotRaw, err := get(key)
			if err != nil || !bytes.Equal(gotRaw, wantBytes) {
				return fmt.Errorf("%s Get = (len=%d, %v), want len=%d", label, len(gotRaw), err, len(wantBytes))
			}

			var decoded testRecord
			if err = getVal(key, &decoded); err != nil || !decoded.equal(rec2) {
				return fmt.Errorf("%s GetValue = (%+v, %v), want %+v", label, decoded, err, rec2)
			}

			if err = read(key, func(r io.ReadSeeker) error {
				var streamed, readErr = io.ReadAll(r)
				if readErr != nil {
					return readErr
				}
				if !bytes.Equal(streamed, wantBytes) {
					return fmt.Errorf("%s Read mismatch: len=%d, want %d", label, len(streamed), len(wantBytes))
				}
				return nil
			}); err != nil {
				return err
			}

			it, err := scan(nil, nil)
			if err != nil {
				return fmt.Errorf("%s Scan: %w", label, err)
			}
			if k, v := it.Next(); k == nil || !bytes.Equal(k, key) || !bytes.Equal(v, wantBytes) {
				_ = it.Close()
				return fmt.Errorf("%s Scan first entry mismatch (err=%v)", label, it.Err())
			}

			var scanDecoded testRecord
			if err = it.UnmarshalValue(&scanDecoded); err != nil || !scanDecoded.equal(rec2) {
				_ = it.Close()
				return fmt.Errorf("%s Scan UnmarshalValue = (%+v, %v)", label, scanDecoded, err)
			}

			if k, _ := it.Next(); k != nil {
				_ = it.Close()
				return fmt.Errorf("%s Scan yielded unexpected second entry", label)
			}

			if err = errors.Join(it.Err(), it.Close()); err != nil {
				return err
			}

			itPref, err := scanPrefix([]byte("item-"))
			if err != nil {
				return fmt.Errorf("%s ScanPrefix: %w", label, err)
			}

			if k, v := itPref.Next(); k == nil || !bytes.Equal(k, key) || !bytes.Equal(v, wantBytes) {
				_ = itPref.Close()
				return fmt.Errorf("%s ScanPrefix entry mismatch (err=%v)", label, itPref.Err())
			}

			if k, _ := itPref.Next(); k != nil {
				_ = itPref.Close()
				return fmt.Errorf("%s ScanPrefix yielded unexpected second entry", label)
			}

			return errors.Join(itPref.Err(), itPref.Close())
		}

		if err := s.Update(func(tx *Tx) error {
			if err := verifyTarget(
				"Tx",
				func(k []byte, v *testRecord) error { return tx.PutValue(k, v) },
				tx.Get,
				func(k []byte, dst *testRecord) error { return tx.GetValue(k, dst) },
				tx.Read,
				tx.Scan,
				tx.ScanPrefix,
			); err != nil {
				return err
			}

			var tb = tx.Bucket("orders", "active")
			return verifyTarget(
				"TxBucket",
				func(k []byte, v *testRecord) error { return tb.PutValue(k, v) },
				tb.Get,
				func(k []byte, dst *testRecord) error { return tb.GetValue(k, dst) },
				tb.Read,
				tb.Scan,
				tb.ScanPrefix,
			)
		}); err != nil {
			t.Fatal(err)
		}

		var postRoot testRecord
		if err := s.GetValue(key, &postRoot); err != nil || !postRoot.equal(rec2) {
			t.Fatalf("post-commit root GetValue = (%+v, %v)", postRoot, err)
		}

		var postBucket testRecord
		if err := s.Bucket("orders", "active").GetValue(key, &postBucket); err != nil || !postBucket.equal(rec2) {
			t.Fatalf("post-commit bucket GetValue = (%+v, %v)", postBucket, err)
		}
	})

	t.Run("brand_new_bucket_insert_then_delete_sole_key", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())

		if err := s.Update(func(tx *Tx) error {
			var (
				fresh  = tx.Bucket("fresh")
				nested = tx.Bucket("outer", "inner")
				sole   = []byte("sole")
			)

			if err := fresh.Put(sole, []byte("v1")); err != nil {
				return err
			}
			if err := nested.Put(sole, []byte("v2")); err != nil {
				return err
			}
			if err := fresh.Delete(sole); err != nil {
				return err
			}
			if err := nested.Delete(sole); err != nil {
				return err
			}

			if _, err := fresh.Get(sole); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("fresh.Get after Delete = %v, want ErrNotFound", err)
			}
			var (
				c   *Cursor
				err error
			)

			if c, err = fresh.Scan(nil, nil); err != nil {
				return err
			}

			if keys := collectCursorKeys(t, c); len(keys) != 0 {
				return fmt.Errorf("fresh.Scan = %q, want empty", keys)
			}

			if c, err = fresh.ScanPrefix([]byte("s")); err != nil {
				return err
			}

			if keys := collectCursorKeys(t, c); len(keys) != 0 {
				return fmt.Errorf("fresh.ScanPrefix = %q, want empty", keys)
			}

			var buckets []string
			if err := tx.ScanBuckets(func(name string, _ *TxBucket) error {
				buckets = append(buckets, name)
				return nil
			}); err != nil {
				return err
			}
			if len(buckets) != 0 {
				return fmt.Errorf("tx.ScanBuckets = %q, want empty", buckets)
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}

		var (
			c   *Cursor
			err error
		)

		if c, err = s.Bucket("fresh").Scan(nil, nil); err != nil {
			t.Fatal(err)
		}

		if keys := collectCursorKeys(t, c); len(keys) != 0 {
			t.Fatalf("post-commit fresh.Scan = %q, want empty", keys)
		}

		if c, err = s.Bucket("fresh").ScanPrefix([]byte("s")); err != nil {
			t.Fatal(err)
		}

		if keys := collectCursorKeys(t, c); len(keys) != 0 {
			t.Fatalf("post-commit fresh.ScanPrefix = %q, want empty", keys)
		}

		var postBuckets []string
		if err := s.ScanBuckets(func(name string, _ *Bucket) error {
			postBuckets = append(postBuckets, name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(postBuckets) != 0 {
			t.Fatalf("post-commit ScanBuckets = %q, want empty", postBuckets)
		}
	})

	t.Run("delete_committed_bucket_and_nested_lifecycle", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Bucket("solo").Put([]byte("last"), []byte("v")); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("a").Put([]byte("direct"), []byte("dv")); err != nil {
			t.Fatal(err)
		}
		if err := s.Bucket("a", "b").Put([]byte("nested"), []byte("nv")); err != nil {
			t.Fatal(err)
		}

		// Delete solo's last key and a's sole direct key while a/b remains live.
		if err := s.Update(func(tx *Tx) error {
			if err := tx.Bucket("solo").Delete([]byte("last")); err != nil {
				return err
			}
			if err := tx.Bucket("a").Delete([]byte("direct")); err != nil {
				return err
			}

			var rootBuckets []string
			if err := tx.ScanBuckets(func(name string, _ *TxBucket) error {
				rootBuckets = append(rootBuckets, name)
				return nil
			}); err != nil {
				return err
			}
			if !slices.Equal(rootBuckets, []string{"a"}) {
				return fmt.Errorf("tx.ScanBuckets = %q, want [a]", rootBuckets)
			}

			var aChildren []string
			if err := tx.Bucket("a").ScanBuckets(func(name string, _ *TxBucket) error {
				aChildren = append(aChildren, name)
				return nil
			}); err != nil {
				return err
			}
			if !slices.Equal(aChildren, []string{"b"}) {
				return fmt.Errorf("tx.Bucket(a).ScanBuckets = %q, want [b]", aChildren)
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}

		var postRoot []string
		if err := s.ScanBuckets(func(name string, _ *Bucket) error {
			postRoot = append(postRoot, name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(postRoot, []string{"a"}) {
			t.Fatalf("post-commit ScanBuckets = %q, want [a]", postRoot)
		}

		// Now delete a/b's sole key -> a must disappear from ScanBuckets.
		if err := s.Update(func(tx *Tx) error {
			if err := tx.Bucket("a", "b").Delete([]byte("nested")); err != nil {
				return err
			}

			var aChildren []string
			if err := tx.Bucket("a").ScanBuckets(func(name string, _ *TxBucket) error {
				aChildren = append(aChildren, name)
				return nil
			}); err != nil {
				return err
			}
			if len(aChildren) != 0 {
				return fmt.Errorf("tx.Bucket(a).ScanBuckets = %q, want empty", aChildren)
			}

			var rootBuckets []string
			if err := tx.ScanBuckets(func(name string, _ *TxBucket) error {
				rootBuckets = append(rootBuckets, name)
				return nil
			}); err != nil {
				return err
			}
			if len(rootBuckets) != 0 {
				return fmt.Errorf("tx.ScanBuckets = %q, want empty", rootBuckets)
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}

		postRoot = nil
		if err := s.ScanBuckets(func(name string, _ *Bucket) error {
			postRoot = append(postRoot, name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(postRoot) != 0 {
			t.Fatalf("final post-commit ScanBuckets = %q, want empty", postRoot)
		}
	})

	t.Run("tx_cursor_seek_edges", func(t *testing.T) {
		t.Run("consecutive_tombstones_at_tail", func(t *testing.T) {
			var s = openTestStore(t, t.TempDir())
			for _, k := range []string{"a", "b", "c", "d", "e"} {
				if err := s.Put([]byte(k), []byte("val-"+k)); err != nil {
					t.Fatal(err)
				}
			}

			if err := s.Update(func(tx *Tx) error {
				for _, k := range []string{"c", "d", "e", "f"} {
					if err := tx.Delete([]byte(k)); err != nil {
						return err
					}
				}

				it, err := tx.Scan(nil, nil)
				if err != nil {
					return err
				}
				if keys := collectCursorKeys(t, it); !slices.Equal(keys, []string{"a", "b"}) {
					return fmt.Errorf("Scan = %q, want [a b]", keys)
				}

				itSeekTail, err := tx.Scan(nil, nil)
				if err != nil {
					return err
				}
				defer func() { _ = itSeekTail.Close() }()

				if k, _ := itSeekTail.Seek([]byte("c")); k != nil || itSeekTail.Err() != nil {
					return fmt.Errorf("Seek(c) at tombstone tail = %q or err=%v, want (nil, nil)", k, itSeekTail.Err())
				}

				itSeekBefore, err := tx.Scan(nil, nil)
				if err != nil {
					return err
				}
				defer func() { _ = itSeekBefore.Close() }()

				if k, _ := itSeekBefore.Seek([]byte("b")); k == nil || string(k) != "b" {
					return fmt.Errorf("Seek(b) failed: err=%v", itSeekBefore.Err())
				}

				if k, _ := itSeekBefore.Seek([]byte("d")); k != nil || itSeekBefore.Err() != nil {
					return fmt.Errorf("Seek(d) at tombstone tail = %q or err=%v, want (nil, nil)", k, itSeekBefore.Err())
				}

				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})

		t.Run("pending_key_in_bounded_txbucket_scan_and_scanprefix", func(t *testing.T) {
			var s = openTestStore(t, t.TempDir())
			var b = s.Bucket("bounded")
			for _, k := range []string{"k0", "k2", "k4", "p-1", "p-3"} {
				if err := b.Put([]byte(k), []byte("base-"+k)); err != nil {
					t.Fatal(err)
				}
			}

			if err := s.Update(func(tx *Tx) error {
				var tb = tx.Bucket("bounded")
				if err := tb.Put([]byte("k1"), []byte("pending-k1")); err != nil {
					return err
				}
				if err := tb.Delete([]byte("k2")); err != nil {
					return err
				}
				if err := tb.Put([]byte("k3"), []byte("pending-k3")); err != nil {
					return err
				}
				if err := tb.Put([]byte("k5"), []byte("excluded-k5")); err != nil {
					return err
				}
				if err := tb.Put([]byte("p-2"), []byte("pending-p2")); err != nil {
					return err
				}
				if err := tb.Delete([]byte("p-3")); err != nil {
					return err
				}
				if err := tb.Put([]byte("p-4"), []byte("pending-p4")); err != nil {
					return err
				}

				it, err := tb.Scan([]byte("k1"), []byte("k5"))
				if err != nil {
					return err
				}
				defer func() { _ = it.Close() }()

				if k, v := it.Seek([]byte("k1")); k == nil || string(k) != "k1" || string(v) != "pending-k1" {
					return fmt.Errorf("bounded Seek(k1) = (%q, %q, %v)", k, v, it.Err())
				}

				if k, v := it.Seek([]byte("k2")); k == nil || string(k) != "k3" || string(v) != "pending-k3" {
					return fmt.Errorf("bounded Seek(k2) = (%q, %q, %v)", k, v, it.Err())
				}

				if k, _ := it.Next(); k == nil || string(k) != "k4" {
					return fmt.Errorf("bounded Next after k3 = (%q, %v)", k, it.Err())
				}

				if k, _ := it.Next(); k != nil || it.Err() != nil {
					return fmt.Errorf("bounded Next past end = %q or err=%v", k, it.Err())
				}

				itEnd, err := tb.Scan([]byte("k1"), []byte("k5"))
				if err != nil {
					return err
				}
				defer func() { _ = itEnd.Close() }()

				if k, _ := itEnd.Seek([]byte("k5")); k != nil || itEnd.Err() != nil {
					return fmt.Errorf("bounded Seek(end) = %q or err=%v", k, itEnd.Err())
				}

				itPref, err := tb.ScanPrefix([]byte("p-"))
				if err != nil {
					return err
				}
				defer func() { _ = itPref.Close() }()

				if k, v := itPref.Seek([]byte("p-2")); k == nil || string(k) != "p-2" || string(v) != "pending-p2" {
					return fmt.Errorf("ScanPrefix Seek(p-2) = (%q, %q, %v)", k, v, itPref.Err())
				}

				if k, v := itPref.Seek([]byte("p-3")); k == nil || string(k) != "p-4" || string(v) != "pending-p4" {
					return fmt.Errorf("ScanPrefix Seek(p-3) = (%q, %q, %v)", k, v, itPref.Err())
				}

				// Backward Seek inside TxBucket.ScanPrefix.
				if k, _ := itPref.Seek([]byte("p-0")); k == nil || string(k) != "p-1" {
					return fmt.Errorf("ScanPrefix backward Seek(p-0) = (%q, %v)", k, itPref.Err())
				}

				if k, _ := itPref.Next(); k == nil || string(k) != "p-2" {
					return fmt.Errorf("ScanPrefix Next after backward Seek = (%q, %v)", k, itPref.Err())
				}

				if k, _ := itPref.Next(); k == nil || string(k) != "p-4" {
					return fmt.Errorf("ScanPrefix Next to p-4 = (%q, %v)", k, itPref.Err())
				}

				if k, _ := itPref.Next(); k != nil || itPref.Err() != nil {
					return fmt.Errorf("ScanPrefix exhaustion = %q or err=%v", k, itPref.Err())
				}

				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})

		t.Run("backward_seek_merged_overlay", func(t *testing.T) {
			var s = openTestStore(t, t.TempDir())
			for _, kv := range []struct{ k, v string }{
				{"a", "base-a"},
				{"c", "base-c"},
				{"e", "base-e"},
				{"g", "base-g"},
			} {
				if err := s.Put([]byte(kv.k), []byte(kv.v)); err != nil {
					t.Fatal(err)
				}
			}

			if err := s.Update(func(tx *Tx) error {
				if err := tx.Put([]byte("b"), []byte("tx-b")); err != nil {
					return err
				}
				if err := tx.Put([]byte("d"), []byte("tx-d")); err != nil {
					return err
				}
				if err := tx.Delete([]byte("e")); err != nil {
					return err
				}
				if err := tx.Put([]byte("f"), []byte("tx-f")); err != nil {
					return err
				}

				it, err := tx.Scan(nil, nil)
				if err != nil {
					return err
				}
				defer func() { _ = it.Close() }()

				var steps = []struct {
					target string
					wantK  string
					wantV  string
				}{
					{target: "f", wantK: "f", wantV: "tx-f"},
					{target: "d", wantK: "d", wantV: "tx-d"},
					{target: "b", wantK: "b", wantV: "tx-b"},
					{target: "e", wantK: "f", wantV: "tx-f"},
					{target: "a", wantK: "a", wantV: "base-a"},
				}

				for _, st := range steps {
					if k, _ := it.Seek([]byte(st.target)); k == nil {
						return fmt.Errorf("Seek(%q) = nil, err=%v", st.target, it.Err())
					}

					if string(it.Key()) != st.wantK || string(it.Value()) != st.wantV {
						return fmt.Errorf("Seek(%q) = (%q, %q), want (%q, %q)", st.target, it.Key(), it.Value(), st.wantK, st.wantV)
					}
				}

				var tail []string
				for k, v := it.Next(); k != nil; k, v = it.Next() {
					tail = append(tail, string(k)+"="+string(v))
				}

				if err = it.Err(); err != nil {
					return err
				}

				var wantTail = []string{"b=tx-b", "c=base-c", "d=tx-d", "f=tx-f", "g=base-g"}
				if !slices.Equal(tail, wantTail) {
					return fmt.Errorf("tail after backward Seek(a) = %q, want %q", tail, wantTail)
				}

				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("rollback_delete_error_and_panic", func(t *testing.T) {
		var seedStore = func(t *testing.T) *Store {
			t.Helper()
			var s = openTestStore(t, t.TempDir())
			if err := s.Put([]byte("root-k"), []byte("root-v")); err != nil {
				t.Fatal(err)
			}
			if err := s.Bucket("b1").Put([]byte("k1"), []byte("v1")); err != nil {
				t.Fatal(err)
			}
			if err := s.Bucket("b2", "sub").Put([]byte("k2"), []byte("v2")); err != nil {
				t.Fatal(err)
			}
			return s
		}

		var assertIntact = func(t *testing.T, s *Store) {
			t.Helper()
			assertStoreValue(t, s, []byte("root-k"), []byte("root-v"))
			assertBucketValue(t, s.Bucket("b1"), []byte("k1"), []byte("v1"))
			assertBucketValue(t, s.Bucket("b2", "sub"), []byte("k2"), []byte("v2"))

			if _, err := s.Get([]byte("temp")); !errors.Is(err, ErrNotFound) {
				t.Fatalf("rolled-back key temp = %v, want ErrNotFound", err)
			}

			var buckets []string
			if err := s.ScanBuckets(func(name string, _ *Bucket) error {
				buckets = append(buckets, name)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(buckets, []string{"b1", "b2"}) {
				t.Fatalf("ScanBuckets = %q, want [b1 b2]", buckets)
			}

			var sub []string
			if err := s.Bucket("b2").ScanBuckets(func(name string, _ *Bucket) error {
				sub = append(sub, name)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(sub, []string{"sub"}) {
				t.Fatalf("b2.ScanBuckets = %q, want [sub]", sub)
			}
		}

		var mutateAndDelete = func(tx *Tx) error {
			if err := tx.Delete([]byte("root-k")); err != nil {
				return err
			}
			if err := tx.Bucket("b1").Delete([]byte("k1")); err != nil {
				return err
			}
			if err := tx.Bucket("b2", "sub").Delete([]byte("k2")); err != nil {
				return err
			}
			if err := tx.Put([]byte("temp"), []byte("v")); err != nil {
				return err
			}

			var buckets []string
			if err := tx.ScanBuckets(func(name string, _ *TxBucket) error {
				buckets = append(buckets, name)
				return nil
			}); err != nil {
				return err
			}
			if len(buckets) != 0 {
				return fmt.Errorf("expected empty RYOW ScanBuckets before abort, got %q", buckets)
			}
			return nil
		}

		t.Run("error", func(t *testing.T) {
			var (
				s       = seedStore(t)
				wantErr = errors.New("abort after deletes")
			)

			err := s.Update(func(tx *Tx) error {
				if err := mutateAndDelete(tx); err != nil {
					return err
				}
				return wantErr
			})
			if !errors.Is(err, wantErr) {
				t.Fatalf("Update = %v, want %v", err, wantErr)
			}

			assertIntact(t, s)
		})

		t.Run("panic", func(t *testing.T) {
			var (
				s         = seedStore(t)
				recovered any
			)

			func() {
				defer func() {
					recovered = recover()
				}()

				_ = s.Update(func(tx *Tx) error {
					if err := mutateAndDelete(tx); err != nil {
						return err
					}
					panic("delete panic")
				})
			}()

			if recovered != "delete panic" {
				t.Fatalf("recovered = %v, want %q", recovered, "delete panic")
			}

			assertIntact(t, s)
			if err := s.Update(func(tx *Tx) error {
				return tx.Put([]byte("after-panic"), []byte("ok"))
			}); err != nil {
				t.Fatalf("Update after panic = %v", err)
			}
			assertStoreValue(t, s, []byte("after-panic"), []byte("ok"))
		})
	})
}

func encodeTestRecord(rec testRecord) (out []byte, err error) {
	var w = getEnkodoWriter()
	defer putEnkodoWriter(w)

	if err = w.Encode(&rec); err != nil {
		return nil, err
	}

	return bytes.Clone(w.Bytes()), nil
}

func Test_Tx_NilAndClosedGuards(t *testing.T) {
	t.Run("nil_tx_and_nil_txbucket", func(t *testing.T) {
		var (
			nilTx *Tx
			nilB  *TxBucket
			rec   testRecord
		)

		if nilTx.Writable() {
			t.Fatal("nil Tx.Writable() = true, want false")
		}
		if nilTx.Bucket("a") == nil {
			t.Fatal("nil Tx.Bucket() = nil, want non-nil guarded TxBucket")
		}
		if nilB.Bucket("a") == nil {
			t.Fatal("nil TxBucket.Bucket() = nil, want non-nil guarded TxBucket")
		}

		var checks = []struct {
			name string
			err  error
		}{
			{name: "Tx.Get", err: func() error { _, e := nilTx.Get([]byte("k")); return e }()},
			{name: "Tx.GetValue", err: nilTx.GetValue([]byte("k"), &rec)},
			{name: "Tx.Read", err: nilTx.Read([]byte("k"), func(io.ReadSeeker) error { return nil })},
			{name: "Tx.Put", err: nilTx.Put([]byte("k"), []byte("v"))},
			{name: "Tx.PutValue", err: nilTx.PutValue([]byte("k"), &rec)},
			{name: "Tx.Delete", err: nilTx.Delete([]byte("k"))},
			{name: "Tx.Scan", err: func() error { _, e := nilTx.Scan(nil, nil); return e }()},
			{name: "Tx.ScanPrefix", err: func() error { _, e := nilTx.ScanPrefix(nil); return e }()},
			{name: "Tx.ScanBuckets", err: nilTx.ScanBuckets(func(string, *TxBucket) error { return nil })},
			{name: "Tx.viewRaw", err: nilTx.viewRaw([]byte("k"), func([]byte) error { return nil })},
			{name: "Tx.scanRaw", err: func() error { _, e := nilTx.scanRaw(nil, nil, nil, false); return e }()},
			{name: "Tx.Bucket.Get", err: func() error { _, e := nilTx.Bucket("b").Get([]byte("k")); return e }()},
			{name: "TxBucket.Bucket.Get", err: func() error { _, e := nilB.Bucket("b").Get([]byte("k")); return e }()},
			{name: "TxBucket.Get", err: func() error { _, e := nilB.Get([]byte("k")); return e }()},
			{name: "TxBucket.GetValue", err: nilB.GetValue([]byte("k"), &rec)},
			{name: "TxBucket.Read", err: nilB.Read([]byte("k"), func(io.ReadSeeker) error { return nil })},
			{name: "TxBucket.Put", err: nilB.Put([]byte("k"), []byte("v"))},
			{name: "TxBucket.PutValue", err: nilB.PutValue([]byte("k"), &rec)},
			{name: "TxBucket.Delete", err: nilB.Delete([]byte("k"))},
			{name: "TxBucket.Scan", err: func() error { _, e := nilB.Scan(nil, nil); return e }()},
			{name: "TxBucket.ScanPrefix", err: func() error { _, e := nilB.ScanPrefix(nil); return e }()},
			{name: "TxBucket.ScanBuckets", err: nilB.ScanBuckets(func(string, *TxBucket) error { return nil })},
		}

		for _, c := range checks {
			if !errors.Is(c.err, ErrTxClosed) {
				t.Errorf("%s = %v, want ErrTxClosed", c.name, c.err)
			}
		}
	})

	t.Run("closed_tx_internal_guards_and_cursor_seek", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}

		var (
			escapedTx *Tx
			escapedIt *Cursor
		)

		if err := s.View(func(tx *Tx) error {
			escapedTx = tx
			var err error
			if escapedIt, err = tx.Scan(nil, nil); err != nil {
				return err
			}

			// Reversed bounds inside Tx return an immediately exhausted cursor.
			revIt, revErr := tx.Scan([]byte("z"), []byte("a"))
			if revErr != nil {
				return revErr
			}
			if k, _ := revIt.Next(); k != nil || revIt.Err() != nil {
				_ = revIt.Close()
				return fmt.Errorf("reversed tx.Scan yielded entry or err=%v", revIt.Err())
			}

			return revIt.Close()
		}); err != nil {
			t.Fatal(err)
		}

		if err := escapedTx.viewRaw([]byte("k1"), func([]byte) error { return nil }); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("closed Tx.viewRaw = %v, want ErrTxClosed", err)
		}
		if _, err := escapedTx.scanRaw(nil, nil, nil, false); !errors.Is(err, ErrTxClosed) {
			t.Fatalf("closed Tx.scanRaw = %v, want ErrTxClosed", err)
		}
		if err := escapedTx.close(); err != nil {
			t.Fatalf("second Tx.close = %v, want nil", err)
		}
		if k, _ := escapedIt.Seek([]byte("k1")); k != nil || !errors.Is(escapedIt.Err(), ErrTxClosed) {
			t.Fatalf("escaped Cursor.Seek = err %v, want ErrTxClosed", escapedIt.Err())
		}
	})
}

func Test_Tx_ScanBuckets_NilAndErrors(t *testing.T) {
	var s = openTestStore(t, t.TempDir())
	if err := s.Bucket("a", "child").Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := s.Bucket("b").Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}

	var wantErr = errors.New("stop bucket scan")
	if err := s.View(func(tx *Tx) error {
		if err := tx.ScanBuckets(nil); err != nil {
			return fmt.Errorf("tx.ScanBuckets(nil) = %v, want nil", err)
		}
		if err := tx.Bucket("a").ScanBuckets(nil); err != nil {
			return fmt.Errorf("txBucket.ScanBuckets(nil) = %v, want nil", err)
		}

		var seen []string
		err := tx.ScanBuckets(func(name string, b *TxBucket) error {
			seen = append(seen, name)
			return wantErr
		})
		if !errors.Is(err, wantErr) || len(seen) != 1 {
			return fmt.Errorf("tx.ScanBuckets error propagation = (%v, seen=%v), want (%v, len=1)", err, seen, wantErr)
		}

		err = tx.Bucket("a").ScanBuckets(func(name string, b *TxBucket) error {
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			return fmt.Errorf("txBucket.ScanBuckets error propagation = %v, want %v", err, wantErr)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Invalid bucket key framing inside Tx.ScanBuckets returns an error.
	if err := s.Update(func(tx *Tx) error {
		tx.pending = map[string]txEntry{
			string([]byte{bucketSegmentSep, 5, 'a'}): {value: []byte("bad")},
		}
		err := tx.ScanBuckets(func(string, *TxBucket) error { return nil })
		tx.pending = nil
		if err == nil {
			return errors.New("expected invalid bucket key framing error, got nil")
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func Test_Tx_Update_GetValueAfterDelete(t *testing.T) {
	var (
		s    = openTestStore(t, t.TempDir())
		rec1 = testRecord{ID: 1, Name: "committed", Active: true}
		rec2 = testRecord{ID: 2, Name: "pending", Active: false}
	)

	if err := s.PutValue([]byte("committed-k"), &rec1); err != nil {
		t.Fatal(err)
	}
	if err := s.Bucket("b").PutValue([]byte("committed-bk"), &rec1); err != nil {
		t.Fatal(err)
	}

	if err := s.Update(func(tx *Tx) error {
		var dst testRecord
		if err := tx.Delete([]byte("committed-k")); err != nil {
			return err
		}
		if err := tx.GetValue([]byte("committed-k"), &dst); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("tx.GetValue after Delete(committed) = %v, want ErrNotFound", err)
		}

		if err := tx.PutValue([]byte("pending-k"), &rec2); err != nil {
			return err
		}
		if err := tx.Delete([]byte("pending-k")); err != nil {
			return err
		}
		if err := tx.GetValue([]byte("pending-k"), &dst); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("tx.GetValue after PutValue+Delete = %v, want ErrNotFound", err)
		}

		var tb = tx.Bucket("b")
		if err := tb.Delete([]byte("committed-bk")); err != nil {
			return err
		}
		if err := tb.GetValue([]byte("committed-bk"), &dst); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("tb.GetValue after Delete = %v, want ErrNotFound", err)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func Test_Tx_Cursor_LastAndPrev(t *testing.T) {
	t.Run("view tx reverse scan and direction switching", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		for _, k := range []string{"a", "b", "c", "d"} {
			if err := s.Put([]byte(k), []byte("v-"+k)); err != nil {
				t.Fatal(err)
			}
		}

		if err := s.View(func(tx *Tx) error {
			var it, err = tx.Scan([]byte("b"), []byte("d"))
			if err != nil {
				return err
			}
			defer func() { _ = it.Close() }()

			if k, v := it.Last(); k == nil || string(k) != "c" || string(v) != "v-c" {
				return fmt.Errorf("View Last() = (%q, %q, %v)", k, v, it.Err())
			}

			if k, _ := it.Prev(); k == nil || string(k) != "b" {
				return fmt.Errorf("View Prev() = (%q, %v)", k, it.Err())
			}

			if k, _ := it.Next(); k == nil || string(k) != "c" {
				return fmt.Errorf("View Next() = (%q, %v)", k, it.Err())
			}

			if k, _ := it.Next(); k != nil || it.Err() != nil {
				return fmt.Errorf("View Next() past end = %q or err=%v", k, it.Err())
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ryow overlay reverse scan bounds and direction switching", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		for _, kv := range []struct{ k, v string }{
			{"a", "base-a"},
			{"b", "base-b"},
			{"c", "base-c"},
			{"e", "base-e"},
			{"g", "base-g"},
			{"h", "base-h"},
			{"z", "base-z"},
		} {
			if err := s.Put([]byte(kv.k), []byte(kv.v)); err != nil {
				t.Fatal(err)
			}
		}

		var bigVal = bytes.Repeat([]byte("x"), 512)
		if err := s.Put([]byte("f"), bigVal); err != nil {
			t.Fatal(err)
		}

		if err := s.Update(func(tx *Tx) error {
			// Delete at start ("a"), middle ("c", absent "d", "g"), and tail ("z").
			// Overwrite "b" and "f", insert "0" (empty value) and "bb" (overlay-only) and "y" (overlay-only).
			for _, del := range []string{"a", "c", "d", "g", "z"} {
				if err := tx.Delete([]byte(del)); err != nil {
					return err
				}
			}

			if err := tx.Put([]byte(""), []byte{}); err != nil {
				return err
			}
			if err := tx.Put([]byte("b"), []byte("tx-b")); err != nil {
				return err
			}
			if err := tx.Put([]byte("bb"), []byte("tx-bb")); err != nil {
				return err
			}
			if err := tx.Put([]byte("f"), []byte("tx-f")); err != nil {
				return err
			}
			if err := tx.Put([]byte("y"), []byte("tx-y")); err != nil {
				return err
			}

			// Full reverse scan over merged base + overlay.
			var it, err = tx.Scan(nil, nil)
			if err != nil {
				return err
			}

			var got []string
			for k, _ := it.Last(); k != nil; k, _ = it.Prev() {
				got = append(got, string(it.Key())+"="+string(it.Value()))
			}

			if err = errors.Join(it.Err(), it.Close()); err != nil {
				return err
			}

			var want = []string{"y=tx-y", "h=base-h", "f=tx-f", "e=base-e", "bb=tx-bb", "b=tx-b", "="}
			if !slices.Equal(got, want) {
				return fmt.Errorf("RYOW reverse Scan = %q, want %q", got, want)
			}

			// Bounded scan [b, h): excludes "", "h", "y", "z".
			if it, err = tx.Scan([]byte("b"), []byte("h")); err != nil {
				return err
			}
			defer func() { _ = it.Close() }()

			var boundedGot []string
			for k, v := it.Last(); k != nil; k, v = it.Prev() {
				boundedGot = append(boundedGot, string(k)+"="+string(v))
			}

			if err = it.Err(); err != nil {
				return err
			}

			var boundedWant = []string{"f=tx-f", "e=base-e", "bb=tx-bb", "b=tx-b"}
			if !slices.Equal(boundedGot, boundedWant) {
				return fmt.Errorf("RYOW bounded reverse Scan = %q, want %q", boundedGot, boundedWant)
			}

			// Direction switching across base-only, overlay-only, overwritten, and tombstone boundaries.
			if it, err = tx.Scan([]byte("b"), []byte("h")); err != nil {
				return err
			}
			defer func() { _ = it.Close() }()

			var assertAt = func(step, wantK, wantV string, nav func() ([]byte, []byte)) error {
				var k, v = nav()
				if k == nil {
					return fmt.Errorf("%s: got nil, err=%v", step, it.Err())
				}

				if string(k) != wantK || string(v) != wantV {
					return fmt.Errorf("%s: got (%q, %q), want (%q, %q)", step, k, v, wantK, wantV)
				}

				return nil
			}

			if err = assertAt("Next 1", "b", "tx-b", it.Next); err != nil {
				return err
			}

			if err = assertAt("Next 2", "bb", "tx-bb", it.Next); err != nil {
				return err
			}

			if err = assertAt("Prev from overlay-only", "b", "tx-b", it.Prev); err != nil {
				return err
			}

			if err = assertAt("Next from overwritten", "bb", "tx-bb", it.Next); err != nil {
				return err
			}

			if err = assertAt("Next across tombstones c,d to base-only e", "e", "base-e", it.Next); err != nil {
				return err
			}

			if err = assertAt("Prev from base-only across tombstones to bb", "bb", "tx-bb", it.Prev); err != nil {
				return err
			}

			if err = assertAt("Seek(d) skips tombstone to e", "e", "base-e", func() ([]byte, []byte) { return it.Seek([]byte("d")) }); err != nil {
				return err
			}

			if err = assertAt("Prev after Seek(d)", "bb", "tx-bb", it.Prev); err != nil {
				return err
			}

			if err = assertAt("Last() in [b, h)", "f", "tx-f", it.Last); err != nil {
				return err
			}

			if err = assertAt("Prev from Last", "e", "base-e", it.Prev); err != nil {
				return err
			}

			if err = assertAt("Next back to f", "f", "tx-f", it.Next); err != nil {
				return err
			}

			if k, _ := it.Next(); k != nil || it.Err() != nil {
				return fmt.Errorf("Next past end = %q or err=%v", k, it.Err())
			}

			// Seek(< start) clamps to start and cannot Prev past start.
			if it, err = tx.Scan([]byte("e"), []byte("h")); err != nil {
				return err
			}
			defer func() { _ = it.Close() }()

			if err = assertAt("Seek(< start)", "e", "base-e", func() ([]byte, []byte) { return it.Seek([]byte("a")) }); err != nil {
				return err
			}

			if k, _ := it.Prev(); k != nil || it.Err() != nil {
				return fmt.Errorf("Prev past start = %q or err=%v", k, it.Err())
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("all deleted range and TxBucket ScanPrefix", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		var b = s.Bucket("items")
		for _, k := range []string{"k1", "k2", "p-1", "p-2", "p-3"} {
			if err := b.Put([]byte(k), []byte("base-"+k)); err != nil {
				t.Fatal(err)
			}
		}

		if err := s.Update(func(tx *Tx) error {
			var tb = tx.Bucket("items")
			if err := tb.Delete([]byte("k1")); err != nil {
				return err
			}
			if err := tb.Delete([]byte("k2")); err != nil {
				return err
			}
			if err := tb.Delete([]byte("p-2")); err != nil {
				return err
			}
			if err := tb.Put([]byte("p-4"), []byte("tx-p4")); err != nil {
				return err
			}

			var emptyIt, err = tb.Scan([]byte("k1"), []byte("k3"))
			if err != nil {
				return err
			}
			if k, _ := emptyIt.Last(); k != nil || emptyIt.Err() != nil {
				return fmt.Errorf("all-deleted Last() = %q or err=%v", k, emptyIt.Err())
			}

			var prefIt *Cursor
			if prefIt, err = tb.ScanPrefix([]byte("p-")); err != nil {
				return err
			}
			defer func() { _ = prefIt.Close() }()

			var got []string
			for k, v := prefIt.Last(); k != nil; k, v = prefIt.Prev() {
				got = append(got, string(k)+"="+string(v))
			}

			if err = prefIt.Err(); err != nil {
				return err
			}

			var want = []string{"p-4=tx-p4", "p-3=base-p-3", "p-1=base-p-1"}
			if !slices.Equal(got, want) {
				return fmt.Errorf("TxBucket ScanPrefix reverse = %q, want %q", got, want)
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("escaped cursors report ErrTxClosed on Last and Prev", func(t *testing.T) {
		var s = openTestStore(t, t.TempDir())
		if err := s.Put([]byte("k1"), []byte("v1")); err != nil {
			t.Fatal(err)
		}
		if err := s.Put([]byte("k2"), []byte("v2")); err != nil {
			t.Fatal(err)
		}

		var (
			escapedLast *Cursor
			escapedPrev *Cursor
		)

		if err := s.View(func(tx *Tx) error {
			var err error
			if escapedLast, err = tx.Scan(nil, nil); err != nil {
				return err
			}
			if escapedPrev, err = tx.Scan(nil, nil); err != nil {
				return err
			}
			if k, _ := escapedPrev.Next(); k == nil {
				return fmt.Errorf("escapedPrev initial Next failed: %v", escapedPrev.Err())
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if k, _ := escapedLast.Last(); k != nil || !errors.Is(escapedLast.Err(), ErrTxClosed) {
			t.Fatalf("escaped Last() err = %v, want ErrTxClosed", escapedLast.Err())
		}

		if k, _ := escapedPrev.Prev(); k != nil || !errors.Is(escapedPrev.Err(), ErrTxClosed) {
			t.Fatalf("escaped Prev() err = %v, want ErrTxClosed", escapedPrev.Err())
		}
	})
}
