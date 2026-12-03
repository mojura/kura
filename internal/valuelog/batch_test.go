package valuelog

import (
	"bytes"
	"errors"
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
