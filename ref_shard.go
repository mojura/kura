package kura

import "sync/atomic"

type refShard struct {
	state atomic.Uint64
	_     [120]byte
}
