package kura

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"testing"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/valuelog"
)

type testRecord struct {
	ID      uint64
	Name    string
	Active  bool
	Payload []byte
}

func (r *testRecord) MarshalEnkodo(enc *enkodo.Encoder) (err error) {
	if err = enc.Uint64(r.ID); err != nil {
		return err
	}
	if err = enc.String(r.Name); err != nil {
		return err
	}
	if err = enc.Bool(r.Active); err != nil {
		return err
	}

	return enc.Bytes(r.Payload)
}

func (r *testRecord) UnmarshalEnkodo(dec *enkodo.Decoder) (err error) {
	if r.ID, err = dec.Uint64(); err != nil {
		return err
	}
	if r.Name, err = dec.String(); err != nil {
		return err
	}
	if r.Active, err = dec.Bool(); err != nil {
		return err
	}

	r.Payload = r.Payload[:0]
	return dec.Bytes(&r.Payload)
}

func (r testRecord) equal(other testRecord) (ok bool) {
	return r.ID == other.ID &&
		r.Name == other.Name &&
		r.Active == other.Active &&
		bytes.Equal(r.Payload, other.Payload)
}

type testFixedRecord struct {
	ID    uint64
	Score int64
	Flags uint32
}

func (r *testFixedRecord) MarshalEnkodo(enc *enkodo.Encoder) (err error) {
	if err = enc.Uint64(r.ID); err != nil {
		return err
	}
	if err = enc.Int64(r.Score); err != nil {
		return err
	}

	return enc.Uint32(r.Flags)
}

func (r *testFixedRecord) UnmarshalEnkodo(dec *enkodo.Decoder) (err error) {
	if r.ID, err = dec.Uint64(); err != nil {
		return err
	}
	if r.Score, err = dec.Int64(); err != nil {
		return err
	}

	r.Flags, err = dec.Uint32()
	return err
}

type errCodec struct {
	marshalErr   error
	unmarshalErr error
}

func (e errCodec) MarshalEnkodo(*enkodo.Encoder) (err error) {
	return e.marshalErr
}

func (e errCodec) UnmarshalEnkodo(*enkodo.Decoder) (err error) {
	return e.unmarshalErr
}

type codecFuncs struct {
	marshal   func(*enkodo.Encoder) error
	unmarshal func(*enkodo.Decoder) error
}

func (c codecFuncs) MarshalEnkodo(enc *enkodo.Encoder) (err error) {
	return c.marshal(enc)
}

func (c codecFuncs) UnmarshalEnkodo(dec *enkodo.Decoder) (err error) {
	return c.unmarshal(dec)
}

func Test_Enkodo_StoreRoundTrip(t *testing.T) {
	type testcase struct {
		name string
		key  []byte
		want testRecord
	}

	var tests = []testcase{
		{
			name: "inline record",
			key:  []byte("user:1"),
			want: testRecord{
				ID:      1,
				Name:    "alice",
				Active:  true,
				Payload: []byte("hello"),
			},
		},
		{
			name: "zero-value record",
			key:  []byte("user:0"),
			want: testRecord{},
		},
		{
			name: "external value-log record",
			key:  []byte("blob:ext"),
			want: testRecord{
				ID:      42,
				Name:    "external",
				Active:  true,
				Payload: bytes.Repeat([]byte("x"), valuelog.InlineLimit+256),
			},
		},
		{
			name: "oversized pooled writer drop",
			key:  []byte("blob:oversized"),
			want: testRecord{
				ID:      99,
				Name:    "huge",
				Active:  false,
				Payload: bytes.Repeat([]byte("z"), maxPooledEnkodoWriter+4096),
			},
		},
	}

	var s = openTestStore(t, t.TempDir())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				want = tt.want
				got  testRecord
			)

			if err := s.PutValue(tt.key, &want); err != nil {
				t.Fatalf("PutValue = %v", err)
			}
			if err := s.GetValue(tt.key, &got); err != nil {
				t.Fatalf("GetValue = %v", err)
			}
			if !got.equal(want) {
				t.Fatalf("GetValue = %+v, want %+v", got, want)
			}
		})
	}
}

func Test_Enkodo_BucketRoundTrip(t *testing.T) {
	var (
		s      = openTestStore(t, t.TempDir())
		users  = s.Bucket("users")
		nested = s.Bucket("tenant", "acme").Bucket("profiles")
		u1     = testRecord{ID: 1, Name: "alice", Active: true, Payload: []byte("a")}
		u2     = testRecord{ID: 2, Name: "bob", Active: false, Payload: bytes.Repeat([]byte("b"), valuelog.InlineLimit+128)}
	)

	if err := users.PutValue([]byte("alice"), &u1); err != nil {
		t.Fatalf("users.PutValue = %v", err)
	}
	if err := nested.PutValue([]byte("bob"), &u2); err != nil {
		t.Fatalf("nested.PutValue = %v", err)
	}

	var got testRecord
	if err := users.GetValue([]byte("alice"), &got); err != nil {
		t.Fatalf("users.GetValue = %v", err)
	}
	if !got.equal(u1) {
		t.Fatalf("users.GetValue = %+v, want %+v", got, u1)
	}

	got = testRecord{}
	if err := nested.GetValue([]byte("bob"), &got); err != nil {
		t.Fatalf("nested.GetValue = %v", err)
	}
	if !got.equal(u2) {
		t.Fatalf("nested.GetValue = %+v, want %+v", got, u2)
	}

	// Buckets remain isolated.
	if err := users.GetValue([]byte("bob"), &got); !errors.Is(err, ErrNotFound) {
		t.Fatalf("users.GetValue(bob) = %v, want ErrNotFound", err)
	}
}

func Test_Enkodo_BatchAndBatchBucketRoundTrip(t *testing.T) {
	var (
		s       = openTestStore(t, t.TempDir())
		b       = NewBatch()
		users   = s.Bucket("users")
		nested  = s.Bucket("org", "eng").Bucket("members")
		rootRec = testRecord{ID: 10, Name: "root", Active: true, Payload: []byte("r")}
		uRec    = testRecord{ID: 11, Name: "cara", Active: true, Payload: []byte("c")}
		nRec    = testRecord{ID: 12, Name: "dan", Active: false, Payload: bytes.Repeat([]byte("d"), valuelog.InlineLimit+64)}
	)

	if err := b.PutValue([]byte("root-key"), &rootRec); err != nil {
		t.Fatalf("Batch.PutValue = %v", err)
	}
	if err := b.Bucket("users").PutValue([]byte("cara"), &uRec); err != nil {
		t.Fatalf("BatchBucket.PutValue = %v", err)
	}
	if err := b.Bucket("org", "eng").Bucket("members").PutValue([]byte("dan"), &nRec); err != nil {
		t.Fatalf("nested BatchBucket.PutValue = %v", err)
	}
	if err := s.Apply(b); err != nil {
		t.Fatalf("Apply = %v", err)
	}

	var got testRecord
	if err := s.GetValue([]byte("root-key"), &got); err != nil {
		t.Fatalf("Store.GetValue = %v", err)
	}
	if !got.equal(rootRec) {
		t.Fatalf("Store.GetValue = %+v, want %+v", got, rootRec)
	}

	got = testRecord{}
	if err := users.GetValue([]byte("cara"), &got); err != nil {
		t.Fatalf("users.GetValue = %v", err)
	}
	if !got.equal(uRec) {
		t.Fatalf("users.GetValue = %+v, want %+v", got, uRec)
	}

	got = testRecord{}
	if err := nested.GetValue([]byte("dan"), &got); err != nil {
		t.Fatalf("nested.GetValue = %v", err)
	}
	if !got.equal(nRec) {
		t.Fatalf("nested.GetValue = %+v, want %+v", got, nRec)
	}

	// Verify Batch.Reset reuse works cleanly with PutValue.
	b.Reset()
	var updated = testRecord{ID: 13, Name: "root-v2", Active: false, Payload: []byte("r2")}
	if err := b.PutValue([]byte("root-key"), &updated); err != nil {
		t.Fatalf("Batch.PutValue after Reset = %v", err)
	}
	if err := s.Apply(b); err != nil {
		t.Fatalf("Apply after Reset = %v", err)
	}

	got = testRecord{}
	if err := s.GetValue([]byte("root-key"), &got); err != nil {
		t.Fatalf("Store.GetValue after Reset = %v", err)
	}
	if !got.equal(updated) {
		t.Fatalf("Store.GetValue after Reset = %+v, want %+v", got, updated)
	}
}

func Test_Enkodo_CursorUnmarshalValue(t *testing.T) {
	var (
		s      = openTestStore(t, t.TempDir())
		bucket = s.Bucket("items")
		want   = []testRecord{
			{ID: 1, Name: "one", Active: true, Payload: []byte("p1")},
			{ID: 2, Name: "two", Active: false, Payload: bytes.Repeat([]byte("p2"), valuelog.InlineLimit)},
			{ID: 3, Name: "three", Active: true, Payload: []byte("p3")},
		}
	)

	for i := range want {
		var key = []byte(fmt.Sprintf("k/%02d", i+1))
		if err := s.PutValue(key, &want[i]); err != nil {
			t.Fatalf("Store.PutValue(%s) = %v", key, err)
		}
		if err := bucket.PutValue(key, &want[i]); err != nil {
			t.Fatalf("Bucket.PutValue(%s) = %v", key, err)
		}
	}

	// Store.Scan
	var (
		it  *Cursor
		err error
	)

	if it, err = s.Scan([]byte("k/"), []byte("k/99")); err != nil {
		t.Fatalf("Store.Scan = %v", err)
	}
	defer func() {
		_ = it.Close()
	}()

	var idx int
	for k, _ := it.Next(); k != nil; k, _ = it.Next() {
		var got testRecord
		if err = it.UnmarshalValue(&got); err != nil {
			t.Fatalf("Store.Scan UnmarshalValue[%d] = %v", idx, err)
		}
		if !got.equal(want[idx]) {
			t.Fatalf("Store.Scan entry[%d] = %+v, want %+v", idx, got, want[idx])
		}
		idx++
	}

	if err = it.Err(); err != nil {
		t.Fatalf("Store.Scan Err = %v", err)
	}
	if idx != len(want) {
		t.Fatalf("Store.Scan count = %d, want %d", idx, len(want))
	}

	// Bucket.Scan
	var bit *Cursor
	if bit, err = bucket.Scan(nil, nil); err != nil {
		t.Fatalf("Bucket.Scan = %v", err)
	}
	defer func() {
		_ = bit.Close()
	}()

	idx = 0
	for k, _ := bit.Next(); k != nil; k, _ = bit.Next() {
		var got testRecord
		if err = bit.UnmarshalValue(&got); err != nil {
			t.Fatalf("Bucket.Scan UnmarshalValue[%d] = %v", idx, err)
		}
		if !got.equal(want[idx]) {
			t.Fatalf("Bucket.Scan entry[%d] = %+v, want %+v", idx, got, want[idx])
		}
		idx++
	}

	if err = bit.Err(); err != nil {
		t.Fatalf("Bucket.Scan Err = %v", err)
	}
	if idx != len(want) {
		t.Fatalf("Bucket.Scan count = %d, want %d", idx, len(want))
	}

	// Bucket.Scan + Seek
	var sit *Cursor
	if sit, err = bucket.Scan(nil, nil); err != nil {
		t.Fatalf("Bucket.Scan(seek) = %v", err)
	}
	defer func() {
		_ = sit.Close()
	}()

	if k, _ := sit.Seek([]byte("k/02")); k == nil {
		t.Fatalf("Seek(k/02) = nil, err = %v", sit.Err())
	}

	var got testRecord
	if err = sit.UnmarshalValue(&got); err != nil {
		t.Fatalf("Seek UnmarshalValue = %v", err)
	}
	if !got.equal(want[1]) {
		t.Fatalf("Seek UnmarshalValue = %+v, want %+v", got, want[1])
	}
}

func Test_Enkodo_Errors(t *testing.T) {
	var (
		s         = openTestStore(t, t.TempDir())
		bucket    = s.Bucket("err-bucket")
		batch     = NewBatch()
		rec       = testRecord{ID: 7, Name: "seven"}
		customErr = errors.New("custom codec failure")
	)

	// ErrNotFound on missing keys.
	if err := s.GetValue([]byte("missing"), &rec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Store.GetValue(missing) = %v, want ErrNotFound", err)
	}
	if err := bucket.GetValue([]byte("missing"), &rec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Bucket.GetValue(missing) = %v, want ErrNotFound", err)
	}

	// Nil Encodee / Decodee returns ErrNilValue.
	if err := s.PutValue([]byte("k"), nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("Store.PutValue(nil) = %v, want ErrNilValue", err)
	}
	if err := s.GetValue([]byte("k"), nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("Store.GetValue(nil) = %v, want ErrNilValue", err)
	}
	if err := bucket.PutValue([]byte("k"), nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("Bucket.PutValue(nil) = %v, want ErrNilValue", err)
	}
	if err := bucket.GetValue([]byte("k"), nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("Bucket.GetValue(nil) = %v, want ErrNilValue", err)
	}
	if err := batch.PutValue([]byte("k"), nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("Batch.PutValue(nil) = %v, want ErrNilValue", err)
	}
	if err := batch.Bucket("b").PutValue([]byte("k"), nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("BatchBucket.PutValue(nil) = %v, want ErrNilValue", err)
	}

	// Nil Batch and nil BatchBucket guards.
	var (
		nilBatch *Batch
		nilBB    *BatchBucket
	)

	if err := nilBatch.PutValue([]byte("k"), &rec); err != nil {
		t.Fatalf("nilBatch.PutValue = %v, want nil", err)
	}
	if err := nilBB.PutValue([]byte("k"), &rec); err != nil {
		t.Fatalf("nilBB.PutValue = %v, want nil", err)
	}
	if err := nilBatch.Bucket("b").PutValue([]byte("k"), &rec); err != nil {
		t.Fatalf("nilBatch.Bucket.PutValue = %v, want nil", err)
	}
	if err := nilBB.PutValue([]byte("k"), nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("nilBB.PutValue(nil) = %v, want ErrNilValue", err)
	}

	// Custom marshal errors propagate and do not mutate Batch.
	if err := s.PutValue([]byte("k"), errCodec{marshalErr: customErr}); !errors.Is(err, customErr) {
		t.Fatalf("Store.PutValue(marshalErr) = %v, want %v", err, customErr)
	}
	if err := bucket.PutValue([]byte("k"), errCodec{marshalErr: customErr}); !errors.Is(err, customErr) {
		t.Fatalf("Bucket.PutValue(marshalErr) = %v, want %v", err, customErr)
	}
	if err := batch.PutValue([]byte("k"), errCodec{marshalErr: customErr}); !errors.Is(err, customErr) {
		t.Fatalf("Batch.PutValue(marshalErr) = %v, want %v", err, customErr)
	}
	if err := batch.Bucket("b").PutValue([]byte("k"), errCodec{marshalErr: customErr}); !errors.Is(err, customErr) {
		t.Fatalf("BatchBucket.PutValue(marshalErr) = %v, want %v", err, customErr)
	}
	if batch.Len() != 0 {
		t.Fatalf("Batch.Len() after failed PutValue = %d, want 0", batch.Len())
	}

	// Custom unmarshal error propagates.
	if err := s.PutValue([]byte("good"), &rec); err != nil {
		t.Fatalf("Store.PutValue(good) = %v", err)
	}
	if err := bucket.PutValue([]byte("good"), &rec); err != nil {
		t.Fatalf("Bucket.PutValue(good) = %v", err)
	}
	if err := s.GetValue([]byte("good"), errCodec{unmarshalErr: customErr}); !errors.Is(err, customErr) {
		t.Fatalf("Store.GetValue(unmarshalErr) = %v, want %v", err, customErr)
	}
	if err := bucket.GetValue([]byte("good"), errCodec{unmarshalErr: customErr}); !errors.Is(err, customErr) {
		t.Fatalf("Bucket.GetValue(unmarshalErr) = %v, want %v", err, customErr)
	}

	// Corrupt / truncated bytes return decode errors.
	if err := s.Put([]byte("corrupt"), []byte{0xff, 0xff}); err != nil {
		t.Fatalf("Store.Put(corrupt) = %v", err)
	}
	if err := bucket.Put([]byte("corrupt"), []byte{0xff, 0xff}); err != nil {
		t.Fatalf("Bucket.Put(corrupt) = %v", err)
	}
	if err := s.GetValue([]byte("corrupt"), &rec); err == nil {
		t.Fatalf("Store.GetValue(corrupt) = nil, want decode error")
	}
	if err := bucket.GetValue([]byte("corrupt"), &rec); err == nil {
		t.Fatalf("Bucket.GetValue(corrupt) = nil, want decode error")
	}

	// Cursor.UnmarshalValue edge cases.
	var (
		nilIt *Cursor
		it    *Cursor
		err   error
	)

	if err = nilIt.UnmarshalValue(&rec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nil Cursor.UnmarshalValue = %v, want ErrNotFound", err)
	}
	if err = nilIt.UnmarshalValue(nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("nil Cursor.UnmarshalValue(nil) = %v, want ErrNilValue", err)
	}

	if it, err = s.Scan([]byte("corrupt"), []byte("corrupt\x00")); err != nil {
		t.Fatalf("Scan(corrupt) = %v", err)
	}

	// Unpositioned before Next.
	if err = it.UnmarshalValue(&rec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unpositioned UnmarshalValue = %v, want ErrNotFound", err)
	}
	if err = it.UnmarshalValue(nil); !errors.Is(err, ErrNilValue) {
		t.Fatalf("unpositioned UnmarshalValue(nil) = %v, want ErrNilValue", err)
	}

	// Positioned on corrupt entry.
	if k, _ := it.Next(); k == nil {
		t.Fatalf("Scan(corrupt).Next() = nil, err = %v", it.Err())
	}

	if err = it.UnmarshalValue(&rec); err == nil {
		t.Fatalf("corrupt Cursor.UnmarshalValue = nil, want decode error")
	}

	// Exhausted after Next returns (nil, nil).
	if k, _ := it.Next(); k != nil {
		t.Fatalf("expected exhausted cursor")
	}

	if err = it.UnmarshalValue(&rec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exhausted UnmarshalValue = %v, want ErrNotFound", err)
	}

	if err = it.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}

	// Closed cursor.
	var cit *Cursor
	if cit, err = s.Scan([]byte("good"), []byte("good\x00")); err != nil {
		t.Fatalf("Scan(good) = %v", err)
	}

	if k, _ := cit.Next(); k == nil {
		t.Fatalf("Scan(good).Next() = nil")
	}
	if err = cit.Close(); err != nil {
		t.Fatalf("cit.Close = %v", err)
	}
	if err = cit.UnmarshalValue(&rec); !errors.Is(err, ErrNotFound) {
		t.Fatalf("closed UnmarshalValue = %v, want ErrNotFound", err)
	}

	// Errored cursor propagates its error.
	var errIt = &Cursor{err: customErr}
	if err = errIt.UnmarshalValue(&rec); !errors.Is(err, customErr) {
		t.Fatalf("errored Cursor.UnmarshalValue = %v, want %v", err, customErr)
	}

	// Nil/unbacked Bucket returns ErrClosed.
	var (
		nilBucket      *Bucket
		unbackedBucket = &Bucket{}
	)

	if err = nilBucket.PutValue([]byte("k"), &rec); !errors.Is(err, ErrClosed) {
		t.Fatalf("nilBucket.PutValue = %v, want ErrClosed", err)
	}
	if err = nilBucket.GetValue([]byte("k"), &rec); !errors.Is(err, ErrClosed) {
		t.Fatalf("nilBucket.GetValue = %v, want ErrClosed", err)
	}
	if err = unbackedBucket.PutValue([]byte("k"), &rec); !errors.Is(err, ErrClosed) {
		t.Fatalf("unbackedBucket.PutValue = %v, want ErrClosed", err)
	}
	if err = unbackedBucket.GetValue([]byte("k"), &rec); !errors.Is(err, ErrClosed) {
		t.Fatalf("unbackedBucket.GetValue = %v, want ErrClosed", err)
	}

	// Closed store returns ErrClosed.
	if err = s.Close(); err != nil {
		t.Fatalf("Store.Close = %v", err)
	}
	if err = s.PutValue([]byte("k"), &rec); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Store.PutValue = %v, want ErrClosed", err)
	}
	if err = s.GetValue([]byte("k"), &rec); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Store.GetValue = %v, want ErrClosed", err)
	}
	if err = bucket.PutValue([]byte("k"), &rec); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Bucket.PutValue = %v, want ErrClosed", err)
	}
	if err = bucket.GetValue([]byte("k"), &rec); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed Bucket.GetValue = %v, want ErrClosed", err)
	}
}

func Test_Enkodo_SentinelErrors(t *testing.T) {
	t.Run("encode sentinels", func(t *testing.T) {
		type testcase struct {
			name string
			val  enkodo.Encodee
			want error
		}

		var (
			s      = openTestStore(t, t.TempDir())
			bucket = s.Bucket("sentinel-enc")
			tests  = []testcase{
				{
					name: "nil encodee returns kura ErrNilValue",
					val:  nil,
					want: ErrNilValue,
				},
				{
					name: "nested nil encodee returns enkodo ErrNilValue",
					val: codecFuncs{
						marshal: func(enc *enkodo.Encoder) error {
							return enc.Encode(nil)
						},
					},
					want: enkodo.ErrNilValue,
				},
				{
					name: "nil writer WriteTo returns enkodo ErrNilWriter",
					val: codecFuncs{
						marshal: func(enc *enkodo.Encoder) error {
							var w = enkodo.NewWriter(nil)
							if err := enc.Uint64(42); err != nil {
								return err
							}

							_, err := w.WriteTo(nil)
							return err
						},
					},
					want: enkodo.ErrNilWriter,
				},
			}
		)

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var (
					key   = []byte("enc-key")
					batch = NewBatch()
					err   error
				)

				if err = s.PutValue(key, tt.val); !errors.Is(err, tt.want) {
					t.Fatalf("Store.PutValue = %v, want %v", err, tt.want)
				}
				if err = bucket.PutValue(key, tt.val); !errors.Is(err, tt.want) {
					t.Fatalf("Bucket.PutValue = %v, want %v", err, tt.want)
				}
				if err = batch.PutValue(key, tt.val); !errors.Is(err, tt.want) {
					t.Fatalf("Batch.PutValue = %v, want %v", err, tt.want)
				}
				if err = batch.Bucket("sentinel-enc").PutValue(key, tt.val); !errors.Is(err, tt.want) {
					t.Fatalf("BatchBucket.PutValue = %v, want %v", err, tt.want)
				}
				if batch.Len() != 0 {
					t.Fatalf("Batch.Len() = %d, want 0", batch.Len())
				}

				err = s.Update(func(tx *Tx) error {
					if txErr := tx.PutValue(key, tt.val); !errors.Is(txErr, tt.want) {
						return fmt.Errorf("Tx.PutValue = %v, want %v", txErr, tt.want)
					}
					if txErr := tx.Bucket("sentinel-enc").PutValue(key, tt.val); !errors.Is(txErr, tt.want) {
						return fmt.Errorf("TxBucket.PutValue = %v, want %v", txErr, tt.want)
					}

					return nil
				})
				if err != nil {
					t.Fatal(err)
				}

				if _, err = s.Get(key); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Store.Get after failed PutValue = %v, want ErrNotFound", err)
				}
				if _, err = bucket.Get(key); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Bucket.Get after failed PutValue = %v, want ErrNotFound", err)
				}
			})
		}
	})

	t.Run("decode sentinels", func(t *testing.T) {
		type testcase struct {
			name string
			raw  []byte
			dst  enkodo.Decodee
			want error
		}

		var (
			uint64Overflow, marshalUintErr = enkodo.Marshal(codecFuncs{
				marshal: func(enc *enkodo.Encoder) error {
					return enc.Uint64(uint64(math.MaxUint32) + 1)
				},
			})
			negLength, marshalNegErr = enkodo.Marshal(codecFuncs{
				marshal: func(enc *enkodo.Encoder) error {
					return enc.Int64(-1)
				},
			})
		)

		if marshalUintErr != nil {
			t.Fatalf("Marshal(uint64Overflow) = %v", marshalUintErr)
		}
		if marshalNegErr != nil {
			t.Fatalf("Marshal(negLength) = %v", marshalNegErr)
		}

		var tests = []testcase{
			{
				name: "nil decodee returns kura ErrNilValue",
				raw:  []byte{0x01},
				dst:  nil,
				want: ErrNilValue,
			},
			{
				name: "nil slice pointer returns enkodo ErrNilTarget",
				raw:  []byte{0x01, 'a'},
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						return dec.Bytes(nil)
					},
				},
				want: enkodo.ErrNilTarget,
			},
			{
				name: "nested nil decodee returns enkodo ErrNilTarget",
				raw:  []byte{0x01},
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						return dec.Decode(nil)
					},
				},
				want: enkodo.ErrNilTarget,
			},
			{
				name: "uint16 overflow returns enkodo ErrOverflow",
				raw:  uint64Overflow,
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						_, err := dec.Uint16()
						return err
					},
				},
				want: enkodo.ErrOverflow,
			},
			{
				name: "int32 overflow returns enkodo ErrOverflow",
				raw:  uint64Overflow,
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						_, err := dec.Int32()
						return err
					},
				},
				want: enkodo.ErrOverflow,
			},
			{
				name: "float32 overflow returns enkodo ErrOverflow",
				raw:  uint64Overflow,
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						_, err := dec.Float32()
						return err
					},
				},
				want: enkodo.ErrOverflow,
			},
			{
				name: "negative bytes length returns enkodo ErrInvalidLength",
				raw:  negLength,
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						var bs []byte
						return dec.Bytes(&bs)
					},
				},
				want: enkodo.ErrInvalidLength,
			},
			{
				name: "truncated varint returns io ErrUnexpectedEOF",
				raw:  []byte{0xff, 0xff},
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						_, err := dec.Uint64()
						return err
					},
				},
				want: io.ErrUnexpectedEOF,
			},
			{
				name: "truncated string payload returns io ErrUnexpectedEOF",
				raw:  []byte{0x05, 'a', 'b'},
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						_, err := dec.String()
						return err
					},
				},
				want: io.ErrUnexpectedEOF,
			},
			{
				name: "truncated bytes payload returns io ErrUnexpectedEOF",
				raw:  []byte{0x04, 0x01},
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						var bs []byte
						return dec.Bytes(&bs)
					},
				},
				want: io.ErrUnexpectedEOF,
			},
			{
				name: "empty payload returns io EOF",
				raw:  []byte{},
				dst: codecFuncs{
					unmarshal: func(dec *enkodo.Decoder) error {
						_, err := dec.Uint64()
						return err
					},
				},
				want: io.EOF,
			},
		}

		for i, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var (
					s      = openTestStore(t, t.TempDir())
					bucket = s.Bucket("sentinel-dec")
					key    = []byte(fmt.Sprintf("dec-%02d", i))
					ryow   = []byte("ryow-key")
					err    error
				)

				if err = s.Put(key, tt.raw); err != nil {
					t.Fatalf("Store.Put = %v", err)
				}
				if err = bucket.Put(key, tt.raw); err != nil {
					t.Fatalf("Bucket.Put = %v", err)
				}

				if err = s.GetValue(key, tt.dst); !errors.Is(err, tt.want) {
					t.Fatalf("Store.GetValue = %v, want %v", err, tt.want)
				}
				if err = bucket.GetValue(key, tt.dst); !errors.Is(err, tt.want) {
					t.Fatalf("Bucket.GetValue = %v, want %v", err, tt.want)
				}

				// Committed reads and RYOW reads inside a transaction.
				err = s.Update(func(tx *Tx) error {
					var tb = tx.Bucket("sentinel-dec")
					if txErr := tx.GetValue(key, tt.dst); !errors.Is(txErr, tt.want) {
						return fmt.Errorf("Tx.GetValue(committed) = %v, want %v", txErr, tt.want)
					}
					if txErr := tb.GetValue(key, tt.dst); !errors.Is(txErr, tt.want) {
						return fmt.Errorf("TxBucket.GetValue(committed) = %v, want %v", txErr, tt.want)
					}
					if txErr := tx.Put(ryow, tt.raw); txErr != nil {
						return fmt.Errorf("Tx.Put(ryow) = %v", txErr)
					}
					if txErr := tb.Put(ryow, tt.raw); txErr != nil {
						return fmt.Errorf("TxBucket.Put(ryow) = %v", txErr)
					}
					if txErr := tx.GetValue(ryow, tt.dst); !errors.Is(txErr, tt.want) {
						return fmt.Errorf("Tx.GetValue(ryow) = %v, want %v", txErr, tt.want)
					}
					if txErr := tb.GetValue(ryow, tt.dst); !errors.Is(txErr, tt.want) {
						return fmt.Errorf("TxBucket.GetValue(ryow) = %v, want %v", txErr, tt.want)
					}

					return nil
				})
				if err != nil {
					t.Fatal(err)
				}

				// Cursor.UnmarshalValue on committed store scan.
				var it *Cursor
				if it, err = s.Scan(key, append(bytes.Clone(key), 0x00)); err != nil {
					t.Fatalf("Store.Scan = %v", err)
				}
				defer func() {
					_ = it.Close()
				}()

				if k, _ := it.Next(); k == nil {
					t.Fatalf("Cursor.Next() = nil, err = %v", it.Err())
				}

				if err = it.UnmarshalValue(tt.dst); !errors.Is(err, tt.want) {
					t.Fatalf("Cursor.UnmarshalValue = %v, want %v", err, tt.want)
				}
			})
		}
	})
}

func Test_Enkodo_ConcurrentPoolSafety(t *testing.T) {
	var (
		s          = openTestStoreWithOptions(t, t.TempDir(), Options{SyncMode: SyncNone})
		bucket     = s.Bucket("concurrent")
		workers    = 8
		iterations = 40
		wg         sync.WaitGroup
		errCh      = make(chan error, workers*2)
	)

	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()

			var batch = NewBatch()
			for i := range iterations {
				var (
					id   = uint64(workerID*1000 + i)
					key  = []byte(fmt.Sprintf("w/%02d/%04d", workerID, i))
					want = testRecord{
						ID:      id,
						Name:    fmt.Sprintf("worker-%d-iter-%d", workerID, i),
						Active:  i%2 == 0,
						Payload: bytes.Repeat([]byte{byte(workerID + 1)}, (i%5+1)*32),
					}
					got testRecord
				)

				if err := s.PutValue(key, &want); err != nil {
					errCh <- fmt.Errorf("Store.PutValue(%s): %w", key, err)
					return
				}
				if err := s.GetValue(key, &got); err != nil {
					errCh <- fmt.Errorf("Store.GetValue(%s): %w", key, err)
					return
				}
				if !got.equal(want) {
					errCh <- fmt.Errorf("Store.GetValue(%s) = %+v, want %+v", key, got, want)
					return
				}

				batch.Reset()
				if err := batch.Bucket("concurrent").PutValue(key, &want); err != nil {
					errCh <- fmt.Errorf("BatchBucket.PutValue(%s): %w", key, err)
					return
				}
				if err := s.Apply(batch); err != nil {
					errCh <- fmt.Errorf("Apply(%s): %w", key, err)
					return
				}

				got = testRecord{}
				if err := bucket.GetValue(key, &got); err != nil {
					errCh <- fmt.Errorf("Bucket.GetValue(%s): %w", key, err)
					return
				}
				if !got.equal(want) {
					errCh <- fmt.Errorf("Bucket.GetValue(%s) = %+v, want %+v", key, got, want)
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
}

func openEnkodoBenchStore(b *testing.B) (s *Store) {
	b.Helper()

	var err error
	if s, err = NewStoreWithOptions(b.TempDir(), Options{SyncMode: SyncNone}); err != nil {
		b.Fatalf("NewStoreWithOptions = %v", err)
	}
	b.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			b.Fatalf("Close = %v", closeErr)
		}
	})

	return s
}

func Benchmark_Enkodo_StorePutValue(b *testing.B) {
	var (
		s   = openEnkodoBenchStore(b)
		key = []byte("bench:put")
		rec = testFixedRecord{ID: 1, Score: 42, Flags: 7}
	)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec.ID = uint64(i)
		if err := s.PutValue(key, &rec); err != nil {
			b.Fatalf("PutValue = %v", err)
		}
	}
}

func Benchmark_Enkodo_StoreGetValue(b *testing.B) {
	var (
		s   = openEnkodoBenchStore(b)
		key = []byte("bench:get")
		src = testFixedRecord{ID: 7, Score: 99, Flags: 3}
		dst testFixedRecord
	)

	if err := s.PutValue(key, &src); err != nil {
		b.Fatalf("PutValue = %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.GetValue(key, &dst); err != nil {
			b.Fatalf("GetValue = %v", err)
		}
	}
}

func Benchmark_Enkodo_BucketGetValue(b *testing.B) {
	var (
		s      = openEnkodoBenchStore(b)
		bucket = s.Bucket("users", "active")
		key    = []byte("bench:get")
		src    = testFixedRecord{ID: 7, Score: 99, Flags: 3}
		dst    testFixedRecord
	)

	if err := bucket.PutValue(key, &src); err != nil {
		b.Fatalf("PutValue = %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := bucket.GetValue(key, &dst); err != nil {
			b.Fatalf("GetValue = %v", err)
		}
	}
}

func Benchmark_Enkodo_CursorUnmarshalValue(b *testing.B) {
	var (
		s   = openEnkodoBenchStore(b)
		key = []byte("bench:iter")
		src = testFixedRecord{ID: 7, Score: 99, Flags: 3}
		dst testFixedRecord
		it  *Cursor
		err error
	)

	if err = s.PutValue(key, &src); err != nil {
		b.Fatalf("PutValue = %v", err)
	}
	if it, err = s.Scan(nil, nil); err != nil {
		b.Fatalf("Scan = %v", err)
	}
	defer func() {
		_ = it.Close()
	}()

	if k, _ := it.Next(); k == nil {
		b.Fatalf("Next = nil, err = %v", it.Err())
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err = it.UnmarshalValue(&dst); err != nil {
			b.Fatalf("UnmarshalValue = %v", err)
		}
	}
}
