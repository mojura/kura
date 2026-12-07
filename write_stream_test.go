package kura

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_Write_InlineAndBoundary(t *testing.T) {
	type testcase struct {
		name     string
		key      []byte
		chunks   [][]byte
		wantLog  bool
		expected []byte
	}

	var (
		val64 = makePattern(valuelog.InlineLimit, 0x11)
		val65 = makePattern(valuelog.InlineLimit+1, 0x22)
	)

	var tests = []testcase{
		{
			name:     "empty_zero_writes",
			key:      []byte("k-empty"),
			chunks:   nil,
			wantLog:  false,
			expected: []byte{},
		},
		{
			name:     "small_inline_multi_chunk",
			key:      []byte("k-small"),
			chunks:   [][]byte{[]byte("hello "), []byte("world")},
			wantLog:  false,
			expected: []byte("hello world"),
		},
		{
			name:     "exact_inline_limit_64",
			key:      []byte("k-64"),
			chunks:   [][]byte{val64[:30], val64[30:]},
			wantLog:  false,
			expected: val64,
		},
		{
			name:     "exact_external_threshold_65",
			key:      []byte("k-65"),
			chunks:   [][]byte{val65[:40], val65[40:]},
			wantLog:  true,
			expected: val65,
		},
	}

	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sizeBefore = s.Stats().ValueLogBytes
			if err = s.Write(tt.key, func(w io.Writer) error {
				for _, chunk := range tt.chunks {
					if _, writeErr := w.Write(chunk); writeErr != nil {
						return writeErr
					}
				}

				return nil
			}); err != nil {
				t.Fatalf("Write(%s) error: %v", tt.name, err)
			}

			var sizeAfter = s.Stats().ValueLogBytes
			switch tt.wantLog {
			case false:
				if sizeAfter != sizeBefore {
					t.Fatalf("inline Write modified values.log: before=%d after=%d", sizeBefore, sizeAfter)
				}
			default:
				if sizeAfter <= sizeBefore {
					t.Fatalf("external Write did not advance values.log: before=%d after=%d", sizeBefore, sizeAfter)
				}
			}

			got, getErr := s.Get(tt.key)
			if getErr != nil {
				t.Fatalf("Get(%s) error: %v", tt.name, getErr)
			}
			if !bytes.Equal(got, tt.expected) {
				t.Fatalf("Get(%s) len=%d, want %d", tt.name, len(got), len(tt.expected))
			}

			if readErr := s.Read(tt.key, func(r io.ReadSeeker) error {
				var streamed []byte
				if streamed, err = io.ReadAll(r); err != nil {
					return err
				}
				if !bytes.Equal(streamed, tt.expected) {
					return fmt.Errorf("Read mismatch: got %d bytes, want %d", len(streamed), len(tt.expected))
				}
				return nil
			}); readErr != nil {
				t.Fatalf("Read(%s) error: %v", tt.name, readErr)
			}
		})
	}
}

func Test_Store_Write_LargeMultiSegment(t *testing.T) {
	const (
		totalBytes = 9 << 20 // spans multiple 4 MiB mmap segments
		chunkSize  = 64 << 10
	)

	var (
		dir = t.TempDir()
		key = []byte("large-blob")
		s   *Store
		err error
	)

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var (
		writeHash = sha256.New()
		chunk     = make([]byte, chunkSize)
	)

	if err = s.Write(key, func(w io.Writer) error {
		var rem = totalBytes
		var seq byte
		for rem > 0 {
			var n = min(rem, len(chunk))
			for i := range n {
				chunk[i] = byte(i) ^ seq
			}

			seq++
			writeHash.Write(chunk[:n])
			if _, writeErr := w.Write(chunk[:n]); writeErr != nil {
				return writeErr
			}
			rem -= n
		}

		return nil
	}); err != nil {
		t.Fatalf("Write large blob error: %v", err)
	}

	var wantSum = writeHash.Sum(nil)

	// Verify via streaming Read + hash comparison.
	if err = s.Read(key, func(r io.ReadSeeker) error {
		var readHash = sha256.New()
		var copied int64
		if copied, err = io.Copy(readHash, r); err != nil {
			return err
		}
		if copied != totalBytes {
			return fmt.Errorf("copied %d bytes, want %d", copied, totalBytes)
		}
		if !bytes.Equal(readHash.Sum(nil), wantSum) {
			return errors.New("streaming Read SHA-256 mismatch")
		}
		return nil
	}); err != nil {
		t.Fatalf("Read large blob error: %v", err)
	}

	// Verify via Get with checksum verification enabled.
	var got []byte
	if got, err = s.Get(key); err != nil {
		t.Fatalf("Get large blob error: %v", err)
	}
	if len(got) != totalBytes {
		t.Fatalf("Get len = %d, want %d", len(got), totalBytes)
	}
	var gotSum = sha256.Sum256(got)
	if !bytes.Equal(gotSum[:], wantSum) {
		t.Fatal("Get SHA-256 mismatch")
	}
}

func Test_Bucket_Write_IsolationAndNested(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var (
		b1     = s.Bucket("media")
		b2     = s.Bucket("docs")
		nested = b1.Bucket("video", "2026")
		key    = []byte("item")
		val1   = makePattern(1024, 0x31)
		val2   = makePattern(32, 0x42)
		val3   = makePattern(128<<10, 0x53)
	)

	if err = b1.Write(key, func(w io.Writer) error {
		_, writeErr := w.Write(val1)
		return writeErr
	}); err != nil {
		t.Fatal(err)
	}
	if err = b2.Write(key, func(w io.Writer) error {
		_, writeErr := w.Write(val2)
		return writeErr
	}); err != nil {
		t.Fatal(err)
	}
	if err = nested.Write(key, func(w io.Writer) error {
		_, writeErr := w.Write(val3)
		return writeErr
	}); err != nil {
		t.Fatal(err)
	}

	// Root store must not see bucketed keys.
	if _, err = s.Get(key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("root Get(item) = %v, want ErrNotFound", err)
	}

	assertBucketRead := func(name string, b *Bucket, want []byte) {
		t.Helper()
		if readErr := b.Read(key, func(r io.ReadSeeker) error {
			got, allErr := io.ReadAll(r)
			if allErr != nil {
				return allErr
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("%s mismatch: len %d vs %d", name, len(got), len(want))
			}
			return nil
		}); readErr != nil {
			t.Fatalf("%s Read error: %v", name, readErr)
		}
	}

	assertBucketRead("b1", b1, val1)
	assertBucketRead("b2", b2, val2)
	assertBucketRead("nested", nested, val3)

	// Nil bucket returns ErrClosed.
	var nilBucket *Bucket
	if err = nilBucket.Write(key, func(w io.Writer) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Bucket.Write = %v, want ErrClosed", err)
	}
}

func Test_Store_Write_OverwriteTransitions(t *testing.T) {
	var (
		s         = openTestStore(t, t.TempDir())
		key       = []byte("transition-key")
		inlineVal = []byte("short-inline")
		blobVal   = makePattern(8<<10, 0x7a)
		inline2   = []byte("back-to-inline")
	)

	if err := s.Put(key, inlineVal); err != nil {
		t.Fatal(err)
	}

	// Overwrite inline with streamed blob.
	if err := s.Write(key, func(w io.Writer) error {
		_, err := w.Write(blobVal)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	got, err := s.Get(key)
	if err != nil || !bytes.Equal(got, blobVal) {
		t.Fatalf("after inline->blob: len=%d err=%v", len(got), err)
	}

	// Overwrite streamed blob with inline via Write.
	if err = s.Write(key, func(w io.Writer) error {
		_, err := w.Write(inline2)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	got, err = s.Get(key)
	if err != nil || !bytes.Equal(got, inline2) {
		t.Fatalf("after blob->inline: got=%q err=%v", got, err)
	}
}

func Test_Store_Write_ErrorAndPanicRollback(t *testing.T) {
	var (
		dir      = t.TempDir()
		s        *Store
		err      error
		wantErr  = errors.New("stream aborted")
		existKey = []byte("existing")
		existVal = []byte("original-value")
	)

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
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

	var valueLogSize = func() int64 {
		t.Helper()
		var logPath = filepath.Join(s.live.Load().generation.dir, valueFile)
		info, statErr := os.Stat(logPath)
		if statErr != nil {
			t.Fatal(statErr)
		}
		return info.Size()
	}

	// Error mid-stream (< 64 B and > 64 B).
	for _, size := range []int{32, 4096} {
		t.Run(fmt.Sprintf("error_%dB", size), func(t *testing.T) {
			var (
				beforeStats = s.Stats().ValueLogBytes
				beforeFile  = valueLogSize()
			)

			if err = s.Write(existKey, func(w io.Writer) error {
				if _, wErr := w.Write(bytes.Repeat([]byte{'e'}, size)); wErr != nil {
					return wErr
				}
				return wantErr
			}); !errors.Is(err, wantErr) {
				t.Fatalf("Write error = %v, want %v", err, wantErr)
			}

			if got := s.Stats().ValueLogBytes; got != beforeStats {
				t.Fatalf("ValueLogBytes changed: got %d, want %d", got, beforeStats)
			}
			if got := valueLogSize(); got != beforeFile {
				t.Fatalf("values.log file size not truncated: got %d, want %d", got, beforeFile)
			}

			gotVal, getErr := s.Get(existKey)
			if getErr != nil || !bytes.Equal(gotVal, existVal) {
				t.Fatalf("existing key altered: got %q, err %v", gotVal, getErr)
			}
		})
	}

	// Panic mid-stream (< 64 B and > 64 B).
	for _, size := range []int{24, 8192} {
		t.Run(fmt.Sprintf("panic_%dB", size), func(t *testing.T) {
			var (
				beforeStats = s.Stats().ValueLogBytes
				beforeFile  = valueLogSize()
				recovered   any
			)

			func() {
				defer func() {
					recovered = recover()
				}()
				_ = s.Write([]byte("panicked-key"), func(w io.Writer) error {
					if _, wErr := w.Write(bytes.Repeat([]byte{'p'}, size)); wErr != nil {
						return wErr
					}
					panic("boom")
				})
			}()

			if recovered != "boom" {
				t.Fatalf("panic value = %v, want %q", recovered, "boom")
			}
			if got := s.Stats().ValueLogBytes; got != beforeStats {
				t.Fatalf("ValueLogBytes changed after panic: got %d, want %d", got, beforeStats)
			}
			if got := valueLogSize(); got != beforeFile {
				t.Fatalf("values.log file size not truncated after panic: got %d, want %d", got, beforeFile)
			}
			if _, getErr := s.Get([]byte("panicked-key")); !errors.Is(getErr, ErrNotFound) {
				t.Fatalf("panicked key committed: err=%v, want ErrNotFound", getErr)
			}
		})
	}

	// Subsequent Put and Write succeed normally after panics.
	var afterVal = makePattern(1024, 0x99)
	if err = s.Put([]byte("after-put"), []byte("ok")); err != nil {
		t.Fatalf("Put after panic error: %v", err)
	}
	if err = s.Write([]byte("after-write"), func(w io.Writer) error {
		_, wErr := w.Write(afterVal)
		return wErr
	}); err != nil {
		t.Fatalf("Write after panic error: %v", err)
	}
	got, err := s.Get([]byte("after-write"))
	if err != nil || !bytes.Equal(got, afterVal) {
		t.Fatalf("Get(after-write) = (len=%d, %v)", len(got), err)
	}
}

func Test_Store_Write_EscapedWriterAndGuards(t *testing.T) {
	var s = openTestStore(t, t.TempDir())

	// Escaped writer for both inline and streamed writes returns ErrClosed.
	for _, size := range []int{16, 1024} {
		var escaped io.Writer
		if err := s.Write([]byte(fmt.Sprintf("esc-%d", size)), func(w io.Writer) error {
			escaped = w
			_, wErr := w.Write(bytes.Repeat([]byte{'a'}, size))
			return wErr
		}); err != nil {
			t.Fatal(err)
		}

		if n, wErr := escaped.Write([]byte("late")); n != 0 || !errors.Is(wErr, ErrClosed) {
			t.Fatalf("escaped Write (size=%d) = (%d, %v), want (0, ErrClosed)", size, n, wErr)
		}
	}

	// Key too large returns ErrKeyTooLarge.
	var bigKey = make([]byte, tree.MaxKeySize+1)
	if err := s.Write(bigKey, func(w io.Writer) error {
		t.Fatal("callback should not run for oversized key")
		return nil
	}); !errors.Is(err, ErrKeyTooLarge) {
		t.Fatalf("oversized key Write = %v, want ErrKeyTooLarge", err)
	}

	// Nil callback is a no-op on an open store.
	if err := s.Write([]byte("nil-fn"), nil); err != nil {
		t.Fatalf("Write(nil) on open store = %v, want nil", err)
	}

	// Nil store returns ErrClosed.
	var nilStore *Store
	if err := nilStore.Write([]byte("k"), func(w io.Writer) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("nil Store.Write = %v, want ErrClosed", err)
	}

	// Closed store returns ErrClosed.
	var closedStore = openTestStore(t, t.TempDir())
	if err := closedStore.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closedStore.Write([]byte("k"), func(w io.Writer) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Store.Write = %v, want ErrClosed", err)
	}
	if err := closedStore.Write([]byte("k"), nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Store.Write(nil) = %v, want ErrClosed", err)
	}
}

func Test_Store_Write_PersistAcrossReopen(t *testing.T) {
	var (
		dir       = t.TempDir()
		inlineKey = []byte("persist-inline")
		inlineVal = []byte("inline-payload")
		blobKey   = []byte("persist-blob")
		blobVal   = makePattern(256<<10, 0x6b)
		s         *Store
		err       error
	)

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}

	if err = s.Write(inlineKey, func(w io.Writer) error {
		_, wErr := w.Write(inlineVal)
		return wErr
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.Write(blobKey, func(w io.Writer) error {
		for off := 0; off < len(blobVal); off += 4096 {
			var end = min(off+4096, len(blobVal))
			if _, wErr := w.Write(blobVal[off:end]); wErr != nil {
				return wErr
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}

	var reopened *Store
	if reopened, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := reopened.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	gotInline, err := reopened.Get(inlineKey)
	if err != nil || !bytes.Equal(gotInline, inlineVal) {
		t.Fatalf("reopened inline = (%q, %v)", gotInline, err)
	}
	gotBlob, err := reopened.Get(blobKey)
	if err != nil || !bytes.Equal(gotBlob, blobVal) {
		t.Fatalf("reopened blob = (len=%d, %v)", len(gotBlob), err)
	}
}

func Test_Store_Write_ConcurrentCompactAndRead(t *testing.T) {
	var (
		dir = t.TempDir()
		s   *Store
		err error
	)

	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	// Seed initial data.
	var seedVal = makePattern(16<<10, 0x10)
	for i := range 20 {
		if err = s.Put([]byte(fmt.Sprintf("seed-%02d", i)), seedVal); err != nil {
			t.Fatal(err)
		}
	}

	// Deterministic delta-replay test: stream a large blob while Compact is paused
	// between rebuild and finishCompaction so it MUST be replayed through deltaLog.
	var (
		deltaKey = []byte("delta-stream-blob")
		deltaVal = makePattern(512<<10, 0xab)
	)

	s.compactHook = func() error {
		return s.Write(deltaKey, func(w io.Writer) error {
			for off := 0; off < len(deltaVal); off += 32 << 10 {
				var end = min(off+(32<<10), len(deltaVal))
				if _, wErr := w.Write(deltaVal[off:end]); wErr != nil {
					return wErr
				}
			}

			return nil
		})
	}

	if err = s.Compact(); err != nil {
		t.Fatalf("Compact with concurrent streamed delta error: %v", err)
	}
	s.compactHook = nil

	var gotDelta []byte
	if gotDelta, err = s.Get(deltaKey); err != nil || !bytes.Equal(gotDelta, deltaVal) {
		t.Fatalf("delta streamed blob after Compact = (len=%d, %v)", len(gotDelta), err)
	}

	// Concurrent stress test: streaming writers + readers + View + Compact under -race.
	var (
		stop    = make(chan struct{})
		wg      sync.WaitGroup
		written sync.Map
	)

	// Readers hammering Read and View.
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					if err := s.Read(deltaKey, func(rd io.ReadSeeker) error {
						var h = sha256.New()
						if _, copyErr := io.Copy(h, rd); copyErr != nil {
							return copyErr
						}
						var want = sha256.Sum256(deltaVal)
						if !bytes.Equal(h.Sum(nil), want[:]) {
							return errors.New("concurrent Read hash mismatch")
						}
						return nil
					}); err != nil {
						t.Errorf("reader %d Read error: %v", id, err)
						return
					}
					if err := s.View(func(tx *Tx) error {
						val, getErr := tx.Get([]byte("seed-00"))
						if getErr != nil {
							return getErr
						}
						if !bytes.Equal(val, seedVal) {
							return errors.New("concurrent View value mismatch")
						}
						return nil
					}); err != nil {
						t.Errorf("reader %d View error: %v", id, err)
						return
					}
				}
			}
		}(r)
	}

	// Streaming writers racing with Compact.
	for w := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 12 {
				var (
					key = []byte(fmt.Sprintf("stream-%d-%02d", id, i))
					val = makePattern((32<<10)+i*4096, byte(id*31+i))
				)

				if err := s.Write(key, func(dst io.Writer) error {
					for off := 0; off < len(val); off += 8192 {
						var end = min(off+8192, len(val))
						if _, wErr := dst.Write(val[off:end]); wErr != nil {
							return wErr
						}
					}

					return nil
				}); err != nil {
					t.Errorf("writer %d iter %d Write error: %v", id, i, err)
					return
				}
				written.Store(string(key), val)
			}
		}(w)
	}

	for range 3 {
		if err = s.Compact(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("concurrent Compact error: %v", err)
		}
	}

	close(stop)
	wg.Wait()

	// Verify every streamed key survived all compactions intact.
	written.Range(func(k, v any) bool {
		var (
			key  = []byte(k.(string))
			want = v.([]byte)
		)

		got, getErr := s.Get(key)
		if getErr != nil || !bytes.Equal(got, want) {
			t.Errorf("post-compaction Get(%s) = (len=%d, %v), want len=%d", key, len(got), getErr, len(want))
		}
		return true
	})
}

func Test_Store_And_Bucket_Write_RollbackBoundaries(t *testing.T) {
	const (
		segmentSize    = 4 << 20
		fiveMiBPayload = 5 << 20
	)

	type testcase struct {
		name      string
		useBucket bool
		doPanic   bool
		chunks    []int
	}

	var tests = []testcase{
		{name: "store_error_64B", useBucket: false, doPanic: false, chunks: []int{32, 32}},
		{name: "store_panic_64B", useBucket: false, doPanic: true, chunks: []int{32, 32}},
		{name: "store_error_65B", useBucket: false, doPanic: false, chunks: []int{40, 25}},
		{name: "store_panic_65B", useBucket: false, doPanic: true, chunks: []int{40, 25}},
		{name: "store_error_straddle_4MiB", useBucket: false, doPanic: false, chunks: []int{segmentSize - 512, 1536}},
		{name: "store_panic_straddle_4MiB", useBucket: false, doPanic: true, chunks: []int{segmentSize - 512, 1536}},
		{name: "store_error_5MiB", useBucket: false, doPanic: false, chunks: []int{2 << 20, 2 << 20, 1 << 20}},
		{name: "store_panic_5MiB", useBucket: false, doPanic: true, chunks: []int{2 << 20, 2 << 20, 1 << 20}},
		{name: "bucket_error_64B", useBucket: true, doPanic: false, chunks: []int{30, 34}},
		{name: "bucket_panic_64B", useBucket: true, doPanic: true, chunks: []int{30, 34}},
		{name: "bucket_error_65B", useBucket: true, doPanic: false, chunks: []int{64, 1}},
		{name: "bucket_panic_65B", useBucket: true, doPanic: true, chunks: []int{64, 1}},
		{name: "bucket_error_straddle_4MiB", useBucket: true, doPanic: false, chunks: []int{segmentSize - 256, 1280}},
		{name: "bucket_panic_straddle_4MiB", useBucket: true, doPanic: true, chunks: []int{segmentSize - 256, 1280}},
		{name: "bucket_error_5MiB", useBucket: true, doPanic: false, chunks: []int{fiveMiBPayload}},
		{name: "bucket_panic_5MiB", useBucket: true, doPanic: true, chunks: []int{fiveMiBPayload}},
	}

	var wantErr = errors.New("aborted stream write")

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				dir = t.TempDir()
				s   = openTestStoreWithOptions(t, dir, Options{VerifyValueChecksum: true, SyncMode: SyncNone})
				b   = s.Bucket("streams", "nested")
			)

			var (
				baseKey = []byte("existing-base")
				baseVal = makePattern(1024, 0x21)
				newKey  = []byte("aborted-new")
			)

			switch tt.useBucket {
			case true:
				if err := b.Put(baseKey, baseVal); err != nil {
					t.Fatal(err)
				}
			default:
				if err := s.Put(baseKey, baseVal); err != nil {
					t.Fatal(err)
				}
			}

			var valueLogSize = func() int64 {
				t.Helper()
				var logPath = filepath.Join(s.live.Load().generation.dir, valueFile)
				info, err := os.Stat(logPath)
				if err != nil {
					t.Fatal(err)
				}
				return info.Size()
			}

			var (
				beforeStats = s.Stats().ValueLogBytes
				beforeFile  = valueLogSize()
			)

			runTargetWrite := func(key []byte, fn func(w io.Writer) error) error {
				switch tt.useBucket {
				case true:
					return b.Write(key, fn)
				default:
					return s.Write(key, fn)
				}
			}

			// Abort on both an existing key overwrite and a brand-new key.
			for _, targetKey := range [][]byte{baseKey, newKey} {
				var (
					recovered any
					writeErr  error
				)

				func() {
					defer func() {
						recovered = recover()
					}()

					writeErr = runTargetWrite(targetKey, func(w io.Writer) error {
						for _, sz := range tt.chunks {
							if _, err := w.Write(bytes.Repeat([]byte{0x5c}, sz)); err != nil {
								return err
							}
						}

						if tt.doPanic {
							panic("stream callback panic")
						}
						return wantErr
					})
				}()

				switch tt.doPanic {
				case true:
					if recovered != "stream callback panic" {
						t.Fatalf("panic value = %v, want %q", recovered, "stream callback panic")
					}
				default:
					if !errors.Is(writeErr, wantErr) {
						t.Fatalf("Write error = %v, want %v", writeErr, wantErr)
					}
				}

				if got := s.Stats().ValueLogBytes; got != beforeStats {
					t.Fatalf("ValueLogBytes = %d, want %d", got, beforeStats)
				}
				if got := valueLogSize(); got != beforeFile {
					t.Fatalf("values.log size = %d, want %d", got, beforeFile)
				}
			}

			// Verify no dangling HasRef or mutated state.
			var (
				gotBase []byte
				gotErr  error
			)

			switch tt.useBucket {
			case true:
				gotBase, gotErr = b.Get(baseKey)
			default:
				gotBase, gotErr = s.Get(baseKey)
			}

			if gotErr != nil || !bytes.Equal(gotBase, baseVal) {
				t.Fatalf("base key = (len=%d, %v), want len=%d", len(gotBase), gotErr, len(baseVal))
			}

			switch tt.useBucket {
			case true:
				_, gotErr = b.Get(newKey)
			default:
				_, gotErr = s.Get(newKey)
			}

			if !errors.Is(gotErr, ErrNotFound) {
				t.Fatalf("aborted new key Get = %v, want ErrNotFound", gotErr)
			}

			// Subsequent Put, Write, Get, Read, and Compact all succeed cleanly.
			var (
				putKey   = []byte("after-put")
				putVal   = makePattern(256, 0x33)
				writeKey = []byte("after-write")
				writeVal = makePattern(8<<10, 0x44)
			)

			switch tt.useBucket {
			case true:
				if err := b.Put(putKey, putVal); err != nil {
					t.Fatal(err)
				}
				if err := b.Write(writeKey, func(w io.Writer) error {
					_, err := w.Write(writeVal)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				assertBucketValue(t, b, putKey, putVal)
				assertBucketValue(t, b, writeKey, writeVal)
			default:
				if err := s.Put(putKey, putVal); err != nil {
					t.Fatal(err)
				}
				if err := s.Write(writeKey, func(w io.Writer) error {
					_, err := w.Write(writeVal)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				assertStoreValue(t, s, putKey, putVal)
				assertStoreRead(t, s, writeKey, writeVal)
			}

			if err := s.Compact(); err != nil {
				t.Fatalf("Compact after rollback = %v", err)
			}

			switch tt.useBucket {
			case true:
				assertBucketValue(t, b, baseKey, baseVal)
				assertBucketValue(t, b, writeKey, writeVal)
			default:
				assertStoreValue(t, s, baseKey, baseVal)
				assertStoreRead(t, s, writeKey, writeVal)
			}
		})
	}
}

func Test_Store_Write_CompactPhase2_HasRef(t *testing.T) {
	const largeSize = (4 << 20) + (64 << 10)

	var (
		dir = t.TempDir()
		s   = openTestStoreWithOptions(t, dir, Options{VerifyValueChecksum: true, SyncMode: SyncNone})
	)

	var (
		seedKey = []byte("seed-existing")
		seedVal = makePattern(2048, 0x12)
		keepKey = []byte("phase2-keep-large")
		keepVal = makePattern(largeSize, 0x34)
		delKey  = []byte("phase2-write-then-del")
		putKey  = []byte("phase2-write-then-put")
		putVal  = []byte("coalesced-inline-final")
		abortK  = []byte("phase2-aborted-write")
		panicK  = []byte("phase2-panicked-write")
	)

	if err := s.Put(seedKey, seedVal); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(delKey, makePattern(512, 0x05)); err != nil {
		t.Fatal(err)
	}

	writeChunked := func(key, payload []byte) error {
		return s.Write(key, func(w io.Writer) error {
			for off := 0; off < len(payload); off += 128 << 10 {
				var end = min(off+(128<<10), len(payload))
				if _, err := w.Write(payload[off:end]); err != nil {
					return err
				}
			}

			return nil
		})
	}

	var (
		abortErr   = errors.New("phase2 abort")
		largeNoise = makePattern(largeSize, 0x77)
	)

	s.compactHook = func() error {
		// Concurrent > 4 MiB writes during Phase 2:
		// - keepKey survives as a HasRef delta.
		// - delKey is written > 4 MiB then coalesced with Delete.
		// - putKey is written > 4 MiB then coalesced with Put.
		var (
			wg    sync.WaitGroup
			errCh = make(chan error, 4)
		)

		wg.Add(3)
		go func() {
			defer wg.Done()
			if err := writeChunked(keepKey, keepVal); err != nil {
				errCh <- fmt.Errorf("keepKey write: %w", err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := writeChunked(delKey, largeNoise); err != nil {
				errCh <- fmt.Errorf("delKey write: %w", err)
				return
			}
			if err := s.Delete(delKey); err != nil {
				errCh <- fmt.Errorf("delKey delete: %w", err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := writeChunked(putKey, largeNoise); err != nil {
				errCh <- fmt.Errorf("putKey write: %w", err)
				return
			}
			if err := s.Put(putKey, putVal); err != nil {
				errCh <- fmt.Errorf("putKey put: %w", err)
			}
		}()

		// Aborted Store.Write (error and panic) during Phase 2.
		if err := s.Write(abortK, func(w io.Writer) error {
			if _, wErr := w.Write(largeNoise); wErr != nil {
				return wErr
			}
			return abortErr
		}); !errors.Is(err, abortErr) {
			errCh <- fmt.Errorf("abortK Write = %v, want %v", err, abortErr)
		}

		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			_ = s.Write(panicK, func(w io.Writer) error {
				if _, wErr := w.Write(bytes.Repeat([]byte{0x9a}, 128<<10)); wErr != nil {
					return wErr
				}
				panic("phase2 stream panic")
			})
		}()
		if recovered != "phase2 stream panic" {
			errCh <- fmt.Errorf("panicK recovered = %v, want %q", recovered, "phase2 stream panic")
		}

		wg.Wait()
		close(errCh)
		for err := range errCh {
			return err
		}

		return nil
	}

	if err := s.Compact(); err != nil {
		t.Fatalf("Compact with Phase 2 HasRef deltas failed: %v", err)
	}
	s.compactHook = nil

	assertStoreValue(t, s, seedKey, seedVal)
	assertStoreValue(t, s, putKey, putVal)
	assertStoreRead(t, s, keepKey, keepVal)

	for _, absent := range [][]byte{delKey, abortK, panicK} {
		if _, err := s.Get(absent); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(%q) = %v, want ErrNotFound", absent, err)
		}
	}

	// Only seedKey, delKey's Phase-1 512B seed, and keepKey should reside in dst's
	// values.log (delKey's and putKey's Phase-2 >4 MiB writes were coalesced away,
	// and aborted writes left no delta).
	var wantLogSize = uint64(valuelog.HeaderSize+len(rootBucketPrefix)+len(seedKey)+len(seedVal)) +
		uint64(valuelog.HeaderSize+len(rootBucketPrefix)+len(delKey)+512) +
		uint64(valuelog.HeaderSize+len(rootBucketPrefix)+len(keepKey)+len(keepVal))
	if got := s.live.Load().generation.values.Size(); got != wantLogSize {
		t.Fatalf("compacted values.log size = %d, want %d", got, wantLogSize)
	}

	// Verify persistence across Close + Reopen + subsequent Compact.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var reopened = openTestStoreWithOptions(t, dir, Options{VerifyValueChecksum: true})
	assertStoreValue(t, reopened, seedKey, seedVal)
	assertStoreValue(t, reopened, putKey, putVal)
	assertStoreRead(t, reopened, keepKey, keepVal)
	if err := reopened.Compact(); err != nil {
		t.Fatalf("post-reopen Compact failed: %v", err)
	}
}

func assertStoreRead(t *testing.T, s *Store, key, want []byte) {
	t.Helper()
	if err := s.Read(key, func(r io.ReadSeeker) error {
		var got, err = io.ReadAll(r)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("Read(%q) len=%d, want %d", key, len(got), len(want))
		}
		return nil
	}); err != nil {
		t.Fatalf("Read(%q) failed: %v", key, err)
	}
}

func Test_scopedWriter_WriteAndFinishErrors(t *testing.T) {
	t.Run("empty_writes_and_inline_finish", func(t *testing.T) {
		var logPath = filepath.Join(t.TempDir(), valueFile)
		log, err := valuelog.NewLog(logPath, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := log.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		var sw = makeScopedWriter(log, []byte("k"))
		var n int
		if n, err = sw.Write(nil); err != nil || n != 0 {
			t.Fatalf("Write(nil) = (%d, %v), want (0, nil)", n, err)
		}
		if n, err = sw.Write([]byte{}); err != nil || n != 0 {
			t.Fatalf("Write(empty) = (%d, %v), want (0, nil)", n, err)
		}
		if n, err = sw.Write([]byte("abc")); err != nil || n != 3 {
			t.Fatalf("Write(inline) = (%d, %v), want (3, nil)", n, err)
		}

		var mut tree.Mutation
		if mut, err = sw.finish(); err != nil {
			t.Fatalf("finish() = %v, want nil", err)
		}
		if mut.HasRef || !bytes.Equal(mut.Value, []byte("abc")) {
			t.Fatalf("finish() mut = %+v, want inline abc", mut)
		}
	})

	t.Run("begin_stream_error_mapping_and_sticky_err", func(t *testing.T) {
		type testcase struct {
			name     string
			key      []byte
			closeLog bool
			wantErr  error
		}

		var tests = []testcase{
			{
				name:    "invalid_record_maps_to_ErrValueTooLarge",
				key:     make([]byte, math.MaxUint16+1),
				wantErr: ErrValueTooLarge,
			},
			{
				name:     "closed_log_preserves_os_ErrClosed",
				key:      []byte("k"),
				closeLog: true,
				wantErr:  os.ErrClosed,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var logPath = filepath.Join(t.TempDir(), valueFile)
				log, err := valuelog.NewLog(logPath, true)
				if err != nil {
					t.Fatal(err)
				}

				switch tt.closeLog {
				case true:
					if closeErr := log.Close(); closeErr != nil {
						t.Fatal(closeErr)
					}
				default:
					defer func() {
						if closeErr := log.Close(); closeErr != nil {
							t.Error(closeErr)
						}
					}()
				}

				var (
					sw      = makeScopedWriter(log, tt.key)
					payload = bytes.Repeat([]byte{'a'}, valuelog.InlineLimit+1)
				)

				if _, err = sw.Write(payload); !errors.Is(err, tt.wantErr) {
					t.Fatalf("first Write = %v, want %v", err, tt.wantErr)
				}
				if n, stickyErr := sw.Write([]byte("more")); n != 0 || !errors.Is(stickyErr, tt.wantErr) {
					t.Fatalf("sticky Write = (%d, %v), want (0, %v)", n, stickyErr, tt.wantErr)
				}
				if _, finErr := sw.finish(); !errors.Is(finErr, tt.wantErr) {
					t.Fatalf("finish after sticky error = %v, want %v", finErr, tt.wantErr)
				}
			})
		}
	})

	t.Run("active_stream_write_and_commit_errors", func(t *testing.T) {
		var logPath = filepath.Join(t.TempDir(), valueFile)
		log, err := valuelog.NewLog(logPath, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := log.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		// Active stream Write fails after stream is aborted externally -> sticky w.err.
		var sw = makeScopedWriter(log, []byte("stream-write-err"))
		if _, err = sw.Write(bytes.Repeat([]byte{'x'}, valuelog.InlineLimit+1)); err != nil {
			t.Fatal(err)
		}
		if err = sw.stream.Abort(); err != nil {
			t.Fatal(err)
		}
		if _, err = sw.Write([]byte("next")); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Write on aborted stream = %v, want os.ErrClosed", err)
		}
		if _, err = sw.Write([]byte("sticky")); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("sticky Write = %v, want os.ErrClosed", err)
		}
		if _, err = sw.finish(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("finish after sticky Write error = %v, want os.ErrClosed", err)
		}

		// Commit fails with <= InlineLimit bytes on underlying stream -> mapped to ErrValueTooLarge.
		var swShort = makeScopedWriter(log, []byte("stream-short-commit"))
		if swShort.stream, err = log.BeginStream(swShort.key); err != nil {
			t.Fatal(err)
		}
		if _, err = swShort.stream.Write([]byte("short")); err != nil {
			t.Fatal(err)
		}
		if _, err = swShort.finish(); !errors.Is(err, ErrValueTooLarge) {
			t.Fatalf("finish short stream = %v, want ErrValueTooLarge", err)
		}
		if err = swShort.abort(); err != nil {
			t.Fatalf("abort after failed finish = %v", err)
		}
	})

	t.Run("store_write_barrier_and_finish_errors", func(t *testing.T) {
		// Writable error inside barrier.
		var sBlocked = openTestStore(t, t.TempDir())
		var errBlocked = errors.New("blocked writes")
		sBlocked.live.Load().generation.index.BlockWrites(errBlocked)
		if err := sBlocked.Write([]byte("k"), func(w io.Writer) error {
			t.Fatal("callback must not run when store is blocked")
			return nil
		}); !errors.Is(err, errBlocked) {
			t.Fatalf("Store.Write on blocked store = %v, want %v", err, errBlocked)
		}

		// sw.finish() Commit error inside barrier when values log is closed before return.
		var sCommitErr, openErr = NewStore(t.TempDir())
		if openErr != nil {
			t.Fatal(openErr)
		}
		defer func() {
			_ = sCommitErr.Close()
		}()

		var errWrite = sCommitErr.Write([]byte("k"), func(w io.Writer) error {
			if _, wErr := w.Write(bytes.Repeat([]byte{'v'}, valuelog.InlineLimit+1)); wErr != nil {
				return wErr
			}

			return sCommitErr.live.Load().generation.values.Close()
		})
		if !errors.Is(errWrite, os.ErrClosed) {
			t.Fatalf("Store.Write with closed values log on Commit = %v, want os.ErrClosed", errWrite)
		}
	})
}
