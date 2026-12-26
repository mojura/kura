package kura

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

type txStreamBlob struct {
	Data []byte
}

func (b *txStreamBlob) MarshalEnkodo(enc *enkodo.Encoder) (err error) {
	enc.Bytes(b.Data)
	return nil
}

func (b *txStreamBlob) UnmarshalEnkodo(dec *enkodo.Decoder) (err error) {
	return dec.Bytes(&b.Data)
}

func Test_Tx_Write_InlineAndExternalReadYourOwnWrites(t *testing.T) {
	var (
		dir   = t.TempDir()
		s     *Store
		err   error
		val64 = makePattern(valuelog.InlineLimit, 0x11)
		val65 = makePattern(valuelog.InlineLimit+1, 0x22)
		big   = makePattern(128<<10, 0x33)
	)

	if s, err = NewStoreWithOptions(dir, Options{
		VerifyValueChecksum: true,
		DisableAutoCompact:  true,
	}); err != nil {
		t.Fatal(err)
	}

	var blobSrc = txStreamBlob{Data: makePattern(4096, 0x44)}
	var encodedBlob []byte
	if encodedBlob, err = enkodo.Marshal(&blobSrc); err != nil {
		t.Fatal(err)
	}

	var logSizeAfterTxWrites uint64
	if err = s.Update(func(tx *Tx) error {
		var beforeEmpty = s.Stats().ValueLogBytes
		if err = tx.Write([]byte("a-empty"), func(w io.Writer) error {
			return nil
		}); err != nil {
			return err
		}

		if err = tx.Write([]byte("b-inline-64"), func(w io.Writer) error {
			if _, wErr := w.Write(val64[:20]); wErr != nil {
				return wErr
			}

			_, wErr := w.Write(val64[20:])
			return wErr
		}); err != nil {
			return err
		}

		if got := s.Stats().ValueLogBytes; got != beforeEmpty {
			return fmt.Errorf("inline Tx.Write advanced values.log: before=%d after=%d", beforeEmpty, got)
		}

		if err = tx.Write([]byte("c-ext-65"), func(w io.Writer) error {
			if _, wErr := w.Write(val65[:40]); wErr != nil {
				return wErr
			}

			_, wErr := w.Write(val65[40:])
			return wErr
		}); err != nil {
			return err
		}

		if err = tx.Write([]byte("d-big"), func(w io.Writer) error {
			for off := 0; off < len(big); off += 4096 {
				var end = min(off+4096, len(big))
				if _, wErr := w.Write(big[off:end]); wErr != nil {
					return wErr
				}
			}

			return nil
		}); err != nil {
			return err
		}

		if err = tx.Write([]byte("e-enkodo"), func(w io.Writer) error {
			_, wErr := w.Write(encodedBlob)
			return wErr
		}); err != nil {
			return err
		}

		logSizeAfterTxWrites = tx.view.generation.values.Size()

		// Read-your-own-writes via Get.
		var want = map[string][]byte{
			"a-empty":     {},
			"b-inline-64": val64,
			"c-ext-65":    val65,
			"d-big":       big,
			"e-enkodo":    encodedBlob,
		}

		for k, wantVal := range want {
			var got []byte
			if got, err = tx.Get([]byte(k)); err != nil {
				return fmt.Errorf("tx.Get(%q): %w", k, err)
			}

			if !bytes.Equal(got, wantVal) {
				return fmt.Errorf("tx.Get(%q) mismatch: len %d vs %d", k, len(got), len(wantVal))
			}

			// Read-your-own-writes via Read + Seek.
			if err = tx.Read([]byte(k), func(r io.ReadSeeker) error {
				var all []byte
				if all, err = io.ReadAll(r); err != nil {
					return err
				}

				if !bytes.Equal(all, wantVal) {
					return fmt.Errorf("tx.Read(%q) mismatch", k)
				}

				if len(wantVal) > 10 {
					if _, err = r.Seek(10, io.SeekStart); err != nil {
						return err
					}

					var tail []byte
					if tail, err = io.ReadAll(r); err != nil {
						return err
					}

					if !bytes.Equal(tail, wantVal[10:]) {
						return fmt.Errorf("tx.Read(%q) seek mismatch", k)
					}
				}

				return nil
			}); err != nil {
				return fmt.Errorf("tx.Read(%q): %w", k, err)
			}
		}

		// Read-your-own-writes via GetValue (external enkodo record).
		var decoded txStreamBlob
		if err = tx.GetValue([]byte("e-enkodo"), &decoded); err != nil {
			return fmt.Errorf("tx.GetValue: %w", err)
		}

		if !bytes.Equal(decoded.Data, blobSrc.Data) {
			return errors.New("tx.GetValue payload mismatch")
		}

		// Read-your-own-writes via ForEach.
		var seenKeys []string
		if err = tx.ForEach(func(k, v []byte) error {
			seenKeys = append(seenKeys, string(k))
			if !bytes.Equal(v, want[string(k)]) {
				return fmt.Errorf("tx.ForEach(%q) value mismatch", k)
			}

			return nil
		}); err != nil {
			return err
		}

		if len(seenKeys) != len(want) {
			return fmt.Errorf("tx.ForEach saw %d keys, want %d", len(seenKeys), len(want))
		}

		// Read-your-own-writes via Scan (forward and backward).
		var c *Cursor
		if c, err = tx.Scan(nil, nil); err != nil {
			return err
		}
		defer func() { _ = c.Close() }()

		var revCount int
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			revCount++
			if !bytes.Equal(v, want[string(k)]) {
				return fmt.Errorf("tx.Scan reverse(%q) value mismatch", k)
			}
		}

		if err = c.Err(); err != nil {
			return err
		}

		if revCount != len(want) {
			return fmt.Errorf("tx.Scan reverse saw %d keys, want %d", revCount, len(want))
		}

		return nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// Verify commit did not re-append external streamed values to values.log.
	if got := s.live.Load().generation.values.Size(); got != logSizeAfterTxWrites {
		t.Fatalf("values.log grew on commit: got %d, want %d", got, logSizeAfterTxWrites)
	}

	// Verify persistence after Close + Reopen.
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	var wantPost = map[string][]byte{
		"a-empty":     {},
		"b-inline-64": val64,
		"c-ext-65":    val65,
		"d-big":       big,
		"e-enkodo":    encodedBlob,
	}

	for k, wantVal := range wantPost {
		var got []byte
		if got, err = s.Get([]byte(k)); err != nil {
			t.Fatalf("reopened Get(%q): %v", k, err)
		}

		if !bytes.Equal(got, wantVal) {
			t.Fatalf("reopened Get(%q) mismatch: len %d vs %d", k, len(got), len(wantVal))
		}
	}
}

func Test_TxBucket_Write_NestedAndVisibility(t *testing.T) {
	var (
		dir  = t.TempDir()
		s    *Store
		err  error
		val1 = makePattern(32, 0x51)
		val2 = makePattern(16<<10, 0x62)
		val3 = makePattern(64<<10, 0x73)
		key  = []byte("item")
	)

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}

	if err = s.Update(func(tx *Tx) error {
		var (
			b1     = tx.Bucket("docs")
			b2     = tx.Bucket("media")
			nested = b2.Bucket("video", "2026")
		)

		if err = b1.Write(key, func(w io.Writer) error {
			_, wErr := w.Write(val1)
			return wErr
		}); err != nil {
			return err
		}

		if err = b2.Write(key, func(w io.Writer) error {
			_, wErr := w.Write(val2)
			return wErr
		}); err != nil {
			return err
		}

		if err = nested.Write(key, func(w io.Writer) error {
			_, wErr := w.Write(val3)
			return wErr
		}); err != nil {
			return err
		}

		// Root must not see bucketed keys.
		if _, getErr := tx.Get(key); !errors.Is(getErr, ErrNotFound) {
			return fmt.Errorf("root tx.Get(item) = %v, want ErrNotFound", getErr)
		}

		// HasBuckets and BucketCursor must see streamed bucket writes.
		var has bool
		if has, err = tx.HasBuckets(); err != nil || !has {
			return fmt.Errorf("tx.HasBuckets() = (%v, %v), want (true, nil)", has, err)
		}

		if has, err = b2.HasBuckets(); err != nil || !has {
			return fmt.Errorf("b2.HasBuckets() = (%v, %v), want (true, nil)", has, err)
		}

		var bc *BucketCursor
		if bc, err = tx.BucketCursor(); err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()

		var names []string
		for name, _ := bc.Next(); name != nil; name, _ = bc.Next() {
			names = append(names, string(name))
		}

		if err = bc.Err(); err != nil {
			return err
		}

		if len(names) != 2 || names[0] != "docs" || names[1] != "media" {
			return fmt.Errorf("tx.BucketCursor() = %v, want [docs media]", names)
		}

		// Verify reads via Get, Read, and ForEach on nested bucket.
		var got []byte
		if got, err = nested.Get(key); err != nil || !bytes.Equal(got, val3) {
			return fmt.Errorf("nested.Get mismatch: len=%d err=%v", len(got), err)
		}

		if err = nested.Read(key, func(r io.ReadSeeker) error {
			var streamed []byte
			if streamed, err = io.ReadAll(r); err != nil {
				return err
			}

			if !bytes.Equal(streamed, val3) {
				return errors.New("nested.Read mismatch")
			}

			return nil
		}); err != nil {
			return err
		}

		var count int
		if err = nested.ForEach(func(k, v []byte) error {
			count++
			if !bytes.Equal(k, key) || !bytes.Equal(v, val3) {
				return errors.New("nested.ForEach mismatch")
			}

			return nil
		}); err != nil {
			return err
		}

		if count != 1 {
			return fmt.Errorf("nested.ForEach count = %d, want 1", count)
		}

		return nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	var checks = []struct {
		name string
		b    *Bucket
		want []byte
	}{
		{"docs", s.Bucket("docs"), val1},
		{"media", s.Bucket("media"), val2},
		{"nested", s.Bucket("media", "video", "2026"), val3},
	}

	for _, tc := range checks {
		var got []byte
		if got, err = tc.b.Get(key); err != nil {
			t.Fatalf("%s Get: %v", tc.name, err)
		}

		if !bytes.Equal(got, tc.want) {
			t.Fatalf("%s mismatch: len %d vs %d", tc.name, len(got), len(tc.want))
		}
	}
}

func Test_Tx_Write_OverwriteAndDeleteInSameTx(t *testing.T) {
	var (
		dir  = t.TempDir()
		s    *Store
		err  error
		ext1 = makePattern(2048, 0x1a)
		ext2 = makePattern(4096, 0x2b)
		ext3 = makePattern(3072, 0x3c)
		ext4 = makePattern(1024, 0x4d)
	)

	if s, err = NewStoreWithOptions(dir, Options{
		VerifyValueChecksum: true,
		DisableAutoCompact:  true,
	}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	if err = s.Put([]byte("k-del-existing"), []byte("old")); err != nil {
		t.Fatal(err)
	}

	if err = s.Bucket("b-del").Put([]byte("committed"), []byte("v")); err != nil {
		t.Fatal(err)
	}

	var deadBefore = s.live.Load().generation.deadValueBytes.Load()

	if err = s.Update(func(tx *Tx) error {
		// 1. Stream external, then overwrite with inline Put.
		if err = tx.Write([]byte("k-over-put"), func(w io.Writer) error {
			_, wErr := w.Write(ext1)
			return wErr
		}); err != nil {
			return err
		}

		if err = tx.Put([]byte("k-over-put"), []byte("inline-final")); err != nil {
			return err
		}

		// 2. Stream external, then overwrite with another external Write.
		if err = tx.Write([]byte("k-over-write"), func(w io.Writer) error {
			_, wErr := w.Write(ext2)
			return wErr
		}); err != nil {
			return err
		}

		if err = tx.Write([]byte("k-over-write"), func(w io.Writer) error {
			_, wErr := w.Write(ext3)
			return wErr
		}); err != nil {
			return err
		}

		// 3. Stream external on existing key, then Delete it.
		if err = tx.Write([]byte("k-del-existing"), func(w io.Writer) error {
			_, wErr := w.Write(ext4)
			return wErr
		}); err != nil {
			return err
		}

		if err = tx.Delete([]byte("k-del-existing")); err != nil {
			return err
		}

		// 4. Stream external in bucket, then DeleteBucket.
		if err = tx.Bucket("b-del").Write([]byte("streamed"), func(w io.Writer) error {
			_, wErr := w.Write(ext4)
			return wErr
		}); err != nil {
			return err
		}

		if err = tx.DeleteBucket("b-del"); err != nil {
			return err
		}

		// Verify visibility inside the same tx.
		var got []byte
		if got, err = tx.Get([]byte("k-over-put")); err != nil || string(got) != "inline-final" {
			return fmt.Errorf("k-over-put = (%q, %v)", got, err)
		}

		if got, err = tx.Get([]byte("k-over-write")); err != nil || !bytes.Equal(got, ext3) {
			return fmt.Errorf("k-over-write len=%d err=%v", len(got), err)
		}

		if _, err = tx.Get([]byte("k-del-existing")); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("k-del-existing = %v, want ErrNotFound", err)
		}

		if _, err = tx.Bucket("b-del").Get([]byte("streamed")); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("b-del/streamed = %v, want ErrNotFound", err)
		}

		return nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// Verify deadValueBytes accounted for ext1, ext2, and both ext4 records.
	var (
		deadAfter = s.live.Load().generation.deadValueBytes.Load()
		wantDead  = uint64(valuelog.HeaderSize+len(frameBucketKey(rootBucketPrefix, []byte("k-over-put")))+len(ext1)) +
			uint64(valuelog.HeaderSize+len(frameBucketKey(rootBucketPrefix, []byte("k-over-write")))+len(ext2)) +
			uint64(valuelog.HeaderSize+len(frameBucketKey(rootBucketPrefix, []byte("k-del-existing")))+len(ext4)) +
			uint64(valuelog.HeaderSize+len(frameBucketKey(encodeBucketPrefix(nil, "b-del"), []byte("streamed")))+len(ext4))
	)

	if deadAfter-deadBefore != wantDead {
		t.Fatalf("deadValueBytes delta = %d, want %d", deadAfter-deadBefore, wantDead)
	}

	if published := s.live.Load().generation.index.Metadata().DeadValueBytes; published != deadAfter {
		t.Fatalf("published deadValueBytes = %d, want %d", published, deadAfter)
	}

	// Verify committed state.
	var got []byte
	if got, err = s.Get([]byte("k-over-put")); err != nil || string(got) != "inline-final" {
		t.Fatalf("committed k-over-put = (%q, %v)", got, err)
	}

	if got, err = s.Get([]byte("k-over-write")); err != nil || !bytes.Equal(got, ext3) {
		t.Fatalf("committed k-over-write len=%d err=%v", len(got), err)
	}

	if _, err = s.Get([]byte("k-del-existing")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("committed k-del-existing = %v, want ErrNotFound", err)
	}

	if _, err = s.Bucket("b-del").Get([]byte("streamed")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("committed b-del/streamed = %v, want ErrNotFound", err)
	}

	// Also verify DeleteBucket on an uncommitted-only bucket (empty muts at commit) accounts dead bytes.
	deadBefore = s.live.Load().generation.deadValueBytes.Load()
	if err = s.Update(func(tx *Tx) error {
		if err = tx.Bucket("ephemeral").Write([]byte("k"), func(w io.Writer) error {
			_, wErr := w.Write(ext4)
			return wErr
		}); err != nil {
			return err
		}

		return tx.DeleteBucket("ephemeral")
	}); err != nil {
		t.Fatalf("ephemeral Update failed: %v", err)
	}

	var wantEphemeralDead = uint64(valuelog.HeaderSize + len(frameBucketKey(encodeBucketPrefix(nil, "ephemeral"), []byte("k"))) + len(ext4))
	if gotDelta := s.live.Load().generation.deadValueBytes.Load() - deadBefore; gotDelta != wantEphemeralDead {
		t.Fatalf("ephemeral deadValueBytes delta = %d, want %d", gotDelta, wantEphemeralDead)
	}
}

func Test_Tx_Write_RollbackErrorAndPanic(t *testing.T) {
	var (
		dir      = t.TempDir()
		s        *Store
		err      error
		wantErr  = errors.New("abort stream")
		existKey = []byte("existing")
		existVal = []byte("original")
	)

	if s, err = NewStoreWithOptions(dir, Options{
		VerifyValueChecksum: true,
		DisableAutoCompact:  true,
	}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	if err = s.Put(existKey, existVal); err != nil {
		t.Fatal(err)
	}

	var valueLogFileSize = func() int64 {
		t.Helper()
		var (
			logPath = filepath.Join(s.live.Load().generation.dir, valueFile)
			info    os.FileInfo
			statErr error
		)

		if info, statErr = os.Stat(logPath); statErr != nil {
			t.Fatal(statErr)
		}

		return info.Size()
	}

	// 1. fn returns error mid-stream (inline and external): stream aborted and truncated.
	for _, size := range []int{32, 4096} {
		t.Run(fmt.Sprintf("fn_error_%dB", size), func(t *testing.T) {
			var (
				beforeStats = s.Stats().ValueLogBytes
				beforeFile  = valueLogFileSize()
			)

			if err = s.Update(func(tx *Tx) error {
				return tx.Write(existKey, func(w io.Writer) error {
					if _, wErr := w.Write(bytes.Repeat([]byte{'x'}, size)); wErr != nil {
						return wErr
					}

					return wantErr
				})
			}); !errors.Is(err, wantErr) {
				t.Fatalf("Update error = %v, want %v", err, wantErr)
			}

			if got := s.Stats().ValueLogBytes; got != beforeStats {
				t.Fatalf("ValueLogBytes changed: got %d, want %d", got, beforeStats)
			}

			if got := valueLogFileSize(); got != beforeFile {
				t.Fatalf("values.log file not truncated: got %d, want %d", got, beforeFile)
			}

			var gotVal []byte
			if gotVal, err = s.Get(existKey); err != nil || !bytes.Equal(gotVal, existVal) {
				t.Fatalf("existing key altered: got %q, err %v", gotVal, err)
			}
		})
	}

	// 2. fn panics mid-stream (inline and external): panic propagates, stream aborted, tx rolled back.
	for _, size := range []int{24, 8192} {
		t.Run(fmt.Sprintf("fn_panic_%dB", size), func(t *testing.T) {
			var (
				beforeStats = s.Stats().ValueLogBytes
				beforeFile  = valueLogFileSize()
				recovered   any
			)

			func() {
				defer func() {
					recovered = recover()
				}()

				_ = s.Update(func(tx *Tx) error {
					return tx.Write(existKey, func(w io.Writer) error {
						if _, wErr := w.Write(bytes.Repeat([]byte{'p'}, size)); wErr != nil {
							return wErr
						}

						panic("stream boom")
					})
				})
			}()

			if recovered != "stream boom" {
				t.Fatalf("panic value = %v, want %q", recovered, "stream boom")
			}

			if got := s.Stats().ValueLogBytes; got != beforeStats {
				t.Fatalf("ValueLogBytes changed after panic: got %d, want %d", got, beforeStats)
			}

			if got := valueLogFileSize(); got != beforeFile {
				t.Fatalf("values.log file not truncated after panic: got %d, want %d", got, beforeFile)
			}
		})
	}

	// 3. Tx.Write succeeds, then Update callback returns an error: uncommitted key not visible, deadValueBytes incremented.
	t.Run("tx_rollback_after_write", func(t *testing.T) {
		var (
			payload    = makePattern(4096, 0xaa)
			deadBefore = s.live.Load().generation.deadValueBytes.Load()
			txErr      = errors.New("rollback tx")
		)

		if err = s.Update(func(tx *Tx) error {
			if err = tx.Write([]byte("rolled-back"), func(w io.Writer) error {
				_, wErr := w.Write(payload)
				return wErr
			}); err != nil {
				return err
			}

			return txErr
		}); !errors.Is(err, txErr) {
			t.Fatalf("Update error = %v, want %v", err, txErr)
		}

		if _, err = s.Get([]byte("rolled-back")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(rolled-back) = %v, want ErrNotFound", err)
		}

		var wantDead = uint64(valuelog.HeaderSize + len(frameBucketKey(rootBucketPrefix, []byte("rolled-back"))) + len(payload))
		if gotDelta := s.live.Load().generation.deadValueBytes.Load() - deadBefore; gotDelta != wantDead {
			t.Fatalf("deadValueBytes delta = %d, want %d", gotDelta, wantDead)
		}
	})
}

func Test_Tx_Write_GuardsAndEscapedWriter(t *testing.T) {
	var (
		s   = openTestStore(t, t.TempDir())
		err error
	)

	// Read-only View returns ErrTxNotWritable.
	if err = s.View(func(tx *Tx) error {
		if err = tx.Write([]byte("k"), func(w io.Writer) error { return nil }); !errors.Is(err, ErrTxNotWritable) {
			return fmt.Errorf("View tx.Write = %v, want ErrTxNotWritable", err)
		}

		if err = tx.Bucket("b").Write([]byte("k"), func(w io.Writer) error { return nil }); !errors.Is(err, ErrTxNotWritable) {
			return fmt.Errorf("View TxBucket.Write = %v, want ErrTxNotWritable", err)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Nil receivers return ErrTxClosed.
	var (
		nilTx     *Tx
		nilBucket *TxBucket
	)

	if err = nilTx.Write([]byte("k"), func(w io.Writer) error { return nil }); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil Tx.Write = %v, want ErrTxClosed", err)
	}

	if err = nilBucket.Write([]byte("k"), func(w io.Writer) error { return nil }); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("nil TxBucket.Write = %v, want ErrTxClosed", err)
	}

	// Oversized key, nil fn no-op, escaped io.Writer, and closed Tx after Update returns.
	var (
		escapedTx     *Tx
		escapedBucket *TxBucket
		escapedWriter io.Writer
	)

	if err = s.Update(func(tx *Tx) error {
		escapedTx = tx
		escapedBucket = tx.Bucket("b")

		var tooBig = bytes.Repeat([]byte{'k'}, tree.MaxKeySize)
		if err = tx.Write(tooBig, func(w io.Writer) error { return nil }); !errors.Is(err, ErrKeyTooLarge) {
			return fmt.Errorf("tx.Write oversized = %v, want ErrKeyTooLarge", err)
		}

		if err = escapedBucket.Write(tooBig, func(w io.Writer) error { return nil }); !errors.Is(err, ErrKeyTooLarge) {
			return fmt.Errorf("TxBucket.Write oversized = %v, want ErrKeyTooLarge", err)
		}

		// fn == nil is a no-op.
		if err = tx.Write([]byte("nil-fn"), nil); err != nil {
			return fmt.Errorf("tx.Write(nil) = %v, want nil", err)
		}

		if err = escapedBucket.Write([]byte("nil-fn"), nil); err != nil {
			return fmt.Errorf("TxBucket.Write(nil) = %v, want nil", err)
		}

		// Capture writer to verify it is invalidated on return.
		if err = tx.Write([]byte("escaped"), func(w io.Writer) error {
			escapedWriter = w
			_, wErr := w.Write([]byte("ok"))
			return wErr
		}); err != nil {
			return err
		}

		if _, wErr := escapedWriter.Write([]byte("late")); !errors.Is(wErr, ErrClosed) {
			return fmt.Errorf("escaped writer Write = %v, want ErrClosed", wErr)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err = s.Get([]byte("nil-fn")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nil-fn created key: %v", err)
	}

	if _, err = s.Bucket("b").Get([]byte("nil-fn")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bucket nil-fn created key: %v", err)
	}

	// Closed Tx / TxBucket after Update returns ErrTxClosed.
	if err = escapedTx.Write([]byte("after"), func(w io.Writer) error { return nil }); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("closed Tx.Write = %v, want ErrTxClosed", err)
	}

	if err = escapedBucket.Write([]byte("after"), func(w io.Writer) error { return nil }); !errors.Is(err, ErrTxClosed) {
		t.Fatalf("closed TxBucket.Write = %v, want ErrTxClosed", err)
	}
}

func Test_Tx_Write_ConcurrentCompactGenerationSwap(t *testing.T) {
	var (
		dir     = t.TempDir()
		s       *Store
		err     error
		seedVal = makePattern(8<<10, 0x10)
		preVal  = makePattern(64<<10, 0x20)
		postVal = makePattern(96<<10, 0x30)
		inlineV = []byte("inline-during-compact")
	)

	if s, err = NewStoreWithOptions(dir, Options{
		VerifyValueChecksum: true,
		DisableAutoCompact:  true,
	}); err != nil {
		t.Fatal(err)
	}

	if err = s.Put([]byte("seed"), seedVal); err != nil {
		t.Fatal(err)
	}

	// Start Update, write an external value to genA, run Compact() to completion
	// (swapping s.live to genB), verify RYOW still works, write another external
	// value to genA, and commit onto genB.
	if err = s.Update(func(tx *Tx) error {
		var genA = tx.view.generation

		if err = tx.Write([]byte("pre-compact"), func(w io.Writer) error {
			_, wErr := w.Write(preVal)
			return wErr
		}); err != nil {
			return err
		}

		if err = tx.Write([]byte("inline-key"), func(w io.Writer) error {
			_, wErr := w.Write(inlineV)
			return wErr
		}); err != nil {
			return err
		}

		// Run Compact() to completion while tx is open.
		var compactDone = make(chan error, 1)
		go func() {
			compactDone <- s.Compact()
		}()

		if err = <-compactDone; err != nil {
			return fmt.Errorf("concurrent Compact: %w", err)
		}

		if s.live.Load().generation == genA {
			return errors.New("expected Compact to swap to a new generation")
		}

		// Read-your-own-writes inside tx must still work after genA retired.
		var got []byte
		if got, err = tx.Get([]byte("pre-compact")); err != nil || !bytes.Equal(got, preVal) {
			return fmt.Errorf("RYOW pre-compact after swap: len=%d err=%v", len(got), err)
		}

		// Stream another external value after generation swap.
		if err = tx.Bucket("media").Write([]byte("post-compact"), func(w io.Writer) error {
			_, wErr := w.Write(postVal)
			return wErr
		}); err != nil {
			return err
		}

		return nil
	}); err != nil {
		t.Fatalf("Update across Compact failed: %v", err)
	}

	// Verify all keys on the new live generation with checksum verification.
	var verifyAll = func(st *Store) {
		t.Helper()
		var check = func(key, want []byte, b *Bucket) {
			t.Helper()
			var got []byte
			switch b {
			case nil:
				got, err = st.Get(key)
			default:
				got, err = b.Get(key)
			}

			if err != nil {
				t.Fatalf("Get(%q): %v", key, err)
			}

			if !bytes.Equal(got, want) {
				t.Fatalf("Get(%q) mismatch: len %d vs %d", key, len(got), len(want))
			}
		}

		check([]byte("seed"), seedVal, nil)
		check([]byte("pre-compact"), preVal, nil)
		check([]byte("inline-key"), inlineV, nil)
		check([]byte("post-compact"), postVal, st.Bucket("media"))
	}

	verifyAll(s)

	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	verifyAll(s)
}

func Test_Tx_Write_ConcurrentStressWithCompact(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStoreWithOptions(dir, Options{
		VerifyValueChecksum: true,
		SyncMode:            SyncNone,
		DisableAutoCompact:  true,
	}); err != nil {
		t.Fatal(err)
	}

	const (
		writers    = 4
		iterations = 15
	)

	var (
		wg      sync.WaitGroup
		stopCh  = make(chan struct{})
		errCh   = make(chan error, writers+4)
		wantSum = make(map[string][32]byte)
		sumMu   sync.Mutex
	)

	// Background compactor.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
				if cErr := s.Compact(); cErr != nil && !errors.Is(cErr, ErrClosed) {
					errCh <- fmt.Errorf("Compact: %w", cErr)
					return
				}
			}
		}
	}()

	// Background reader.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
				if vErr := s.View(func(tx *Tx) error {
					return tx.ForEach(func(_, _ []byte) error { return nil })
				}); vErr != nil && !errors.Is(vErr, ErrClosed) {
					errCh <- fmt.Errorf("View: %w", vErr)
					return
				}
			}
		}
	}()

	var writerWG sync.WaitGroup
	for wID := range writers {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			for i := range iterations {
				var (
					key     = fmt.Sprintf("w%d-k%d", id, i)
					size    = 32
					payload []byte
				)

				if (id+i)%2 == 0 {
					size = 4096 + (i * 512)
				}

				payload = makePattern(size, byte(id*31+i))
				if uErr := s.Update(func(tx *Tx) error {
					if wErr := tx.Bucket("stress").Write([]byte(key), func(w io.Writer) error {
						_, writeErr := w.Write(payload)
						return writeErr
					}); wErr != nil {
						return wErr
					}

					var (
						got    []byte
						getErr error
					)

					if got, getErr = tx.Bucket("stress").Get([]byte(key)); getErr != nil {
						return getErr
					}

					if !bytes.Equal(got, payload) {
						return fmt.Errorf("RYOW mismatch for %s", key)
					}

					return nil
				}); uErr != nil {
					errCh <- fmt.Errorf("Update(%s): %w", key, uErr)
					return
				}

				sumMu.Lock()
				wantSum[key] = sha256.Sum256(payload)
				sumMu.Unlock()
			}
		}(wID)
	}

	writerWG.Wait()
	close(stopCh)
	wg.Wait()
	close(errCh)

	for runErr := range errCh {
		t.Fatal(runErr)
	}

	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()

	for key, want := range wantSum {
		var got []byte
		if got, err = s.Bucket("stress").Get([]byte(key)); err != nil {
			t.Fatalf("reopened Get(%s): %v", key, err)
		}

		if sha256.Sum256(got) != want {
			t.Fatalf("reopened SHA-256 mismatch for %s", key)
		}
	}
}

func Test_mutationRefBytes(t *testing.T) {
	type testcase struct {
		name string
		muts []tree.Mutation
		want uint64
	}

	var tests = []testcase{
		{
			name: "empty",
			muts: nil,
			want: 0,
		},
		{
			name: "removes ignored even with HasRef",
			muts: []tree.Mutation{
				{Key: []byte("k1"), Remove: true},
				{Key: []byte("k2"), Remove: true, HasRef: true, Ref: valuelog.Ref{Offset: 16, Length: 512}},
			},
			want: 0,
		},
		{
			name: "inline only",
			muts: []tree.Mutation{
				{Key: []byte("k1"), Value: []byte("small")},
				{Key: []byte("k2"), Value: []byte("inline")},
			},
			want: 0,
		},
		{
			name: "mixed inline remove and external refs",
			muts: []tree.Mutation{
				{Key: []byte("inline"), Value: []byte("v")},
				{Key: []byte("del"), Remove: true, HasRef: true, Ref: valuelog.Ref{Offset: 8, Length: 99}},
				{Key: []byte("ext1"), HasRef: true, Ref: valuelog.Ref{Offset: 64, Length: 200}},
				{Key: []byte("ext22"), HasRef: true, Ref: valuelog.Ref{Offset: 300, Length: 1024}},
			},
			want: uint64(valuelog.HeaderSize+len("ext1")+200) + uint64(valuelog.HeaderSize+len("ext22")+1024),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mutationRefBytes(tt.muts); got != tt.want {
				t.Errorf("mutationRefBytes() = %d, want %d", got, tt.want)
			}
		})
	}
}

func corruptValueLogRef(t *testing.T, genDir string, keyLen int, ref valuelog.Ref) {
	t.Helper()
	var (
		path = filepath.Join(genDir, valueFile)
		f    *os.File
		buf  [1]byte
		pos  = int64(ref.Offset) + valuelog.HeaderSize + int64(keyLen)
		err  error
	)

	if f, err = os.OpenFile(path, os.O_RDWR, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	if _, err = f.ReadAt(buf[:], pos); err != nil {
		t.Fatal(err)
	}

	buf[0] ^= 0xff
	if _, err = f.WriteAt(buf[:], pos); err != nil {
		t.Fatal(err)
	}
}

func Test_Store_commitTxBarrier_ClosedStore(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStoreWithOptions(dir, Options{DisableAutoCompact: true}); err != nil {
		t.Fatal(err)
	}

	var srcGen = s.live.Load().generation
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	var muts = []tree.Mutation{
		{Key: frameBucketKey(rootBucketPrefix, []byte("k")), HasRef: true, Ref: valuelog.Ref{Length: 128}},
	}

	if err = s.commitTxBarrier(srcGen, muts); !errors.Is(err, ErrClosed) {
		t.Fatalf("commitTxBarrier on closed store = %v, want ErrClosed", err)
	}
}

func Test_Store_commitTxBarrier_CopyFailure(t *testing.T) {
	var (
		dir     = t.TempDir()
		s       *Store
		err     error
		payload = makePattern(4096, 0x71)
	)

	if s, err = NewStoreWithOptions(dir, Options{
		VerifyValueChecksum: true,
		DisableAutoCompact:  true,
	}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	err = s.Update(func(tx *Tx) error {
		var (
			genA   = tx.view.generation
			rawKey = frameBucketKey(rootBucketPrefix, []byte("corrupt-copy"))
		)

		if err = tx.Write([]byte("corrupt-copy"), func(w io.Writer) error {
			_, wErr := w.Write(payload)
			return wErr
		}); err != nil {
			return err
		}

		var entry = tx.pending[string(rawKey)]
		corruptValueLogRef(t, genA.dir, len(rawKey), entry.ref)

		var compactDone = make(chan error, 1)
		go func() {
			compactDone <- s.Compact()
		}()

		if err = <-compactDone; err != nil {
			return err
		}

		return nil
	})
	if err == nil {
		t.Fatal("expected Update to fail when copyCompactionStreamRefs reads corrupted source log")
	}

	if _, getErr := s.Get([]byte("corrupt-copy")); !errors.Is(getErr, ErrNotFound) {
		t.Fatalf("Get(corrupt-copy) = %v, want ErrNotFound", getErr)
	}
}

func Test_Store_commitTxBarrier_CommitFailureAfterCopyAccountsDeadBytes(t *testing.T) {
	var (
		dir     = t.TempDir()
		s       *Store
		err     error
		payload = makePattern(4096, 0x82)
		genB    *generation
		deadPre uint64
	)

	if s, err = NewStoreWithOptions(dir, Options{
		VerifyValueChecksum: true,
		DisableAutoCompact:  true,
	}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if genB != nil {
			genB.index.SetFaultHooks(nil, nil, nil)
		}

		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	err = s.Update(func(tx *Tx) error {
		if err = tx.Write([]byte("copied-then-fail"), func(w io.Writer) error {
			_, wErr := w.Write(payload)
			return wErr
		}); err != nil {
			return err
		}

		var compactDone = make(chan error, 1)
		go func() {
			compactDone <- s.Compact()
		}()

		if err = <-compactDone; err != nil {
			return err
		}

		genB = s.live.Load().generation
		deadPre = genB.deadValueBytes.Load()
		genB.index.SetFaultHooks(nil, nil, func(_ uint64, _ []byte, _ func([]byte) (int, error)) error {
			return syscall.EIO
		})
		return nil
	})
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("Update error = %v, want EIO", err)
	}

	var wantDead = uint64(valuelog.HeaderSize + len(frameBucketKey(rootBucketPrefix, []byte("copied-then-fail"))) + len(payload))
	if gotDelta := genB.deadValueBytes.Load() - deadPre; gotDelta != wantDead {
		t.Fatalf("genB deadValueBytes delta = %d, want %d", gotDelta, wantDead)
	}
}

func Test_Cursor_setOverlayEntry_And_ValueRefErrors(t *testing.T) {
	var (
		dir     = t.TempDir()
		s       *Store
		err     error
		payload = makePattern(4096, 0x93)
		cbErr   = errors.New("callback failed")
	)

	if s, err = NewStoreWithOptions(dir, Options{
		VerifyValueChecksum: true,
		DisableAutoCompact:  true,
	}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	if err = s.Update(func(tx *Tx) error {
		if err = tx.Write([]byte("ext-cb"), func(w io.Writer) error {
			_, wErr := w.Write(payload)
			return wErr
		}); err != nil {
			return err
		}

		// Callback error propagation through readValueRef and viewValueRef.
		if readErr := tx.Read([]byte("ext-cb"), func(_ io.ReadSeeker) error {
			return cbErr
		}); !errors.Is(readErr, cbErr) {
			return fmt.Errorf("tx.Read callback err = %v, want %v", readErr, cbErr)
		}

		var cbRawKey = frameBucketKey(rootBucketPrefix, []byte("ext-cb"))
		var cbEntry = tx.pending[string(cbRawKey)]
		if viewErr := tx.store.viewValueRef(tx.view.generation.values, cbRawKey, cbEntry.ref, func(_ []byte) error {
			return cbErr
		}); !errors.Is(viewErr, cbErr) {
			return fmt.Errorf("viewValueRef callback err = %v, want %v", viewErr, cbErr)
		}

		// Write a fresh external key and corrupt it on disk before any read caches it.
		if err = tx.Write([]byte("ext-corrupt"), func(w io.Writer) error {
			_, wErr := w.Write(payload)
			return wErr
		}); err != nil {
			return err
		}

		var corruptRawKey = frameBucketKey(rootBucketPrefix, []byte("ext-corrupt"))
		var corruptEntry = tx.pending[string(corruptRawKey)]
		corruptValueLogRef(t, tx.view.generation.dir, len(corruptRawKey), corruptEntry.ref)

		// Cursor.setOverlayEntry must fail and record the error.
		var c *Cursor
		if c, err = tx.Scan([]byte("ext-corrupt"), nil); err != nil {
			return err
		}
		defer func() { _ = c.Close() }()

		if k, v := c.Next(); k != nil || v != nil {
			return fmt.Errorf("corrupted cursor Next() = (%q, %dB), want (nil, nil)", k, len(v))
		}

		if c.Err() == nil {
			return errors.New("expected non-nil cursor error on corrupted external overlay entry")
		}

		// viewValueRef and readValueRef must fail on corrupted external record.
		var blob txStreamBlob
		if viewErr := tx.GetValue([]byte("ext-corrupt"), &blob); viewErr == nil {
			return errors.New("expected error from tx.GetValue on corrupted external value")
		}

		if readErr := tx.Read([]byte("ext-corrupt"), func(_ io.ReadSeeker) error { return nil }); readErr == nil {
			return errors.New("expected error from tx.Read on corrupted external value")
		}

		return errors.New("rollback corrupted tx")
	}); err == nil || err.Error() != "rollback corrupted tx" {
		t.Fatalf("unexpected Update result: %v", err)
	}
}

func Test_Tx_writeStreamPrefixed_ErrorPaths(t *testing.T) {
	t.Run("closing_store", func(t *testing.T) {
		var (
			s   = openTestStore(t, t.TempDir())
			err error
		)

		if err = s.Update(func(tx *Tx) error {
			s.closing.Store(true)
			defer s.closing.Store(false)

			if wErr := tx.Write([]byte("k"), func(w io.Writer) error { return nil }); !errors.Is(wErr, ErrClosed) {
				return fmt.Errorf("tx.Write while closing = %v, want ErrClosed", wErr)
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("index_write_error", func(t *testing.T) {
		var (
			dir = t.TempDir()
			s   *Store
			err error
		)

		if s, err = NewStoreWithOptions(dir, Options{DisableAutoCompact: true}); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if closeErr := s.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		})

		var g = s.live.Load().generation
		g.index.SetFaultHooks(nil, nil, func(_ uint64, _ []byte, _ func([]byte) (int, error)) error {
			return syscall.EIO
		})
		_ = s.Put([]byte("trip"), []byte("v"))
		g.index.SetFaultHooks(nil, nil, nil)

		if err = s.Update(func(tx *Tx) error {
			if wErr := tx.Write([]byte("k"), func(w io.Writer) error { return nil }); !errors.Is(wErr, syscall.EIO) {
				return fmt.Errorf("tx.Write with latched index WriteError = %v, want EIO", wErr)
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("finish_error_after_ignored_write_error", func(t *testing.T) {
		var (
			dir     = t.TempDir()
			s       *Store
			err     error
			payload = makePattern(256, 0xa4)
		)

		if s, err = NewStoreWithOptions(dir, Options{DisableAutoCompact: true}); err != nil {
			t.Fatal(err)
		}

		defer func() { _ = s.Close() }()

		if err = s.Update(func(tx *Tx) error {
			if closeErr := tx.view.generation.values.Close(); closeErr != nil {
				return closeErr
			}

			// Ignore the write error inside fn so sw.finish() surfaces w.err.
			if wErr := tx.Write([]byte("k"), func(w io.Writer) error {
				_, _ = w.Write(payload)
				return nil
			}); wErr == nil {
				return errors.New("expected error from sw.finish() after ignored write error")
			}

			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
