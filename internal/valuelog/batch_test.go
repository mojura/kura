package valuelog

import (
	"bytes"
	"errors"
	"math"
	"os"
	"testing"
)

func Test_Batch_AppendRecords(t *testing.T) {
	var (
		log    = openTestLog(t)
		direct = openTestLog(t)
		batch  = MakeBatch(log)
	)

	const smallRecord = HeaderSize + 1 + 512
	var tests = []struct {
		key     string
		length  int
		written uint64
	}{
		{key: "a", length: 512},
		{key: "b", length: maxBatchBytes - smallRecord - HeaderSize - 1},
		{key: "c", length: 512, written: maxBatchBytes},
		{key: "d", length: maxBatchBytes, written: 2*maxBatchBytes + smallRecord + HeaderSize + 1},
		{key: "e", length: 512, written: 2*maxBatchBytes + smallRecord + HeaderSize + 1},
	}

	if err := batch.Flush(); err != nil || log.Size() != 0 {
		t.Fatalf("empty batch flush: size=%d, err=%v", log.Size(), err)
	}
	var refs = make([]Ref, len(tests))
	for i, tt := range tests {
		var key = []byte(tt.key)
		var value = bytes.Repeat(key, tt.length)
		want, err := direct.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}
		if refs[i], err = batch.Append(key, value); err != nil || refs[i] != want {
			t.Fatalf("append %q: ref=%+v, want %+v, err=%v", key, refs[i], want, err)
		}
		if size := log.Size(); size != tt.written || cap(batch.records) > maxBatchBytes {
			t.Fatalf("append %q: size=%d, want %d, capacity=%d", key, size, tt.written, cap(batch.records))
		}
		clear(key)
		clear(value)
	}

	var err error
	if _, err = log.Read([]byte("e"), refs[len(refs)-1], true); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("read of staged record: %v", err)
	}
	if err = batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = batch.Flush(); err != nil || log.Size() != direct.Size() {
		t.Fatalf("repeated flush: size=%d, want %d, err=%v", log.Size(), direct.Size(), err)
	}

	var got, want []byte
	if got, err = os.ReadFile(log.file.Name()); err != nil {
		t.Fatal(err)
	}
	if want, err = os.ReadFile(direct.file.Name()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("batched bytes differ from individual records")
	}
}

func Test_Batch_ResetReusesBuffer(t *testing.T) {
	var (
		first  = openTestLog(t)
		second = openTestLog(t)
		batch  = MakeBatch(first)
		key    = []byte("k")
		large  = bytes.Repeat([]byte("a"), 4096)
		small  = bytes.Repeat([]byte("b"), 512)
	)

	if _, err := batch.Append(key, large); err != nil {
		t.Fatal(err)
	}
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}

	var (
		firstSize = first.Size()
		wantCap   = cap(batch.records)
		wantPtr   = &batch.records[:1][0]
	)

	if _, err := batch.Append(key, small); err != nil {
		t.Fatal(err)
	}
	batch.Reset(second)
	if first.Size() != firstSize || len(batch.records) != 0 {
		t.Fatalf("reset leaked staged bytes: firstSize=%d, len=%d", first.Size(), len(batch.records))
	}

	var (
		ref Ref
		err error
	)

	if ref, err = batch.Append(key, small); err != nil {
		t.Fatal(err)
	}
	if err = batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if cap(batch.records) != wantCap || &batch.records[:1][0] != wantPtr {
		t.Fatalf("reset did not reuse buffer: cap=%d (want %d)", cap(batch.records), wantCap)
	}

	var got []byte
	if got, err = second.Read(key, ref, true); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, small) {
		t.Fatalf("read after reset mismatch: got %d bytes, want %d", len(got), len(small))
	}

	batch.Reset(nil)
	if batch.log != nil || len(batch.records) != 0 || cap(batch.records) != wantCap {
		t.Fatalf("reset(nil) left unexpected state: log=%v, len=%d, cap=%d", batch.log, len(batch.records), cap(batch.records))
	}
}

func Test_Batch_LargeBatchMultiFlush(t *testing.T) {
	var (
		log     = openTestLog(t)
		direct  = openTestLog(t)
		batch   = MakeBatch(log)
		value   = bytes.Repeat([]byte("v"), 1024)
		key     = []byte("0000")
		flushes int
		last    uint64
	)

	for i := 0; i < 4096; i++ {
		key[0] = byte('a' + (i>>12)&0x0f)
		key[1] = byte('a' + (i>>8)&0x0f)
		key[2] = byte('a' + (i>>4)&0x0f)
		key[3] = byte('a' + i&0x0f)

		want, err := direct.Append(key, value)
		if err != nil {
			t.Fatal(err)
		}
		got, err := batch.Append(key, value)
		if err != nil || got != want {
			t.Fatalf("append %d: ref=%+v, want %+v, err=%v", i, got, want, err)
		}
		if size := log.Size(); size != last {
			flushes++
			last = size
		}
	}

	if flushes != 1 {
		t.Fatalf("mid-batch flushes = %d, want 1", flushes)
	}
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if log.Size() != direct.Size() {
		t.Fatalf("final size = %d, want %d", log.Size(), direct.Size())
	}

	var (
		got  []byte
		want []byte
		err  error
	)

	if got, err = os.ReadFile(log.file.Name()); err != nil {
		t.Fatal(err)
	}
	if want, err = os.ReadFile(direct.file.Name()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("large batch bytes differ from direct appends")
	}
}

func Test_Batch_AppendErrors(t *testing.T) {
	type testcase struct {
		name  string
		key   []byte
		value []byte
	}

	var tests = []testcase{
		{
			name:  "value at InlineLimit",
			key:   []byte("k"),
			value: bytes.Repeat([]byte("v"), InlineLimit),
		},
		{
			name:  "empty value",
			key:   []byte("k"),
			value: nil,
		},
		{
			name:  "oversized key",
			key:   make([]byte, math.MaxUint16+1),
			value: bytes.Repeat([]byte("v"), InlineLimit+1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				v     = openTestLog(t)
				batch = MakeBatch(v)
			)

			if _, err := batch.Append(tt.key, tt.value); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("Batch.Append = %v, want %v", err, ErrInvalidRecord)
			}
			if len(batch.records) != 0 || v.Size() != 0 {
				t.Fatalf("failed Append mutated state: staged=%d, size=%d", len(batch.records), v.Size())
			}
		})
	}

	t.Run("mid-batch flush error propagates", func(t *testing.T) {
		var (
			v        = openTestLog(t)
			batch    = MakeBatch(v)
			errWrite = errors.New("injected batch write failure")
		)

		if _, err := batch.Append([]byte("first"), bytes.Repeat([]byte("a"), 512)); err != nil {
			t.Fatal(err)
		}

		v.SetFaultHooks(func(uint64, []byte) (int, error) {
			return 0, errWrite
		}, nil)

		if _, err := batch.Append([]byte("second"), bytes.Repeat([]byte("b"), maxBatchBytes)); !errors.Is(err, errWrite) {
			t.Fatalf("Batch.Append flush error = %v, want %v", err, errWrite)
		}
	})
}
