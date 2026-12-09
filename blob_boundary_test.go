package kura

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mojura/kura/internal/valuelog"
)

const blobSegmentSize = 4 << 20

func Test_Store_BlobBoundary_Lifecycle(t *testing.T) {
	type testcase struct {
		name          string
		size          int
		overwriteSize int
		seed          uint64
	}

	var tests = []testcase{
		{
			name:          "4MiB_minus_1",
			size:          blobSegmentSize - 1,
			overwriteSize: 4096,
			seed:          0x101,
		},
		{
			name:          "4MiB",
			size:          blobSegmentSize,
			overwriteSize: 64,
			seed:          0x202,
		},
		{
			name:          "4MiB_plus_1",
			size:          blobSegmentSize + 1,
			overwriteSize: blobSegmentSize - 1,
			seed:          0x303,
		},
		{
			name:          "8MiB",
			size:          8 << 20,
			overwriteSize: blobSegmentSize + 1,
			seed:          0x404,
		},
		{
			name:          "16MiB",
			size:          16 << 20,
			overwriteSize: 128 << 10,
			seed:          0x505,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				dir          = t.TempDir()
				opts         = Options{VerifyValueChecksum: true}
				key          = []byte("blob-" + tt.name)
				companionKey = []byte("companion")
				companionVal = makeBlobPattern(512, tt.seed^0x99)
				want         = makeBlobPattern(tt.size, tt.seed)
				wantHash     = sha256.Sum256(want)
				s            *Store
				err          error
			)

			if s, err = NewStoreWithOptions(dir, opts); err != nil {
				t.Fatalf("open store: %v", err)
			}
			defer func() {
				if s != nil {
					if closeErr := s.Close(); closeErr != nil {
						t.Errorf("close store: %v", closeErr)
					}
				}
			}()

			if err = s.Put(key, bytes.Clone(want)); err != nil {
				t.Fatalf("Put(%s): %v", tt.name, err)
			}
			if err = s.Put(companionKey, bytes.Clone(companionVal)); err != nil {
				t.Fatalf("Put(companion): %v", err)
			}

			verifyBlobReads(t, s, key, want, wantHash)
			verifyBlobReads(t, s, companionKey, companionVal, sha256.Sum256(companionVal))

			// Reopen with VerifyValueChecksum: true and re-verify.
			if err = s.Close(); err != nil {
				t.Fatalf("close before reopen: %v", err)
			}
			s = nil
			if s, err = NewStoreWithOptions(dir, opts); err != nil {
				t.Fatalf("reopen store: %v", err)
			}

			verifyBlobReads(t, s, key, want, wantHash)
			verifyBlobReads(t, s, companionKey, companionVal, sha256.Sum256(companionVal))

			// Overwrite the multi-MB blob, compact, and verify space reclamation.
			var (
				replacement     = makeBlobPattern(tt.overwriteSize, tt.seed^0x7f7f)
				replacementHash = sha256.Sum256(replacement)
				beforeSize      uint64
			)

			if err = s.Put(key, bytes.Clone(replacement)); err != nil {
				t.Fatalf("overwrite Put(%s): %v", tt.name, err)
			}
			beforeSize = s.live.Load().generation.values.Size()
			if err = s.Compact(); err != nil {
				t.Fatalf("Compact after overwrite: %v", err)
			}

			var wantLogSize = expectedExternalRecordSize(companionKey, companionVal) + expectedExternalRecordSize(key, replacement)
			var afterSize = s.live.Load().generation.values.Size()
			if afterSize != wantLogSize || afterSize >= beforeSize {
				t.Fatalf("compacted log size = %d (before=%d), want %d", afterSize, beforeSize, wantLogSize)
			}
			assertSingleGenerationDir(t, dir)

			verifyBlobReads(t, s, key, replacement, replacementHash)
			verifyBlobReads(t, s, companionKey, companionVal, sha256.Sum256(companionVal))

			// Delete both keys, compact, and verify clean empty state.
			if err = s.Delete(key); err != nil {
				t.Fatalf("Delete(%s): %v", tt.name, err)
			}
			if err = s.Delete(companionKey); err != nil {
				t.Fatalf("Delete(companion): %v", err)
			}
			assertBlobDeleted(t, s, key)
			assertBlobDeleted(t, s, companionKey)

			if err = s.Compact(); err != nil {
				t.Fatalf("Compact after delete: %v", err)
			}
			assertCleanEmptyStore(t, s, dir)

			if err = s.Close(); err != nil {
				t.Fatalf("close before final reopen: %v", err)
			}
			s = nil
			if s, err = NewStoreWithOptions(dir, opts); err != nil {
				t.Fatalf("final reopen: %v", err)
			}

			assertBlobDeleted(t, s, key)
			assertCleanEmptyStore(t, s, dir)
		})
	}
}

type blobSpec struct {
	key  []byte
	size int
	seed uint64
}

func Test_Store_BlobBoundary_MultiBlobCombined(t *testing.T) {
	var (
		dir  = t.TempDir()
		opts = Options{VerifyValueChecksum: true}
		spec = []blobSpec{
			{key: []byte("b-01-4m-minus-1"), size: blobSegmentSize - 1, seed: 0x11},
			{key: []byte("b-02-4m"), size: blobSegmentSize, seed: 0x22},
			{key: []byte("b-03-4m-plus-1"), size: blobSegmentSize + 1, seed: 0x33},
			{key: []byte("b-04-8m"), size: 8 << 20, seed: 0x44},
			{key: []byte("b-05-16m"), size: 16 << 20, seed: 0x55},
		}
		blobs  = make([][]byte, len(spec))
		hashes = make([][32]byte, len(spec))
		s      *Store
		err    error
	)

	if s, err = NewStoreWithOptions(dir, opts); err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if s != nil {
			if closeErr := s.Close(); closeErr != nil {
				t.Errorf("close store: %v", closeErr)
			}
		}
	}()

	for i, item := range spec {
		blobs[i] = makeBlobPattern(item.size, item.seed)
		hashes[i] = sha256.Sum256(blobs[i])
		if err = s.Put(item.key, bytes.Clone(blobs[i])); err != nil {
			t.Fatalf("Put(%s): %v", item.key, err)
		}
	}

	for i, item := range spec {
		verifyBlobReads(t, s, item.key, blobs[i], hashes[i])
	}

	verifyBlobScan(t, s, spec, blobs, hashes)

	// Reopen and verify all 5 multi-MB blobs simultaneously.
	if err = s.Close(); err != nil {
		t.Fatalf("close before reopen: %v", err)
	}
	s = nil
	if s, err = NewStoreWithOptions(dir, opts); err != nil {
		t.Fatalf("reopen store: %v", err)
	}

	for i, item := range spec {
		verifyBlobReads(t, s, item.key, blobs[i], hashes[i])
	}

	verifyBlobScan(t, s, spec, blobs, hashes)

	// Overwrite 16 MiB and 8 MiB, delete 4 MiB, then compact and verify reclaimed log size.
	blobs[4] = makeBlobPattern(blobSegmentSize+1, 0xaa)
	hashes[4] = sha256.Sum256(blobs[4])
	blobs[3] = makeBlobPattern(blobSegmentSize-1, 0xbb)
	hashes[3] = sha256.Sum256(blobs[3])

	if err = s.Put(spec[4].key, bytes.Clone(blobs[4])); err != nil {
		t.Fatalf("overwrite 16MiB: %v", err)
	}
	if err = s.Put(spec[3].key, bytes.Clone(blobs[3])); err != nil {
		t.Fatalf("overwrite 8MiB: %v", err)
	}
	if err = s.Delete(spec[1].key); err != nil {
		t.Fatalf("delete 4MiB: %v", err)
	}

	var preCompactSize = s.live.Load().generation.values.Size()
	if err = s.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	var wantLogSize uint64
	for i, item := range spec {
		if i == 1 {
			continue
		}
		wantLogSize += expectedExternalRecordSize(item.key, blobs[i])
	}

	var postCompactSize = s.live.Load().generation.values.Size()
	if postCompactSize != wantLogSize || postCompactSize >= preCompactSize {
		t.Fatalf("compacted log size = %d (pre=%d), want %d", postCompactSize, preCompactSize, wantLogSize)
	}

	if err = s.Close(); err != nil {
		t.Fatalf("close after compact: %v", err)
	}
	s = nil
	if s, err = NewStoreWithOptions(dir, opts); err != nil {
		t.Fatalf("reopen after compact: %v", err)
	}

	assertBlobDeleted(t, s, spec[1].key)
	for i, item := range spec {
		if i == 1 {
			continue
		}
		verifyBlobReads(t, s, item.key, blobs[i], hashes[i])
	}

	for i, item := range spec {
		if i == 1 {
			continue
		}
		if err = s.Delete(item.key); err != nil {
			t.Fatalf("delete %s: %v", item.key, err)
		}
	}

	if err = s.Compact(); err != nil {
		t.Fatalf("final Compact: %v", err)
	}
	assertCleanEmptyStore(t, s, dir)
}

func makeBlobPattern(size int, seed uint64) (out []byte) {
	out = make([]byte, size)
	var i int
	for ; i+8 <= size; i += 8 {
		var word = seed ^ (uint64(i) * 0x9e3779b97f4a7c15) ^ (uint64(i) >> 12)
		binary.LittleEndian.PutUint64(out[i:i+8], word)
	}

	for ; i < size; i++ {
		out[i] = byte(seed ^ uint64(i) ^ (uint64(i) >> 8) ^ (uint64(i) >> 16))
	}

	return out
}

func expectedExternalRecordSize(key, val []byte) (size uint64) {
	if len(val) <= valuelog.InlineLimit {
		return 0
	}

	return uint64(valuelog.HeaderSize + len(rootBucketPrefix) + len(key) + len(val))
}

func verifyBlobReads(t *testing.T, s *Store, key, want []byte, wantHash [32]byte) {
	t.Helper()

	got, err := s.Get(key)
	if err != nil {
		t.Fatalf("Get(%s) error: %v", key, err)
	}
	if !bytes.Equal(got, want) || sha256.Sum256(got) != wantHash {
		t.Fatalf("Get(%s) content mismatch (got len=%d, want len=%d)", key, len(got), len(want))
	}

	var viewCalled bool
	if err = s.viewRaw(frameBucketKey(rootBucketPrefix, key), func(val []byte) error {
		viewCalled = true
		if cap(val) != len(val) {
			return fmt.Errorf("View cap=%d, want %d", cap(val), len(val))
		}
		if !bytes.Equal(val, want) || sha256.Sum256(val) != wantHash {
			return fmt.Errorf("View content mismatch (got len=%d, want len=%d)", len(val), len(want))
		}
		return nil
	}); err != nil {
		t.Fatalf("View(%s) error: %v", key, err)
	}
	if !viewCalled {
		t.Fatalf("View(%s) did not invoke callback", key)
	}

	var escaped io.ReadSeeker
	if err = s.Read(key, func(r io.ReadSeeker) error {
		escaped = r
		return verifyBlobReader(r, key, want, wantHash)
	}); err != nil {
		t.Fatalf("Read(%s) error: %v", key, err)
	}

	var probe [8]byte
	if n, readErr := escaped.Read(probe[:]); n != 0 || !errors.Is(readErr, ErrReaderClosed) {
		t.Fatalf("escaped Read(%s) = (%d, %v), want (0, ErrReaderClosed)", key, n, readErr)
	}
	if pos, seekErr := escaped.Seek(0, io.SeekStart); pos != 0 || !errors.Is(seekErr, ErrReaderClosed) {
		t.Fatalf("escaped Seek(%s) = (%d, %v), want (0, ErrReaderClosed)", key, pos, seekErr)
	}
}

func verifyBlobReader(r io.ReadSeeker, key, want []byte, wantHash [32]byte) (err error) {
	endPos, err := r.Seek(0, io.SeekEnd)
	if err != nil || endPos != int64(len(want)) {
		return fmt.Errorf("SeekEnd = (%d, %v), want (%d, nil)", endPos, err, len(want))
	}

	type seekCheck struct {
		name   string
		offset int64
		length int
	}

	var checks = []seekCheck{
		{name: "start", offset: 0, length: min(256, len(want))},
		{name: "middle", offset: int64(len(want) / 2), length: min(256, len(want)-len(want)/2)},
	}

	var nearEnd = max(0, len(want)-64)
	checks = append(checks, seekCheck{name: "near_end", offset: int64(nearEnd), length: len(want) - nearEnd})

	// Straddle the file-level 4 MiB mmap boundary when record begins at offset 0.
	var fileBoundaryValOff = int64(blobSegmentSize) - int64(valuelog.HeaderSize+len(key)) - 128
	if fileBoundaryValOff >= 0 && fileBoundaryValOff+256 <= int64(len(want)) {
		checks = append(checks, seekCheck{name: "file_4MiB_boundary", offset: fileBoundaryValOff, length: 256})
	}

	// Straddle value-level 4 MiB, 8 MiB, and 12 MiB boundaries when value spans them.
	for _, boundary := range []int{blobSegmentSize, 8 << 20, 12 << 20} {
		if len(want) >= boundary+128 {
			checks = append(checks, seekCheck{
				name:   fmt.Sprintf("val_%d_boundary", boundary),
				offset: int64(boundary - 128),
				length: 256,
			})
		}
	}

	for _, chk := range checks {
		var pos int64
		if pos, err = r.Seek(chk.offset, io.SeekStart); err != nil || pos != chk.offset {
			return fmt.Errorf("%s SeekStart(%d) = (%d, %v)", chk.name, chk.offset, pos, err)
		}

		var buf = make([]byte, chk.length)
		if _, err = io.ReadFull(r, buf); err != nil {
			return fmt.Errorf("%s ReadFull: %w", chk.name, err)
		}
		if !bytes.Equal(buf, want[chk.offset:chk.offset+int64(chk.length)]) {
			return fmt.Errorf("%s slice mismatch at offset %d", chk.name, chk.offset)
		}
	}

	// Verify SeekCurrent forward/backward and EOF behavior.
	var tailLen = min(len(want), 32)
	pos, err := r.Seek(-int64(tailLen), io.SeekEnd)
	if err != nil || pos != int64(len(want)-tailLen) {
		return fmt.Errorf("SeekEnd(-%d) = (%d, %v)", tailLen, pos, err)
	}

	var tailBuf = make([]byte, tailLen)
	if _, err = io.ReadFull(r, tailBuf); err != nil {
		return fmt.Errorf("ReadFull tail: %w", err)
	}
	if !bytes.Equal(tailBuf, want[len(want)-tailLen:]) {
		return errors.New("tail slice mismatch")
	}

	var eofBuf [1]byte
	if n, readErr := r.Read(eofBuf[:]); n != 0 || !errors.Is(readErr, io.EOF) {
		return fmt.Errorf("Read at EOF = (%d, %v), want (0, io.EOF)", n, readErr)
	}

	if pos, err = r.Seek(-16, io.SeekCurrent); err != nil || pos != int64(len(want)-16) {
		return fmt.Errorf("SeekCurrent(-16) = (%d, %v)", pos, err)
	}

	var backBuf [16]byte
	if _, err = io.ReadFull(r, backBuf[:]); err != nil {
		return fmt.Errorf("ReadFull after SeekCurrent: %w", err)
	}
	if !bytes.Equal(backBuf[:], want[len(want)-16:]) {
		return errors.New("SeekCurrent slice mismatch")
	}

	// Verify full stream read from start matches SHA-256.
	if pos, err = r.Seek(0, io.SeekStart); err != nil || pos != 0 {
		return fmt.Errorf("SeekStart(0) = (%d, %v)", pos, err)
	}

	var sum = sha256.New()
	n, err := io.Copy(sum, r)
	if err != nil {
		return fmt.Errorf("io.Copy full blob: %w", err)
	}
	if n != int64(len(want)) {
		return fmt.Errorf("full stream length = %d, want %d", n, len(want))
	}
	if !bytes.Equal(sum.Sum(nil), wantHash[:]) {
		return errors.New("full stream SHA-256 mismatch")
	}

	return nil
}

func verifyBlobScan(t *testing.T, s *Store, spec []blobSpec, blobs [][]byte, hashes [][32]byte) {
	t.Helper()
	it, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatalf("Scan error: %v", err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Errorf("close Scan cursor: %v", closeErr)
		}
	}()

	for i, item := range spec {
		var k, v = it.Next()
		if k == nil {
			t.Fatalf("Scan ended early at %d/%d (err=%v)", i, len(spec), it.Err())
		}

		if !bytes.Equal(k, item.key) || sha256.Sum256(v) != hashes[i] || !bytes.Equal(v, blobs[i]) {
			t.Fatalf("Scan view mismatch at %d (%s)", i, item.key)
		}
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
		t.Fatalf("Scan expected exhaustion, err=%v", it.Err())
	}
}

func assertBlobDeleted(t *testing.T, s *Store, key []byte) {
	t.Helper()
	if _, err := s.Get(key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get deleted %s = %v, want ErrNotFound", key, err)
	}
	if err := s.viewRaw(frameBucketKey(rootBucketPrefix, key), func(val []byte) error {
		return errors.New("View callback invoked for deleted key")
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("View deleted %s = %v, want ErrNotFound", key, err)
	}
	if err := s.Read(key, func(r io.ReadSeeker) error {
		return errors.New("Read callback invoked for deleted key")
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Read deleted %s = %v, want ErrNotFound", key, err)
	}
}

func assertCleanEmptyStore(t *testing.T, s *Store, dir string) {
	t.Helper()
	var view = s.live.Load()
	if view.root != 0 || view.generation.index.Metadata().PageCount != 2 || view.generation.values.Size() != 0 {
		t.Fatalf("store not clean empty: root=%d pages=%d logSize=%d", view.root, view.generation.index.Metadata().PageCount, view.generation.values.Size())
	}

	info, err := os.Stat(filepath.Join(view.generation.dir, valueFile))
	if err != nil {
		t.Fatalf("stat values.log: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("values.log size on disk = %d, want 0", info.Size())
	}

	assertSingleGenerationDir(t, dir)
	assertStoreContents(t, s, nil)
}

func assertSingleGenerationDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read store dir: %v", err)
	}

	var genCount int
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), generationPrefix) {
			genCount++
		}
	}

	if genCount != 1 {
		t.Fatalf("generation dir count = %d, want 1", genCount)
	}
}
