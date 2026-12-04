package kura

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/mojura/kura/internal/tree"
)

func Test_deltaLog_Coalesced(t *testing.T) {
	var d deltaLog
	d.start()
	if got := d.coalesced(); len(got) != 0 {
		t.Fatalf("empty coalesced len = %d, want 0", len(got))
	}

	var (
		kA = []byte("alpha")
		kB = []byte("beta")
		kC = []byte("gamma")
		v1 = []byte("v1")
		v2 = []byte("v2")
		v3 = []byte("v3")
	)

	d.recordBatch([]writeRequest{
		{mutations: []tree.Mutation{
			{Key: kB, Value: v1},
			{Key: kA, Value: v1},
		}},
		{mutations: []tree.Mutation{
			{Key: kB, Value: v2},
			{Key: kA, Remove: true},
			{Key: kC, Value: v3},
			{Key: kC, Remove: true},
			{Key: kC, Value: v2},
		}},
	})

	// Mutate caller buffers to verify deltaLog owns cloned copies.
	kA[0], kB[0], kC[0] = 'x', 'x', 'x'
	v1[0], v2[0], v3[0] = 'z', 'z', 'z'

	var got = d.coalesced()
	if len(got) != 3 {
		t.Fatalf("coalesced len = %d, want 3", len(got))
	}
	if !bytes.Equal(got[0].Key, []byte("alpha")) || !got[0].Remove {
		t.Fatalf("entry 0 = %+v, want remove alpha", got[0])
	}
	if !bytes.Equal(got[1].Key, []byte("beta")) || got[1].Remove || !bytes.Equal(got[1].Value, []byte("v2")) {
		t.Fatalf("entry 1 = %+v, want put beta=v2", got[1])
	}
	if !bytes.Equal(got[2].Key, []byte("gamma")) || got[2].Remove || !bytes.Equal(got[2].Value, []byte("v2")) {
		t.Fatalf("entry 2 = %+v, want put gamma=v2", got[2])
	}

	d.stop()
	if d.active || d.len() != 0 {
		t.Fatalf("after stop: active=%v, len=%d", d.active, d.len())
	}
}

func Test_deltaLog_StopReleasesOversizedBuffers(t *testing.T) {
	t.Run("oversized value payload releases buf and metadata", func(t *testing.T) {
		var d deltaLog
		d.start()
		var big = bytes.Repeat([]byte{'a'}, maxRetainedDeltaBytes+1024)
		d.recordBatch([]writeRequest{
			{mutations: []tree.Mutation{{Key: []byte("big"), Value: big}}},
		})
		_ = d.coalesced()
		d.stop()

		if d.active || d.len() != 0 || cap(d.buf) != 0 || cap(d.entries) != 0 || cap(d.muts) != 0 || cap(d.order) != 0 {
			t.Fatalf("oversized buf not released: active=%t len=%d caps=(%d,%d,%d,%d)",
				d.active, d.len(), cap(d.buf), cap(d.entries), cap(d.muts), cap(d.order))
		}
	})

	t.Run("many small deletes release metadata slices", func(t *testing.T) {
		var d deltaLog
		d.start()
		var muts = make([]tree.Mutation, maxRetainedDeltaEntries+256)
		for i := range muts {
			muts[i] = tree.Mutation{Key: []byte("k"), Remove: true}
		}

		d.recordBatch([]writeRequest{{mutations: muts}})
		if cap(d.buf) > maxRetainedDeltaBytes {
			t.Fatalf("unexpectedly large buf cap=%d, want <= %d", cap(d.buf), maxRetainedDeltaBytes)
		}

		var got = d.coalesced()
		if len(got) != 1 || !got[0].Remove {
			t.Fatalf("coalesced = %+v, want single remove tombstone", got)
		}

		d.stop()
		if d.active || d.len() != 0 || cap(d.buf) != 0 || cap(d.entries) != 0 || cap(d.muts) != 0 || cap(d.order) != 0 {
			t.Fatalf("oversized metadata not released: active=%t len=%d caps=(%d,%d,%d,%d)",
				d.active, d.len(), cap(d.buf), cap(d.entries), cap(d.muts), cap(d.order))
		}
	})
}

func Test_deltaLog_CoalescedEdgeCases(t *testing.T) {
	var d deltaLog
	d.start()

	// Single entry path (n == 1).
	d.recordBatch([]writeRequest{{mutations: []tree.Mutation{{Key: nil, Value: nil}}}})
	var single = d.coalesced()
	if len(single) != 1 || len(single[0].Key) != 0 || len(single[0].Value) != 0 || single[0].Remove {
		t.Fatalf("single empty entry = %+v", single)
	}
	d.stop()

	// Multi-entry coalescing with empty key, tombstones, re-inserts, and 512 out-of-order keys.
	d.start()
	var reqs []writeRequest
	reqs = append(reqs, writeRequest{mutations: []tree.Mutation{
		{Key: []byte{}, Value: []byte("empty-v1")},
		{Key: []byte("put-del"), Value: []byte("v1")},
		{Key: []byte("put-del"), Value: []byte("v2")},
		{Key: []byte("put-del"), Remove: true},
		{Key: []byte("del-put"), Remove: true},
		{Key: []byte("del-put"), Value: []byte("reborn")},
		{Key: []byte("ins-del"), Value: []byte("temp")},
		{Key: []byte("ins-del"), Remove: true},
		{Key: []byte{}, Remove: true},
	}})

	for rev := range 3 {
		var batch = make([]tree.Mutation, 0, 512)
		for i := 511; i >= 0; i-- {
			var key = []byte(fmt.Sprintf("k-%04d", i))
			switch {
			case rev == 2 && i%3 == 0:
				batch = append(batch, tree.Mutation{Key: key, Remove: true})
			default:
				batch = append(batch, tree.Mutation{Key: key, Value: []byte(fmt.Sprintf("v-%d-%d", i, rev))})
			}
		}

		reqs = append(reqs, writeRequest{mutations: batch})
	}

	d.recordBatch(reqs)
	var got = d.coalesced()
	if len(got) != 512+4 {
		t.Fatalf("coalesced len = %d, want %d", len(got), 512+4)
	}

	// Verify strictly ascending order, non-aliasing slices (cap == len), and exact final values.
	for i := range got {
		if cap(got[i].Key) != len(got[i].Key) || cap(got[i].Value) != len(got[i].Value) {
			t.Fatalf("entry %d aliases deltaLog buffer: key cap=%d len=%d, val cap=%d len=%d",
				i, cap(got[i].Key), len(got[i].Key), cap(got[i].Value), len(got[i].Value))
		}
		if i > 0 && bytes.Compare(got[i-1].Key, got[i].Key) >= 0 {
			t.Fatalf("coalesced entries not strictly sorted at %d: %q >= %q", i, got[i-1].Key, got[i].Key)
		}
	}

	var byKey = make(map[string]tree.Mutation, len(got))
	for _, m := range got {
		byKey[string(m.Key)] = m
	}

	if m := byKey[""]; !m.Remove {
		t.Fatalf("empty key = %+v, want Remove=true", m)
	}
	if m := byKey["put-del"]; !m.Remove {
		t.Fatalf("put-del = %+v, want Remove=true", m)
	}
	if m := byKey["ins-del"]; !m.Remove {
		t.Fatalf("ins-del = %+v, want Remove=true", m)
	}
	if m := byKey["del-put"]; m.Remove || string(m.Value) != "reborn" {
		t.Fatalf("del-put = %+v, want reborn", m)
	}
	if m := byKey["k-0000"]; !m.Remove {
		t.Fatalf("k-0000 = %+v, want Remove=true", m)
	}
	if m := byKey["k-0001"]; m.Remove || string(m.Value) != "v-1-2" {
		t.Fatalf("k-0001 = %+v, want v-1-2", m)
	}

	d.stop()
}
