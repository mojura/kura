package kura

import "sync/atomic"

const (
	refShardCount  = 32
	refShardMask   = refShardCount - 1
	epochCountBits = 24
	epochCountMask = (uint64(1) << epochCountBits) - 1
	epochSealedBit = uint64(1) << 63
	epochTagStep   = uint64(1) << epochCountBits
	epochTagMask   = ^epochCountMask
)

func newReadEpoch(g *generation, tag uint64) (out *readEpoch) {
	var e readEpoch
	e.reset(g, tag)
	return &e
}

// readEpoch tracks active readers for a generation snapshot interval using 32
// cache-line-padded shards and a generation-tagged state word so pooled epochs
// cannot suffer ABA pins from preempted readers.
type readEpoch struct {
	generation      *generation
	tag             uint64
	_               [112]byte
	shards          [refShardCount]refShard
	remainingShards atomic.Int32
	retired         atomic.Bool
	drained         atomic.Bool
	retiredPages    []uint64
}

func (e *readEpoch) reset(g *generation, tag uint64) {
	e.generation = g
	e.tag = tag
	e.retired.Store(false)
	e.drained.Store(false)
	e.remainingShards.Store(refShardCount)
	e.retiredPages = e.retiredPages[:0]
	for i := range e.shards {
		e.shards[i].state.Store(tag)
	}
}

func (e *readEpoch) retain(shard uint32, wantTag uint64) (ok bool) {
	var s = &e.shards[shard&refShardMask]
	for {
		var v = s.state.Load()
		if v&epochTagMask != wantTag {
			return false
		}
		if s.state.CompareAndSwap(v, v+1) {
			return true
		}
	}
}

func (e *readEpoch) release(shard uint32, wantTag uint64) (err error) {
	if e.shards[shard&refShardMask].state.Add(^uint64(0)) != wantTag|epochSealedBit {
		return nil
	}

	return e.releaseFinal()
}

func (e *readEpoch) releaseFinal() (err error) {
	if e.remainingShards.Add(-1) == 0 {
		var g = e.generation
		err = g.releaseEpoch()
		e.drained.Store(true)
		return err
	}

	return nil
}

func (e *readEpoch) retire() (err error) {
	if !e.retired.CompareAndSwap(false, true) {
		return nil
	}

	var want = e.tag | epochSealedBit
	for i := range e.shards {
		if e.shards[i].state.Add(epochSealedBit) == want {
			if e.remainingShards.Add(-1) == 0 {
				var g = e.generation
				err = g.releaseEpoch()
				e.drained.Store(true)
				return err
			}
		}
	}

	return nil
}

func (e *readEpoch) pinCount() (total int64) {
	for i := range e.shards {
		total += int64(e.shards[i].state.Load() & epochCountMask)
	}

	return total
}
