package kura

import (
	"bytes"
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
