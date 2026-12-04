package cache

import (
	"container/list"
	"sync/atomic"

	"github.com/mojura/kura/internal/disk"
)

type cacheFrame struct {
	offset  uint64
	data    *disk.Page
	elem    *list.Element
	visited atomic.Bool
}

func (f *cacheFrame) visit() {
	if !f.visited.Load() {
		f.visited.Store(true)
	}
}
