package kura

import (
	"bytes"
	"encoding/binary"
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
			t.Errorf("step %d close cursor: %v", step, closeErr)
		}
	}()

	for i, exp := range want {
		if earlyStop && i >= stopAfter {
			if closeErr := it.Close(); closeErr != nil {
				t.Fatalf("step %d early Close error: %v", step, closeErr)
			}
			return
		}
		if k, _ := it.Next(); k == nil {
			t.Fatalf("step %d Scan ended early at %d/%d (err=%v)", step, i, len(want), it.Err())
		}

		if !bytes.Equal(it.KeyView(), exp.key) || !bytes.Equal(it.ValueView(), exp.val) {
			t.Fatalf("step %d Scan view mismatch at %d", step, i)
		}

		if !bytes.Equal(it.Key(), exp.key) || !bytes.Equal(it.Value(), exp.val) {
			t.Fatalf("step %d Scan copy mismatch at %d", step, i)
		}
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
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
		if k, _ := it.Next(); k == nil {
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
		if k, _ := it.Next(); k == nil {
			t.Fatalf("step %d ScanIsolation suffix ended at %d/%d (err=%v)", step, i, len(want), it.Err())
		}

		if !bytes.Equal(it.KeyView(), want[i].key) || !bytes.Equal(it.ValueView(), want[i].val) {
			t.Fatalf("step %d ScanIsolation suffix view mismatch at %d", step, i)
		}

		if !bytes.Equal(it.Key(), want[i].key) || !bytes.Equal(it.Value(), want[i].val) {
			t.Fatalf("step %d ScanIsolation suffix copy mismatch at %d", step, i)
		}
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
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
			t.Errorf("step %d verifyOracle close cursor: %v", step, closeErr)
		}
	}()

	for i, exp := range want {
		if k, _ := it.Next(); k == nil {
			t.Fatalf("step %d verifyOracle ended at %d/%d (err=%v)", step, i, len(want), it.Err())
		}

		if !bytes.Equal(it.Key(), exp.key) || !bytes.Equal(it.Value(), exp.val) {
			t.Fatalf("step %d verifyOracle mismatch at %d", step, i)
		}
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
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

type fuzzV1Op uint8

const (
	fuzzV1Put fuzzV1Op = iota
	fuzzV1PutValue
	fuzzV1Delete
	fuzzV1Write
	fuzzV1Update
	fuzzV1GetAndValue
	fuzzV1ScanAndSeek
	fuzzV1ScanBuckets
	fuzzV1Compact
	fuzzV1Reopen
	fuzzV1OpCount
)

var fuzzV1Spaces = [][]string{
	nil,
	{"a"},
	{"a", "b"},
	{"a", "c"},
	{"a", "b", "d"},
	{"m"},
	{"z"},
	{"zz"},
}

var fuzzV1Keys = [][]byte{
	{},
	[]byte("a"),
	[]byte("b"),
	[]byte("c"),
	[]byte("d"),
	[]byte("k-00"),
	[]byte("k-01"),
	[]byte("k-02"),
	[]byte("p-1"),
	[]byte("p-2"),
	[]byte("z"),
	{0xff},
}

type v1Oracle struct {
	raw   []map[string][]byte
	typed []map[string]testRecord
}

func makeV1Oracle() (o v1Oracle) {
	o.raw = make([]map[string][]byte, len(fuzzV1Spaces))
	o.typed = make([]map[string]testRecord, len(fuzzV1Spaces))
	for i := range fuzzV1Spaces {
		o.raw[i] = make(map[string][]byte)
		o.typed[i] = make(map[string]testRecord)
	}

	return o
}

func (o v1Oracle) clone() (out v1Oracle) {
	out.raw = make([]map[string][]byte, len(o.raw))
	out.typed = make([]map[string]testRecord, len(o.typed))
	for i := range o.raw {
		out.raw[i] = make(map[string][]byte, len(o.raw[i]))
		for k, v := range o.raw[i] {
			out.raw[i][k] = bytes.Clone(v)
		}

		out.typed[i] = make(map[string]testRecord, len(o.typed[i]))
		for k, rec := range o.typed[i] {
			rec.Payload = bytes.Clone(rec.Payload)
			out.typed[i][k] = rec
		}
	}

	return out
}

func (o *v1Oracle) putRaw(space int, key, val []byte) {
	o.raw[space][string(key)] = bytes.Clone(val)
	delete(o.typed[space], string(key))
}

func (o *v1Oracle) putTyped(space int, key []byte, rec testRecord, encoded []byte) {
	rec.Payload = bytes.Clone(rec.Payload)
	o.raw[space][string(key)] = bytes.Clone(encoded)
	o.typed[space][string(key)] = rec
}

func (o *v1Oracle) del(space int, key []byte) {
	delete(o.raw[space], string(key))
	delete(o.typed[space], string(key))
}

func (o v1Oracle) childBuckets(parent []string) (names []string) {
	var seen = make(map[string]struct{})
	for i, path := range fuzzV1Spaces {
		if len(o.raw[i]) == 0 || len(path) <= len(parent) {
			continue
		}
		if !slices.Equal(path[:len(parent)], parent) {
			continue
		}
		seen[path[len(parent)]] = struct{}{}
	}

	for name := range seen {
		names = append(names, name)
	}

	// Match kura's uvarint-length-prefixed bucket framing order.
	slices.SortFunc(names, func(a, b string) int {
		var bufA, bufB [binary.MaxVarintLen64]byte
		var nA = binary.PutUvarint(bufA[:], uint64(len(a)))
		var nB = binary.PutUvarint(bufB[:], uint64(len(b)))
		if c := bytes.Compare(bufA[:nA], bufB[:nB]); c != 0 {
			return c
		}
		return bytes.Compare([]byte(a), []byte(b))
	})

	return names
}

func FuzzV1APIs(f *testing.F) {
	addV1FuzzSeeds(f)

	f.Fuzz(func(t *testing.T, data []byte) {
		var (
			dir    = t.TempDir()
			opts   = Options{VerifyValueChecksum: true, SyncMode: SyncNone}
			stream = &fuzzStream{data: data}
			oracle = makeV1Oracle()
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
			var op = fuzzV1Op(stream.nextByte() % byte(fuzzV1OpCount))
			switch op {
			case fuzzV1Put:
				var (
					space = pickV1Space(stream)
					key   = pickV1Key(stream)
					val   = makeV1Value(stream, step)
				)

				if err = v1Put(s, space, key, val); err != nil {
					t.Fatalf("step %d Put: %v", step, err)
				}
				oracle.putRaw(space, key, val)

			case fuzzV1PutValue:
				var (
					space    = pickV1Space(stream)
					key      = pickV1Key(stream)
					rec, raw = makeV1Record(t, stream, step)
				)

				if err = v1PutValue(s, space, key, &rec); err != nil {
					t.Fatalf("step %d PutValue: %v", step, err)
				}
				oracle.putTyped(space, key, rec, raw)

			case fuzzV1Delete:
				var (
					space = pickV1Space(stream)
					key   = pickV1Key(stream)
				)

				if err = v1Delete(s, space, key); err != nil {
					t.Fatalf("step %d Delete: %v", step, err)
				}
				oracle.del(space, key)

			case fuzzV1Write:
				runV1FuzzWrite(t, s, stream, &oracle, step)

			case fuzzV1Update:
				runV1FuzzUpdate(t, s, stream, &oracle, step)

			case fuzzV1GetAndValue:
				var (
					space = pickV1Space(stream)
					key   = pickV1Key(stream)
				)

				verifyV1PointRead(t, s, oracle, space, key, step)

			case fuzzV1ScanAndSeek:
				var space = pickV1Space(stream)
				verifyV1ScanAndSeek(t, s, oracle, space, stream, step)

			case fuzzV1ScanBuckets:
				var space = pickV1Space(stream)
				verifyV1ScanBuckets(t, s, oracle, space, step)

			case fuzzV1Compact:
				if stream.compacts >= 2 {
					continue
				}
				stream.compacts++
				if err = s.Compact(); err != nil {
					t.Fatalf("step %d Compact: %v", step, err)
				}
				verifyV1AllSpaces(t, s, oracle, step)

			case fuzzV1Reopen:
				if stream.reopens >= 2 {
					continue
				}
				stream.reopens++
				if err = s.Close(); err != nil {
					t.Fatalf("step %d Close: %v", step, err)
				}
				s = nil
				if s, err = NewStoreWithOptions(dir, opts); err != nil {
					t.Fatalf("step %d Reopen: %v", step, err)
				}
				verifyV1AllSpaces(t, s, oracle, step)
			}
		}

		verifyV1AllSpaces(t, s, oracle, -1)
	})
}

func pickV1Space(stream *fuzzStream) (space int) {
	return int(stream.nextByte()) % len(fuzzV1Spaces)
}

func pickV1Key(stream *fuzzStream) (key []byte) {
	return fuzzV1Keys[int(stream.nextByte())%len(fuzzV1Keys)]
}

func makeV1Value(stream *fuzzStream, step int) (val []byte) {
	var (
		mode = stream.nextByte() % 8
		seed = stream.nextByte()
		size int
	)

	switch mode {
	case 0:
		size = 0
	case 1:
		size = 1 + int(seed)%32
	case 2:
		size = valuelog.InlineLimit
	case 3:
		size = valuelog.InlineLimit + 1
	case 4:
		size = 512 + int(seed)*4
	case 5:
		size = (64 << 10) - 16 + int(seed%32)
	case 6:
		switch stream.extUsed < 3 {
		case true:
			stream.extUsed++
			size = (128 << 10) + int(seed)
		default:
			size = 1024 + int(seed)
		}
	default:
		size = 256 + int(seed)
	}

	if size == 0 {
		return []byte{}
	}

	val = make([]byte, size)
	for i := range val {
		val[i] = byte(int(seed) ^ step ^ i ^ (i >> 8))
	}

	return val
}

func makeV1Record(t *testing.T, stream *fuzzStream, step int) (rec testRecord, encoded []byte) {
	t.Helper()
	var (
		seed       = stream.nextByte()
		payloadLen = int(stream.nextByte())
	)

	if stream.nextByte()%5 == 0 {
		payloadLen += 200
	}

	rec.ID = uint64(step)*1000 + uint64(seed)
	rec.Name = fmt.Sprintf("rec-%d-%d", step, seed)
	rec.Active = seed&1 == 1
	if payloadLen > 0 {
		rec.Payload = make([]byte, payloadLen)
		for i := range rec.Payload {
			rec.Payload[i] = byte(int(seed) + i)
		}
	}

	var err error
	if encoded, err = encodeTestRecord(rec); err != nil {
		t.Fatalf("encodeTestRecord: %v", err)
	}

	return rec, encoded
}

func v1Bucket(s *Store, space int) (b *Bucket) {
	return s.Bucket(fuzzV1Spaces[space]...)
}

func v1TxBucket(tx *Tx, space int) (b *TxBucket) {
	return tx.Bucket(fuzzV1Spaces[space]...)
}

func v1Put(s *Store, space int, key, val []byte) (err error) {
	if space == 0 {
		return s.Put(key, val)
	}
	return v1Bucket(s, space).Put(key, val)
}

func v1PutValue(s *Store, space int, key []byte, rec *testRecord) (err error) {
	if space == 0 {
		return s.PutValue(key, rec)
	}
	return v1Bucket(s, space).PutValue(key, rec)
}

func v1Delete(s *Store, space int, key []byte) (err error) {
	if space == 0 {
		return s.Delete(key)
	}
	return v1Bucket(s, space).Delete(key)
}

func v1Get(s *Store, space int, key []byte) (val []byte, err error) {
	if space == 0 {
		return s.Get(key)
	}
	return v1Bucket(s, space).Get(key)
}

func v1GetValue(s *Store, space int, key []byte, dst *testRecord) (err error) {
	if space == 0 {
		return s.GetValue(key, dst)
	}
	return v1Bucket(s, space).GetValue(key, dst)
}

func v1Scan(s *Store, space int, start, end []byte) (c *Cursor, err error) {
	if space == 0 {
		return s.Scan(start, end)
	}
	return v1Bucket(s, space).Scan(start, end)
}

func v1ScanPrefix(s *Store, space int, prefix []byte) (c *Cursor, err error) {
	if space == 0 {
		return s.ScanPrefix(prefix)
	}
	return v1Bucket(s, space).ScanPrefix(prefix)
}

func v1Write(s *Store, space int, key []byte, fn func(io.Writer) error) (err error) {
	if space == 0 {
		return s.Write(key, fn)
	}
	return v1Bucket(s, space).Write(key, fn)
}

func runV1FuzzWrite(t *testing.T, s *Store, stream *fuzzStream, oracle *v1Oracle, step int) {
	t.Helper()
	var (
		space     = pickV1Space(stream)
		key       = pickV1Key(stream)
		val       = makeV1Value(stream, step)
		injectErr = stream.nextByte()%3 == 0
		chunkSize = 1 + int(stream.nextByte()%64)
		abortErr  = errors.New("fuzz stream abort")
		beforeLog = s.Stats().ValueLogBytes
	)

	var err = v1Write(s, space, key, func(w io.Writer) error {
		for off := 0; off < len(val); off += chunkSize {
			var end = min(off+chunkSize, len(val))
			if _, wErr := w.Write(val[off:end]); wErr != nil {
				return wErr
			}
			if injectErr && off == 0 {
				return abortErr
			}
		}

		if injectErr {
			return abortErr
		}
		return nil
	})

	switch injectErr {
	case true:
		if !errors.Is(err, abortErr) {
			t.Fatalf("step %d Write(abort) = %v, want %v", step, err, abortErr)
		}
		if got := s.Stats().ValueLogBytes; got != beforeLog {
			t.Fatalf("step %d Write(abort) leaked value log bytes: got %d, want %d", step, got, beforeLog)
		}
		verifyV1PointRead(t, s, *oracle, space, key, step)
	default:
		if err != nil {
			t.Fatalf("step %d Write error: %v", step, err)
		}
		oracle.putRaw(space, key, val)
		verifyV1PointRead(t, s, *oracle, space, key, step)
	}
}

func runV1FuzzUpdate(t *testing.T, s *Store, stream *fuzzStream, oracle *v1Oracle, step int) {
	t.Helper()
	var (
		staged    = oracle.clone()
		opCount   = 1 + int(stream.nextByte()%5)
		rollback  = stream.nextByte()%3 == 0
		abortErr  = errors.New("fuzz tx rollback")
		txErr     error
		checkRoot = pickV1Space(stream)
	)

	txErr = s.Update(func(tx *Tx) error {
		for i := 0; i < opCount; i++ {
			var (
				subOp = stream.nextByte() % 4
				space = pickV1Space(stream)
				key   = pickV1Key(stream)
			)

			switch subOp {
			case 0:
				var val = makeV1Value(stream, step*10+i)
				var err error
				switch space {
				case 0:
					err = tx.Put(key, val)
				default:
					err = v1TxBucket(tx, space).Put(key, val)
				}
				if err != nil {
					return fmt.Errorf("tx Put: %w", err)
				}
				staged.putRaw(space, key, val)

			case 1:
				var rec, raw = makeV1Record(t, stream, step*10+i)
				var err error
				switch space {
				case 0:
					err = tx.PutValue(key, &rec)
				default:
					err = v1TxBucket(tx, space).PutValue(key, &rec)
				}
				if err != nil {
					return fmt.Errorf("tx PutValue: %w", err)
				}
				staged.putTyped(space, key, rec, raw)

			case 2:
				var err error
				switch space {
				case 0:
					err = tx.Delete(key)
				default:
					err = v1TxBucket(tx, space).Delete(key)
				}
				if err != nil {
					return fmt.Errorf("tx Delete: %w", err)
				}
				staged.del(space, key)

			default:
				if err := verifyTxPointAndScan(tx, staged, space, key, stream); err != nil {
					return err
				}
			}
		}

		if err := verifyTxScanBuckets(tx, staged, checkRoot); err != nil {
			return err
		}
		if err := verifyTxSeek(tx, staged, checkRoot, stream); err != nil {
			return err
		}

		if rollback {
			return abortErr
		}
		return nil
	})

	switch rollback {
	case true:
		if !errors.Is(txErr, abortErr) {
			t.Fatalf("step %d Update(rollback) = %v, want %v", step, txErr, abortErr)
		}
		verifyV1ScanBuckets(t, s, *oracle, checkRoot, step)
	default:
		if txErr != nil {
			t.Fatalf("step %d Update(commit) error: %v", step, txErr)
		}
		*oracle = staged
		verifyV1ScanBuckets(t, s, *oracle, checkRoot, step)
	}
}

func verifyTxPointAndScan(tx *Tx, staged v1Oracle, space int, key []byte, stream *fuzzStream) (err error) {
	var want, live = staged.raw[space][string(key)]

	var got []byte
	switch space {
	case 0:
		got, err = tx.Get(key)
	default:
		got, err = v1TxBucket(tx, space).Get(key)
	}

	switch live {
	case false:
		if !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("tx Get(absent) = %v, want ErrNotFound", err)
		}
	default:
		if err != nil || !bytes.Equal(got, want) {
			return fmt.Errorf("tx Get mismatch: len=%d err=%v want=%d", len(got), err, len(want))
		}
	}

	if wantRec, isTyped := staged.typed[space][string(key)]; isTyped {
		var decoded testRecord
		switch space {
		case 0:
			err = tx.GetValue(key, &decoded)
		default:
			err = v1TxBucket(tx, space).GetValue(key, &decoded)
		}
		if err != nil || !decoded.equal(wantRec) {
			return fmt.Errorf("tx GetValue mismatch: got=%+v err=%v want=%+v", decoded, err, wantRec)
		}
	}

	// Verify Read inside Tx.
	var readFn = func(r io.ReadSeeker) error {
		var streamed, readErr = io.ReadAll(r)
		if readErr != nil {
			return readErr
		}
		if !bytes.Equal(streamed, want) {
			return fmt.Errorf("tx Read mismatch: len=%d want=%d", len(streamed), len(want))
		}
		return nil
	}
	switch space {
	case 0:
		err = tx.Read(key, readFn)
	default:
		err = v1TxBucket(tx, space).Read(key, readFn)
	}
	if !live && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("tx Read(absent) = %v, want ErrNotFound", err)
	}
	if live && err != nil {
		return err
	}

	// Verify bounded ScanPrefix in Tx.
	var (
		pref     = key[:min(len(key), int(stream.nextByte()%3))]
		prefEnd  = prefixEnd(pref)
		expected = expectedScanEntries(staged.raw[space], pref, prefEnd)
		it       *Cursor
	)

	switch space {
	case 0:
		it, err = tx.ScanPrefix(pref)
	default:
		it, err = v1TxBucket(tx, space).ScanPrefix(pref)
	}
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, it.Close())
	}()

	for i, exp := range expected {
		var k, v = it.Next()
		if k == nil {
			return fmt.Errorf("tx ScanPrefix ended at %d/%d (err=%v)", i, len(expected), it.Err())
		}

		if !bytes.Equal(k, exp.key) || !bytes.Equal(v, exp.val) {
			return fmt.Errorf("tx ScanPrefix mismatch at %d", i)
		}
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
		return fmt.Errorf("tx ScanPrefix extra entry or err=%v", it.Err())
	}

	return nil
}

func verifyTxScanBuckets(tx *Tx, staged v1Oracle, space int) (err error) {
	var (
		want = staged.childBuckets(fuzzV1Spaces[space])
		got  []string
	)

	switch space {
	case 0:
		err = tx.ScanBuckets(func(name string, _ *TxBucket) error {
			got = append(got, name)
			return nil
		})
	default:
		err = v1TxBucket(tx, space).ScanBuckets(func(name string, _ *TxBucket) error {
			got = append(got, name)
			return nil
		})
	}
	if err != nil {
		return err
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("tx ScanBuckets(%v) = %q, want %q", fuzzV1Spaces[space], got, want)
	}

	return nil
}

func verifyTxSeek(tx *Tx, staged v1Oracle, space int, stream *fuzzStream) (err error) {
	var (
		start, end = pickScanBounds(stream, fuzzV1Keys)
		want       = expectedScanEntries(staged.raw[space], start, end)
		it         *Cursor
	)

	switch space {
	case 0:
		it, err = tx.Scan(start, end)
	default:
		it, err = v1TxBucket(tx, space).Scan(start, end)
	}
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, it.Close())
	}()

	// Perform 3 seeks (including potential backward seeks and out-of-range targets).
	for range 3 {
		var target = pickV1Key(stream)
		if end != nil && bytes.Compare(target, end) >= 0 {
			// Seeking >= end exhausts and closes the cursor; stop further seeks on this instance.
			if k, _ := it.Seek(target); k != nil || it.Err() != nil {
				return fmt.Errorf("tx Seek(>=end) unexpected hit or err=%v", it.Err())
			}

			return nil
		}

		var idx = -1
		for i, exp := range want {
			if bytes.Compare(exp.key, target) >= 0 {
				idx = i
				break
			}
		}

		var k, _ = it.Seek(target)
		var ok = k != nil
		if idx < 0 {
			if ok || it.Err() != nil {
				return fmt.Errorf("tx Seek(%x) expected nil, got ok=%v err=%v", target, ok, it.Err())
			}

			// Cursor stops on exhaustion; return cleanly.
			return nil
		}

		if !ok {
			return fmt.Errorf("tx Seek(%x) = nil (err=%v), want %x", target, it.Err(), want[idx].key)
		}
		if !bytes.Equal(it.Key(), want[idx].key) || !bytes.Equal(it.Value(), want[idx].val) {
			return fmt.Errorf("tx Seek(%x) mismatch", target)
		}
	}

	return nil
}

func verifyV1PointRead(t *testing.T, s *Store, oracle v1Oracle, space int, key []byte, step int) {
	t.Helper()
	var (
		want, live = oracle.raw[space][string(key)]
		got, err   = v1Get(s, space, key)
	)

	if !live {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("step %d Get(absent space=%d) = %v, want ErrNotFound", step, space, err)
		}
		var dummy testRecord
		if gvErr := v1GetValue(s, space, key, &dummy); !errors.Is(gvErr, ErrNotFound) {
			t.Fatalf("step %d GetValue(absent space=%d) = %v, want ErrNotFound", step, space, gvErr)
		}
		return
	}

	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("step %d Get(space=%d) = (len=%d, %v), want len=%d", step, space, len(got), err, len(want))
	}

	if wantRec, isTyped := oracle.typed[space][string(key)]; isTyped {
		var decoded testRecord
		if gvErr := v1GetValue(s, space, key, &decoded); gvErr != nil || !decoded.equal(wantRec) {
			t.Fatalf("step %d GetValue(space=%d) = (%+v, %v), want %+v", step, space, decoded, gvErr, wantRec)
		}
	}
}

func verifyV1ScanAndSeek(t *testing.T, s *Store, oracle v1Oracle, space int, stream *fuzzStream, step int) {
	t.Helper()
	var (
		start, end = pickScanBounds(stream, fuzzV1Keys)
		want       = expectedScanEntries(oracle.raw[space], start, end)
		it         *Cursor
		err        error
	)

	if it, err = v1Scan(s, space, start, end); err != nil {
		t.Fatalf("step %d Scan(space=%d): %v", step, space, err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Errorf("step %d close cursor: %v", step, closeErr)
		}
	}()

	for i, exp := range want {
		var k, v = it.Next()
		if k == nil {
			t.Fatalf("step %d Scan(space=%d) ended at %d/%d (err=%v)", step, space, i, len(want), it.Err())
		}

		if !bytes.Equal(k, exp.key) || !bytes.Equal(v, exp.val) {
			t.Fatalf("step %d Scan(space=%d) mismatch at %d", step, space, i)
		}

		if wantRec, isTyped := oracle.typed[space][string(exp.key)]; isTyped {
			var decoded testRecord
			if decErr := it.UnmarshalValue(&decoded); decErr != nil || !decoded.equal(wantRec) {
				t.Fatalf("step %d UnmarshalValue(space=%d) = (%+v, %v)", step, space, decoded, decErr)
			}
		}
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
		t.Fatalf("step %d Scan(space=%d) extra entry or err=%v", step, space, it.Err())
	}

	// Test Seek (including backward seek) on a fresh cursor when non-empty.
	if len(want) == 0 {
		return
	}

	var seekIt *Cursor
	if seekIt, err = v1Scan(s, space, start, end); err != nil {
		t.Fatalf("step %d Seek Scan(space=%d): %v", step, space, err)
	}
	defer func() {
		if closeErr := seekIt.Close(); closeErr != nil {
			t.Errorf("step %d close seek cursor: %v", step, closeErr)
		}
	}()

	var (
		hiIdx = len(want) - 1
		loIdx = 0
	)

	if k, _ := seekIt.Seek(want[hiIdx].key); k == nil || !bytes.Equal(seekIt.Key(), want[hiIdx].key) {
		t.Fatalf("step %d Seek(hi) failed: err=%v", step, seekIt.Err())
	}

	if k, _ := seekIt.Seek(want[loIdx].key); k == nil || !bytes.Equal(seekIt.Key(), want[loIdx].key) {
		t.Fatalf("step %d backward Seek(lo) failed: err=%v", step, seekIt.Err())
	}
}

func verifyV1ScanBuckets(t *testing.T, s *Store, oracle v1Oracle, space int, step int) {
	t.Helper()
	var (
		want = oracle.childBuckets(fuzzV1Spaces[space])
		got  []string
		err  error
	)

	switch space {
	case 0:
		err = s.ScanBuckets(func(name string, _ *Bucket) error {
			got = append(got, name)
			return nil
		})
	default:
		err = v1Bucket(s, space).ScanBuckets(func(name string, _ *Bucket) error {
			got = append(got, name)
			return nil
		})
	}
	if err != nil {
		t.Fatalf("step %d ScanBuckets(space=%d): %v", step, space, err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("step %d ScanBuckets(space=%d) = %q, want %q", step, space, got, want)
	}
}

func verifyV1AllSpaces(t *testing.T, s *Store, oracle v1Oracle, step int) {
	t.Helper()
	for space := range fuzzV1Spaces {
		verifyV1ScanBuckets(t, s, oracle, space, step)

		var want = expectedScanEntries(oracle.raw[space], nil, nil)
		it, err := v1Scan(s, space, nil, nil)
		if err != nil {
			t.Fatalf("step %d verifyAll Scan(space=%d): %v", step, space, err)
		}

		for i, exp := range want {
			if k, _ := it.Next(); k == nil {
				_ = it.Close()
				t.Fatalf("step %d verifyAll(space=%d) ended at %d/%d (err=%v)", step, space, i, len(want), it.Err())
			}

			if !bytes.Equal(it.Key(), exp.key) || !bytes.Equal(it.Value(), exp.val) {
				_ = it.Close()
				t.Fatalf("step %d verifyAll(space=%d) mismatch at %d", step, space, i)
			}
		}

		if k, _ := it.Next(); k != nil || it.Err() != nil {
			_ = it.Close()
			t.Fatalf("step %d verifyAll(space=%d) extra entry or err=%v", step, space, it.Err())
		}
		if err = it.Close(); err != nil {
			t.Fatalf("step %d verifyAll(space=%d) close: %v", step, space, err)
		}
	}
}

func addV1FuzzSeeds(f *testing.F) {
	// Seed 1: Nested buckets, PutValue/GetValue, ScanBuckets (including length-framed "zz"), Delete.
	f.Add([]byte{
		byte(fuzzV1Put), 1, 1, 2, 0x11,
		byte(fuzzV1PutValue), 2, 2, 0x22, 10, 0,
		byte(fuzzV1PutValue), 4, 3, 0x33, 40, 1,
		byte(fuzzV1Put), 7, 4, 3, 0x44,
		byte(fuzzV1ScanBuckets), 0,
		byte(fuzzV1ScanBuckets), 1,
		byte(fuzzV1GetAndValue), 2, 2,
		byte(fuzzV1GetAndValue), 4, 3,
		byte(fuzzV1Delete), 4, 3,
		byte(fuzzV1ScanBuckets), 2,
		byte(fuzzV1ScanBuckets), 1,
	})

	// Seed 2: Update RYOW commit and rollback with mixed Put, PutValue, Delete, Seek, ScanBuckets.
	f.Add([]byte{
		byte(fuzzV1Put), 0, 1, 2, 0x10,
		byte(fuzzV1PutValue), 1, 2, 0x20, 12, 0,
		byte(fuzzV1Update), 4, 0, 0, // commit
		0, 0, 2, 2, 0x30, // Put root key
		1, 2, 3, 0x40, 8, 0, // PutValue nested
		2, 1, 2, // Delete in bucket "a"
		3, 0, 2, 1, // verify point & scan in Tx
		1, 3, // Seek in bucket "a"
		byte(fuzzV1Update), 3, 0, 1, // rollback
		0, 0, 1, 3, 0x50,
		2, 0, 1,
		3, 1, 2, 1,
		0, 0, 2,
	})

	// Seed 3: Streaming Write (normal and aborted) across root and nested bucket + Compact + Reopen.
	f.Add([]byte{
		byte(fuzzV1Write), 0, 5, 4, 0x61, 1, 16, // normal 512B+ Write
		byte(fuzzV1Write), 2, 6, 5, 0x62, 0, 32, // aborted Write
		byte(fuzzV1Write), 4, 7, 3, 0x63, 1, 8, // normal 65B Write
		byte(fuzzV1ScanAndSeek), 0, 0, 0, 0,
		byte(fuzzV1Compact),
		byte(fuzzV1Reopen),
		byte(fuzzV1GetAndValue), 0, 5,
		byte(fuzzV1GetAndValue), 2, 6,
	})
}
