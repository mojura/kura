package kura

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	fuzzMaxOps         = 24
	fuzzTailBlockSize  = 64 << 10
	fuzzSegmentSize    = 4 << 20
	fuzzMultiSegSize   = fuzzSegmentSize + 17
	fuzzMultiSegMarker = 0x5a
)

type fuzzOp uint8

const (
	fuzzOpPut fuzzOp = iota
	fuzzOpDelete
	fuzzOpGet
	fuzzOpView
	fuzzOpRead
	fuzzOpScan
	fuzzOpScanIsolation
	fuzzOpCompact
	fuzzOpReopen
	fuzzOpCount
)

type fuzzStream struct {
	data      []byte
	pos       int
	largeUsed int
	extUsed   int
	compacts  int
	reopens   int
}

func (fs *fuzzStream) hasMore() (ok bool) {
	return fs.pos < len(fs.data)
}

func (fs *fuzzStream) nextByte() (b byte) {
	if fs.pos >= len(fs.data) {
		return 0
	}

	b = fs.data[fs.pos]
	fs.pos++
	return b
}

func (fs *fuzzStream) nextUint16() (v uint16) {
	var hi = uint16(fs.nextByte())
	var lo = uint16(fs.nextByte())
	return (hi << 8) | lo
}

func FuzzStoreStateMachine(f *testing.F) {
	addFuzzSeeds(f)

	f.Fuzz(func(t *testing.T, data []byte) {
		var (
			dir    = t.TempDir()
			opts   = Options{VerifyValueChecksum: true, SyncMode: SyncNone}
			keys   = buildFuzzKeys()
			oracle = make(map[string][]byte)
			stream = &fuzzStream{data: data}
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

		for step := 0; step < fuzzMaxOps && stream.hasMore(); step++ {
			var op = decodeFuzzOp(stream)
			switch op {
			case fuzzOpPut:
				var key = pickFuzzKey(stream, keys)
				var val = makeFuzzValue(stream, key, step)
				if err = s.Put(bytes.Clone(key), bytes.Clone(val)); err != nil {
					t.Fatalf("step %d Put(len=%d): %v", step, len(val), err)
				}
				oracle[string(key)] = val

			case fuzzOpDelete:
				var key = pickFuzzKey(stream, keys)
				if err = s.Delete(key); err != nil {
					t.Fatalf("step %d Delete: %v", step, err)
				}
				delete(oracle, string(key))

			case fuzzOpGet:
				var key = pickFuzzKey(stream, keys)
				verifyFuzzGet(t, s, key, oracle, step)

			case fuzzOpView:
				var key = pickFuzzKey(stream, keys)
				verifyFuzzView(t, s, key, oracle, step)

			case fuzzOpRead:
				var key = pickFuzzKey(stream, keys)
				verifyFuzzRead(t, s, key, oracle, stream, step)

			case fuzzOpScan:
				verifyFuzzScan(t, s, keys, oracle, stream, step)

			case fuzzOpScanIsolation:
				s = verifyFuzzScanIsolation(t, s, dir, opts, keys, oracle, stream, step)

			case fuzzOpCompact:
				if stream.compacts >= 2 {
					continue
				}
				stream.compacts++
				if err = s.Compact(); err != nil {
					t.Fatalf("step %d Compact: %v", step, err)
				}
				verifyFuzzOracle(t, s, oracle, keys, step)

			case fuzzOpReopen:
				if stream.reopens >= 2 {
					continue
				}
				stream.reopens++
				if err = s.Close(); err != nil {
					t.Fatalf("step %d Close before reopen: %v", step, err)
				}
				s = nil
				if s, err = NewStoreWithOptions(dir, opts); err != nil {
					t.Fatalf("step %d Reopen: %v", step, err)
				}
				verifyFuzzOracle(t, s, oracle, keys, step)
			}
		}

		if err = s.Close(); err != nil {
			t.Fatalf("final Close: %v", err)
		}
		s = nil
		if s, err = NewStoreWithOptions(dir, opts); err != nil {
			t.Fatalf("final Reopen: %v", err)
		}
		verifyFuzzOracle(t, s, oracle, keys, -1)
	})
}

func buildFuzzKeys() (keys [][]byte) {
	keys = [][]byte{
		{},
		{0x00},
		{0x01},
		{0x7f},
		{0xff},
		[]byte("a"),
		[]byte("ab"),
		[]byte("abc"),
		[]byte("k"),
		[]byte("k-"),
		[]byte("k-0"),
		[]byte("k-00"),
		[]byte("k-000"),
		[]byte("k-01"),
		[]byte("k-02"),
		[]byte("k-03"),
		[]byte("k-04"),
		[]byte("k-05"),
		[]byte("k-06"),
		[]byte("k-07"),
		[]byte("k-08"),
		[]byte("k-09"),
		[]byte("k-10"),
		[]byte("k-11"),
		[]byte("k-12"),
		[]byte("k-13"),
		[]byte("k-14"),
		[]byte("k-15"),
		bytes.Repeat([]byte("m"), 128),
		bytes.Repeat([]byte("n"), 512),
		bytes.Repeat([]byte("x"), tree.MaxKeySize-len(rootBucketPrefix)),
	}

	return keys
}

func pickFuzzKey(stream *fuzzStream, keys [][]byte) (key []byte) {
	var sel = int(stream.nextByte())
	var idx = sel & 0x1f
	if idx < len(keys) {
		return keys[idx]
	}

	var klen = 1 + int(stream.nextByte())%24
	key = make([]byte, klen)
	for i := range key {
		key[i] = stream.nextByte()
	}

	return key
}

var fuzzOpTable = [16]fuzzOp{
	fuzzOpPut,
	fuzzOpDelete,
	fuzzOpGet,
	fuzzOpView,
	fuzzOpRead,
	fuzzOpScan,
	fuzzOpScanIsolation,
	fuzzOpCompact,
	fuzzOpReopen,
	fuzzOpPut,
	fuzzOpPut,
	fuzzOpPut,
	fuzzOpDelete,
	fuzzOpGet,
	fuzzOpView,
	fuzzOpRead,
}

func decodeFuzzOp(stream *fuzzStream) (op fuzzOp) {
	return fuzzOpTable[stream.nextByte()&0x0f]
}

func makeFuzzValue(stream *fuzzStream, key []byte, step int) (val []byte) {
	var (
		mode = stream.nextByte() % 13
		seed = stream.nextByte()
		size int
	)

	switch mode {
	case 0:
		size = 0
	case 1:
		size = 1 + int(seed)%(valuelog.InlineLimit-1)
	case 2:
		size = valuelog.InlineLimit - 1
	case 3:
		size = valuelog.InlineLimit
	case 4:
		size = valuelog.InlineLimit + 1
	case 5:
		size = max(valuelog.InlineLimit+1, 1024-valuelog.HeaderSize-len(key))
	case 6:
		size = fuzzTailBlockSize - 1
	case 7:
		size = fuzzTailBlockSize
	case 8:
		size = fuzzTailBlockSize + 1
	case 9:
		size = max(valuelog.InlineLimit+1, fuzzTailBlockSize-valuelog.HeaderSize-len(key)-1)
	case 10:
		size = max(valuelog.InlineLimit+1, fuzzTailBlockSize-valuelog.HeaderSize-len(key))
	case 11:
		switch stream.extUsed < 3 {
		case true:
			stream.extUsed++
			size = (128 << 10) + int(seed)
		default:
			size = 1024 + int(seed)*8
		}
	case 12:
		switch stream.largeUsed == 0 && stream.nextByte() == fuzzMultiSegMarker {
		case true:
			stream.largeUsed++
			size = fuzzMultiSegSize
		default:
			size = 4096 + int(seed)*16
		}
	}

	if size == 0 {
		return []byte{}
	}

	val = make([]byte, size)
	for i := range val {
		val[i] = byte(int(seed) ^ step ^ i ^ (i >> 8) ^ (i >> 16))
	}

	return val
}

func verifyFuzzGet(t *testing.T, s *Store, key []byte, oracle map[string][]byte, step int) {
	t.Helper()
	var want, live = oracle[string(key)]
	got, err := s.Get(key)
	if !live {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("step %d Get(absent len=%d) = %v, want ErrNotFound", step, len(key), err)
		}
		return
	}
	if err != nil {
		t.Fatalf("step %d Get(len=%d) error: %v", step, len(key), err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("step %d Get(len=%d) mismatch: got len=%d, want len=%d", step, len(key), len(got), len(want))
	}
	if len(got) > 0 {
		var orig = got[0]
		got[0] ^= 0xff
		var reread []byte
		if reread, err = s.Get(key); err != nil {
			t.Fatalf("step %d Get reread error: %v", step, err)
		}
		if len(reread) != len(want) || reread[0] != orig {
			t.Fatalf("step %d Get returned aliased slice", step)
		}
	}
}

func verifyFuzzView(t *testing.T, s *Store, key []byte, oracle map[string][]byte, step int) {
	t.Helper()
	var (
		want, live = oracle[string(key)]
		called     bool
	)

	err := s.viewRaw(frameBucketKey(rootBucketPrefix, key), func(val []byte) error {
		called = true
		if !bytes.Equal(val, want) {
			return fmt.Errorf("View len=%d, want len=%d", len(val), len(want))
		}
		if cap(val) != len(val) {
			return fmt.Errorf("View cap=%d, want %d", cap(val), len(val))
		}
		return nil
	})
	if !live {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("step %d View(absent) = %v, want ErrNotFound", step, err)
		}
		if called {
			t.Fatalf("step %d View(absent) invoked callback", step)
		}
		return
	}
	if err != nil {
		t.Fatalf("step %d View error: %v", step, err)
	}
	if !called {
		t.Fatalf("step %d View did not invoke callback", step)
	}
}

func verifyFuzzRead(t *testing.T, s *Store, key []byte, oracle map[string][]byte, stream *fuzzStream, step int) {
	t.Helper()
	var (
		want, live = oracle[string(key)]
		escaped    io.ReadSeeker
		called     bool
		offSeed    = stream.nextUint16()
		chunkSeed  = stream.nextByte()
	)

	err := s.Read(key, func(r io.ReadSeeker) error {
		called = true
		escaped = r

		endPos, seekErr := r.Seek(0, io.SeekEnd)
		if seekErr != nil || endPos != int64(len(want)) {
			return fmt.Errorf("SeekEnd = (%d, %v), want (%d, nil)", endPos, seekErr, len(want))
		}

		startPos, seekErr := r.Seek(0, io.SeekStart)
		if seekErr != nil || startPos != 0 {
			return fmt.Errorf("SeekStart = (%d, %v), want (0, nil)", startPos, seekErr)
		}

		if len(want) == 0 {
			var emptyBuf [4]byte
			n, readErr := r.Read(emptyBuf[:])
			if n != 0 || !errors.Is(readErr, io.EOF) {
				return fmt.Errorf("Read empty = (%d, %v), want (0, EOF)", n, readErr)
			}
			return nil
		}

		var offset = int64(offSeed) % int64(len(want))
		if len(want) > fuzzTailBlockSize {
			// Ensure offsets across 64 KiB and 4 MiB boundaries are exercised.
			switch offSeed % 3 {
			case 0:
				offset = int64(fuzzTailBlockSize) - 13
			case 1:
				if len(want) > fuzzSegmentSize+64 {
					offset = int64(fuzzSegmentSize) - 19
				}
			}
		}

		pos, seekErr := r.Seek(offset, io.SeekStart)
		if seekErr != nil || pos != offset {
			return fmt.Errorf("SeekStart(%d) = (%d, %v)", offset, pos, seekErr)
		}

		var wantLen = min(len(want)-int(offset), 1+int(chunkSeed)%64)
		var buf = make([]byte, wantLen)
		if _, readErr := io.ReadFull(r, buf); readErr != nil {
			return fmt.Errorf("ReadFull(off=%d, len=%d): %w", offset, wantLen, readErr)
		}
		if !bytes.Equal(buf, want[offset:offset+int64(wantLen)]) {
			return fmt.Errorf("slice mismatch at off=%d len=%d", offset, wantLen)
		}

		// SeekCurrent back to re-read the last byte of the chunk.
		if pos, seekErr = r.Seek(-1, io.SeekCurrent); seekErr != nil || pos != offset+int64(wantLen)-1 {
			return fmt.Errorf("SeekCurrent(-1) = (%d, %v)", pos, seekErr)
		}

		var single [1]byte
		if _, readErr := io.ReadFull(r, single[:]); readErr != nil {
			return fmt.Errorf("ReadFull single byte: %w", readErr)
		}
		if single[0] != want[offset+int64(wantLen)-1] {
			return fmt.Errorf("re-read byte = %x, want %x", single[0], want[offset+int64(wantLen)-1])
		}

		// SeekEnd negative offset check.
		var tailLen = min(len(want), 17)
		if pos, seekErr = r.Seek(-int64(tailLen), io.SeekEnd); seekErr != nil || pos != int64(len(want)-tailLen) {
			return fmt.Errorf("SeekEnd(-%d) = (%d, %v)", tailLen, pos, seekErr)
		}

		var tailBuf = make([]byte, tailLen)
		if _, readErr := io.ReadFull(r, tailBuf); readErr != nil {
			return fmt.Errorf("ReadFull tail: %w", readErr)
		}
		if !bytes.Equal(tailBuf, want[len(want)-tailLen:]) {
			return fmt.Errorf("tail mismatch")
		}

		if _, seekErr = r.Seek(-1, io.SeekStart); seekErr == nil {
			return errors.New("expected negative seek error")
		}

		return nil
	})
	if !live {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("step %d Read(absent) = %v, want ErrNotFound", step, err)
		}
		if called {
			t.Fatalf("step %d Read(absent) invoked callback", step)
		}
		return
	}
	if err != nil {
		t.Fatalf("step %d Read error: %v", step, err)
	}
	if !called {
		t.Fatalf("step %d Read did not invoke callback", step)
	}

	var probe [8]byte
	if n, readErr := escaped.Read(probe[:]); n != 0 || !errors.Is(readErr, ErrReaderClosed) {
		t.Fatalf("step %d escaped Read = (%d, %v), want (0, ErrReaderClosed)", step, n, readErr)
	}
	if pos, seekErr := escaped.Seek(0, io.SeekStart); pos != 0 || !errors.Is(seekErr, ErrReaderClosed) {
		t.Fatalf("step %d escaped Seek = (%d, %v), want (0, ErrReaderClosed)", step, pos, seekErr)
	}
}

func pickScanBounds(stream *fuzzStream, keys [][]byte) (start, end []byte) {
	var mode = stream.nextByte() % 5
	switch mode {
	case 0:
		return nil, nil
	case 1:
		return pickFuzzKey(stream, keys), nil
	case 2:
		return nil, pickFuzzKey(stream, keys)
	case 3:
		return pickFuzzKey(stream, keys), pickFuzzKey(stream, keys)
	default:
		// Explicit inverted range (start >= end).
		var a = pickFuzzKey(stream, keys)
		var b = pickFuzzKey(stream, keys)
		if bytes.Compare(a, b) < 0 {
			return b, a
		}
		return a, b
	}
}

func expectedScanEntries(oracle map[string][]byte, start, end []byte) (entries []fuzzEntry) {
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}

	var sortedKeys = make([]string, 0, len(oracle))
	for k := range oracle {
		var kb = []byte(k)
		if len(start) > 0 && bytes.Compare(kb, start) < 0 {
			continue
		}
		if end != nil && bytes.Compare(kb, end) >= 0 {
			continue
		}
		sortedKeys = append(sortedKeys, k)
	}

	slices.Sort(sortedKeys)
	entries = make([]fuzzEntry, len(sortedKeys))
	for i, k := range sortedKeys {
		entries[i] = fuzzEntry{key: []byte(k), val: bytes.Clone(oracle[k])}
	}

	return entries
}

type fuzzEntry struct {
	key []byte
	val []byte
}

func verifyFuzzScan(t *testing.T, s *Store, keys [][]byte, oracle map[string][]byte, stream *fuzzStream, step int) {
	t.Helper()
	var (
		start, end = pickScanBounds(stream, keys)
		want       = expectedScanEntries(oracle, start, end)
		earlyStop  = stream.nextByte()&1 == 1
		stopAfter  = int(stream.nextByte())
	)

	it, err := s.Scan(start, end)
	if err != nil {
		t.Fatalf("step %d Scan error: %v", step, err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Errorf("step %d close iterator: %v", step, closeErr)
		}
	}()

	for i, exp := range want {
		if earlyStop && i >= stopAfter {
			if closeErr := it.Close(); closeErr != nil {
				t.Fatalf("step %d early Close error: %v", step, closeErr)
			}
			return
		}
		if !it.Next() {
			t.Fatalf("step %d Scan ended early at %d/%d (err=%v)", step, i, len(want), it.Err())
		}
		if !bytes.Equal(it.KeyView(), exp.key) || !bytes.Equal(it.ValueView(), exp.val) {
			t.Fatalf("step %d Scan view mismatch at %d", step, i)
		}
		if !bytes.Equal(it.Key(), exp.key) || !bytes.Equal(it.Value(), exp.val) {
			t.Fatalf("step %d Scan copy mismatch at %d", step, i)
		}
	}

	if it.Next() || it.Err() != nil {
		t.Fatalf("step %d Scan expected exhaustion, got extra entry or err=%v", step, it.Err())
	}
}

func verifyFuzzScanIsolation(t *testing.T, s *Store, dir string, opts Options, keys [][]byte, oracle map[string][]byte, stream *fuzzStream, step int) (out *Store) {
	t.Helper()
	var (
		start, end = pickScanBounds(stream, keys)
		want       = expectedScanEntries(oracle, start, end)
		prefixCnt  = int(stream.nextByte()) % (len(want) + 1)
		mutMode    = stream.nextByte() % 4
		mutKey     = pickFuzzKey(stream, keys)
		mutVal     = makeFuzzValue(stream, mutKey, step)
	)

	it, err := s.Scan(start, end)
	if err != nil {
		t.Fatalf("step %d ScanIsolation open: %v", step, err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Errorf("step %d ScanIsolation close: %v", step, closeErr)
		}
	}()

	for i := 0; i < prefixCnt; i++ {
		if !it.Next() {
			t.Fatalf("step %d ScanIsolation prefix ended at %d/%d (err=%v)", step, i, len(want), it.Err())
		}
		if !bytes.Equal(it.Key(), want[i].key) || !bytes.Equal(it.Value(), want[i].val) {
			t.Fatalf("step %d ScanIsolation prefix mismatch at %d", step, i)
		}
	}

	if mutMode >= 2 && stream.compacts >= 2 {
		mutMode %= 2
	}

	var closedStore bool
	switch mutMode {
	case 0:
		if err = s.Put(bytes.Clone(mutKey), bytes.Clone(mutVal)); err != nil {
			t.Fatalf("step %d ScanIsolation Put: %v", step, err)
		}
		oracle[string(mutKey)] = mutVal
	case 1:
		if err = s.Delete(mutKey); err != nil {
			t.Fatalf("step %d ScanIsolation Delete: %v", step, err)
		}
		delete(oracle, string(mutKey))
	case 2:
		stream.compacts++
		if err = s.Compact(); err != nil {
			t.Fatalf("step %d ScanIsolation Compact: %v", step, err)
		}
	case 3:
		stream.compacts++
		stream.reopens++
		if err = s.Put(bytes.Clone(mutKey), bytes.Clone(mutVal)); err != nil {
			t.Fatalf("step %d ScanIsolation Put before Close: %v", step, err)
		}
		oracle[string(mutKey)] = mutVal
		if err = s.Compact(); err != nil {
			t.Fatalf("step %d ScanIsolation Compact before Close: %v", step, err)
		}
		if err = s.Close(); err != nil {
			t.Fatalf("step %d ScanIsolation Close: %v", step, err)
		}
		closedStore = true
		s = nil
	}

	for i := prefixCnt; i < len(want); i++ {
		if !it.Next() {
			t.Fatalf("step %d ScanIsolation suffix ended at %d/%d (err=%v)", step, i, len(want), it.Err())
		}
		if !bytes.Equal(it.KeyView(), want[i].key) || !bytes.Equal(it.ValueView(), want[i].val) {
			t.Fatalf("step %d ScanIsolation suffix view mismatch at %d", step, i)
		}
		if !bytes.Equal(it.Key(), want[i].key) || !bytes.Equal(it.Value(), want[i].val) {
			t.Fatalf("step %d ScanIsolation suffix copy mismatch at %d", step, i)
		}
	}

	if it.Next() || it.Err() != nil {
		t.Fatalf("step %d ScanIsolation expected exhaustion, err=%v", step, it.Err())
	}
	if err = it.Close(); err != nil {
		t.Fatalf("step %d ScanIsolation explicit Close: %v", step, err)
	}

	if closedStore {
		if s, err = NewStoreWithOptions(dir, opts); err != nil {
			t.Fatalf("step %d ScanIsolation reopen: %v", step, err)
		}
	}

	return s
}

func verifyFuzzOracle(t *testing.T, s *Store, oracle map[string][]byte, keys [][]byte, step int) {
	t.Helper()
	var want = expectedScanEntries(oracle, nil, nil)
	it, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatalf("step %d verifyOracle Scan: %v", step, err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Errorf("step %d verifyOracle close iterator: %v", step, closeErr)
		}
	}()

	for i, exp := range want {
		if !it.Next() {
			t.Fatalf("step %d verifyOracle ended at %d/%d (err=%v)", step, i, len(want), it.Err())
		}
		if !bytes.Equal(it.Key(), exp.key) || !bytes.Equal(it.Value(), exp.val) {
			t.Fatalf("step %d verifyOracle mismatch at %d", step, i)
		}
	}

	if it.Next() || it.Err() != nil {
		t.Fatalf("step %d verifyOracle extra entry or err=%v", step, it.Err())
	}

	for _, k := range keys {
		if _, live := oracle[string(k)]; !live {
			if _, getErr := s.Get(k); !errors.Is(getErr, ErrNotFound) {
				t.Fatalf("step %d absent key len=%d returned %v, want ErrNotFound", step, len(k), getErr)
			}
		}
	}
}

func addFuzzSeeds(f *testing.F) {
	// Seed 1: empty key + empty value + inline boundaries (63, 64, 65) + Get/View/Read/Delete.
	f.Add([]byte{
		byte(fuzzOpPut), 0, 0, 0x11, // Put("", empty)
		byte(fuzzOpGet), 0,
		byte(fuzzOpView), 0,
		byte(fuzzOpRead), 0, 0, 0, 0,
		byte(fuzzOpPut), 5, 2, 0x22, // Put("a", 63B)
		byte(fuzzOpPut), 6, 3, 0x33, // Put("ab", 64B)
		byte(fuzzOpPut), 7, 4, 0x44, // Put("abc", 65B)
		byte(fuzzOpGet), 5,
		byte(fuzzOpView), 6,
		byte(fuzzOpRead), 7, 0, 10, 8,
		byte(fuzzOpDelete), 0,
		byte(fuzzOpDelete), 15, // delete absent key
		byte(fuzzOpGet), 0,
	})

	// Seed 2: 64 KiB tailBlock boundaries (65535, 65536, 65537, record-aligned) + Read + Compact + Reopen.
	f.Add([]byte{
		byte(fuzzOpPut), 11, 6, 0x1a, // Put("k-00", 65535B)
		byte(fuzzOpPut), 13, 7, 0x2b, // Put("k-01", 65536B)
		byte(fuzzOpPut), 14, 8, 0x3c, // Put("k-02", 65537B)
		byte(fuzzOpPut), 15, 9, 0x4d, // Put("k-03", 64KiB-Header-key-1)
		byte(fuzzOpPut), 16, 10, 0x5e, // Put("k-04", 64KiB-Header-key)
		byte(fuzzOpRead), 13, 0, 0, 16,
		byte(fuzzOpRead), 14, 0, 3, 32,
		byte(fuzzOpView), 11,
		byte(fuzzOpView), 16,
		byte(fuzzOpCompact),
		byte(fuzzOpReopen),
		byte(fuzzOpRead), 14, 0, 0, 24,
	})

	// Seed 3: Scan ranges (full, bounded, empty/inverted) + Scan snapshot isolation across Put, Delete, Compact, Close.
	f.Add([]byte{
		byte(fuzzOpPut), 8, 3, 0x10,
		byte(fuzzOpPut), 11, 4, 0x20,
		byte(fuzzOpPut), 13, 6, 0x30,
		byte(fuzzOpPut), 30, 5, 0x40, // MaxKeySize key
		byte(fuzzOpScan), 0, 0, 0, // full scan
		byte(fuzzOpScan), 3, 11, 16, 1, 2, // bounded early close
		byte(fuzzOpScan), 4, 11, 16, 0, 0, // inverted empty range
		byte(fuzzOpScanIsolation), 0, 1, 0, 11, 4, 0x77, // Put during Scan
		byte(fuzzOpScanIsolation), 0, 1, 1, 13, 0, 0x00, // Delete during Scan
		byte(fuzzOpScanIsolation), 0, 1, 2, 14, 2, 0x55, // Compact during Scan
		byte(fuzzOpScanIsolation), 0, 1, 3, 15, 3, 0x66, // Put+Compact+Close during Scan
	})

	// Seed 4: Multi-segment (4 MiB + 17) blob + Read seek across 4 MiB boundary + Compact + Reopen + Delete.
	var seed4 = []byte{
		byte(fuzzOpPut), 11, 12, 0x71, fuzzMultiSegMarker, // Put("k-00", 4 MiB + 17)
		byte(fuzzOpPut), 13, 7, 0x72, // Put("k-01", 65536B)
		byte(fuzzOpGet), 11,
		byte(fuzzOpView), 11,
		byte(fuzzOpRead), 11, 0, 1, 32, // seeks to 4 MiB - 19
		byte(fuzzOpCompact),
		byte(fuzzOpReopen),
		byte(fuzzOpRead), 11, 0, 1, 32,
		byte(fuzzOpDelete), 11,
		byte(fuzzOpCompact),
	}
	f.Add(seed4)
}
