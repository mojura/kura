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
			if keys := collectIteratorKeys(t, it); !slices.Equal(keys, []string{"k1", "k2", "rec"}) {
				return fmt.Errorf("tx.Scan = %q, want [k1 k2 rec]", keys)
			}

			if it, scanErr = tx.ScanPrefix([]byte("k")); scanErr != nil {
				return scanErr
			}
			if keys := collectIteratorKeys(t, it); !slices.Equal(keys, []string{"k1", "k2"}) {
				return fmt.Errorf("tx.ScanPrefix = %q, want [k1 k2]", keys)
			}

			if it, scanErr = tb.Scan(nil, nil); scanErr != nil {
				return scanErr
			}
			if keys := collectIteratorKeys(t, it); !slices.Equal(keys, []string{"u1", "u2"}) {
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
			escapedIt *Iterator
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
			for it.Next() {
				var k = string(it.KeyView())
				if k == "r" {
					gotPairs = append(gotPairs, "r=rec")
					continue
				}
				gotPairs = append(gotPairs, k+"="+string(it.ValueView()))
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
				var ok = it.Seek([]byte(sc.target))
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
			escapedIt *Iterator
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
					for it.Next() {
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

func assertTxClosed(t *testing.T, tx *Tx, b *TxBucket, it *Iterator) {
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

	if it.Next() {
		t.Error("escaped Iterator.Next() returned true after tx close")
	}
	if !errors.Is(it.Err(), ErrTxClosed) {
		t.Errorf("escaped Iterator.Err() = %v, want ErrTxClosed", it.Err())
	}
}
