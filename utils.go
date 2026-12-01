package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func mkdirStore(dir string) (err error) {
	if err = os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create store directory %q: %w", dir, err)
	}

	return nil
}

func syncDirectory(path string) (err error) {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open directory %q for sync: %w", path, err)
	}

	if err = f.Sync(); err != nil {
		err = fmt.Errorf("sync directory %q: %w", path, err)
	}
	if closeErr := f.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close directory %q: %w", path, closeErr))
	}

	return err
}

func loadGeneration(dir string) (g *generation, err error) {
	data, err := os.ReadFile(filepath.Join(dir, currentFile))
	if errors.Is(err, os.ErrNotExist) {
		return createStoreGeneration(dir)
	}
	if err != nil {
		return nil, fmt.Errorf("read generation manifest: %w", err)
	}

	name, ok := strings.CutSuffix(string(data), "\n")
	if !ok || !strings.HasPrefix(name, generationPrefix) || filepath.Base(name) != name || strings.ContainsAny(name, "\r\n") {
		return nil, fmt.Errorf("invalid generation manifest in %q", dir)
	}

	return newGeneration(filepath.Join(dir, name), false)
}

func createStoreGeneration(dir string) (g *generation, err error) {
	// The opener that wins the file lock also makes the store's directory
	// entry durable, even if another opener just created the directory.
	if err = syncDirectory(filepath.Dir(dir)); err != nil {
		return nil, err
	}

	g, err = createDetachedGeneration(dir)
	if err != nil {
		return nil, err
	}
	var path = g.dir

	var renamed bool
	defer func() {
		if err != nil && !renamed {
			err = errors.Join(err, removeGeneration(path))
		}
	}()

	if err = g.values.sync(); err != nil {
		return nil, errors.Join(err, g.release())
	}
	if renamed, err = g.publish(); err != nil {
		return nil, errors.Join(err, g.release())
	}

	return g, nil
}

func createDetachedGeneration(dir string) (g *generation, err error) {
	path, err := os.MkdirTemp(dir, generationPrefix)
	if err != nil {
		return nil, fmt.Errorf("create generation directory: %w", err)
	}

	g, err = newGeneration(path, true)
	if err != nil {
		return nil, errors.Join(err, removeGeneration(path))
	}

	return g, nil
}

func removeGeneration(dir string) (err error) {
	if err = os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove generation %q: %w", dir, err)
	}

	return syncDirectory(filepath.Dir(dir))
}

func validPageOffset(offset uint64) (valid bool) {
	return offset >= dataStart && offset%pageSize == 0 && offset <= math.MaxInt64-pageSize
}

func keyPrefix(key []byte) (hint uint32) {
	if len(key) >= hintSize {
		return binary.BigEndian.Uint32(key)
	}

	for i, b := range key {
		hint |= uint32(b) << (8 * (hintSize - 1 - i))
	}

	return hint
}

// packNode writes sorted cells into a fresh page. Cell slices may reference
// other pages, and remain valid after this call.
func packNode(p *page, kind nodeType, cells []cell) (err error) {
	if kind != nodeLeaf && kind != nodeBranch || kind == nodeBranch && len(cells) == 0 {
		return errInvalidNode
	}

	var size = nodeHeaderSize
	for i, c := range cells {
		if !c.valid(kind) || (i > 0 && bytes.Compare(cells[i-1].key, c.key) >= 0) {
			return errInvalidNode
		}

		size += c.size(kind)
		if size > pageSize {
			return errNodeTooLarge
		}
	}

	clear(p[:])
	p[0] = byte(kind)
	binary.LittleEndian.PutUint16(p[1:3], uint16(len(cells)))
	// The directory grows forward while cell data grows backward.
	var free = pageSize
	for i, c := range cells {
		free -= c.size(kind) - slotSize
		var at = nodeHeaderSize + i*slotSize
		binary.BigEndian.PutUint32(p[at:at+hintSize], keyPrefix(c.key))
		binary.LittleEndian.PutUint16(p[at+hintSize:at+slotSize], uint16(free))
		c.encode(kind, p[free:])
	}

	binary.LittleEndian.PutUint16(p[3:5], uint16(free))
	return nil
}

func nodeSize(kind nodeType, cells []cell) (size int) {
	size = nodeHeaderSize
	for _, c := range cells {
		size += c.size(kind)
	}

	return size
}

// splitCells finds the most even byte split among the positions that leave
// both pages within capacity and preserve their key order.
func splitCells(kind nodeType, cells []cell) (i int, err error) {
	var total = nodeSize(kind, cells) - nodeHeaderSize
	var used int
	var bestGap = nodeCapacity + 1
	for j := 1; j < len(cells); j++ {
		used += cells[j-1].size(kind)
		var remaining = total - used
		if used > nodeCapacity {
			break
		}

		if remaining > nodeCapacity {
			continue
		}

		var gap = max(used, remaining) - min(used, remaining)
		if gap < bestGap {
			i = j
			bestGap = gap
		}
	}

	if i == 0 {
		return 0, errNodeTooLarge
	}

	return i, nil
}

func upsertCell(cells []cell, c cell) (out []cell) {
	i, found := findCell(cells, c.key)
	if found {
		cells[i] = c
		return cells
	}

	return slices.Insert(cells, i, c)
}

func findCell(cells []cell, key []byte) (i int, found bool) {
	return slices.BinarySearchFunc(cells, key, func(existing cell, key []byte) int {
		return bytes.Compare(existing.key, key)
	})
}
