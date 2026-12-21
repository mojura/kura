package kura

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

const (
	bucketLeafSep         byte = 0x00
	bucketSegmentSep      byte = 0x01
	bucketKeyStackSize         = 256
	maxPooledEnkodoWriter      = 64 * 1024
	streamCopyChunkSize        = 64 << 10
)

var rootBucketPrefix = []byte{bucketLeafSep}

var enkodoWriterPool = sync.Pool{
	New: func() any {
		return enkodo.NewWriter(nil)
	},
}

func getEnkodoWriter() (w *enkodo.Writer) {
	w = enkodoWriterPool.Get().(*enkodo.Writer)
	w.Reset()
	return w
}

func putEnkodoWriter(w *enkodo.Writer) {
	if w == nil {
		return
	}

	var oversized = cap(w.Bytes()) > maxPooledEnkodoWriter
	w.Reset()
	if oversized {
		return
	}

	enkodoWriterPool.Put(w)
}

func encodeBucketPrefix(base []byte, names ...string) (prefix []byte) {
	var baseLen = len(base)
	if baseLen > 0 && base[baseLen-1] == bucketLeafSep {
		baseLen--
	}

	var total = baseLen + 1
	for _, name := range names {
		total += 1 + uvarintLen(uint64(len(name))) + len(name)
	}

	prefix = make([]byte, 0, total)
	prefix = append(prefix, base[:baseLen]...)

	var lenBuf [binary.MaxVarintLen64]byte
	for _, name := range names {
		prefix = append(prefix, bucketSegmentSep)
		n := binary.PutUvarint(lenBuf[:], uint64(len(name)))
		prefix = append(prefix, lenBuf[:n]...)
		prefix = append(prefix, name...)
	}

	prefix = append(prefix, bucketLeafSep)
	return prefix
}

func uvarintLen(v uint64) (n int) {
	for n = 1; v >= 0x80; n++ {
		v >>= 7
	}

	return n
}

func frameBucketKey(prefix, key []byte) (out []byte) {
	out = make([]byte, len(prefix)+len(key))
	copy(out, prefix)
	copy(out[len(prefix):], key)
	return out
}

func joinPrefix(buf *[bucketKeyStackSize]byte, prefix, key []byte) (out []byte) {
	var total = len(prefix) + len(key)
	switch total <= len(buf) {
	case true:
		out = buf[:total]
	default:
		out = make([]byte, total)
	}

	copy(out, prefix)
	copy(out[len(prefix):], key)
	return out
}

func validatePutSizes(keyLen, valueLen int) (err error) {
	if keyLen > tree.MaxKeySize {
		return ErrKeyTooLarge
	}
	if uint64(valueLen) > math.MaxUint32 || uint64(valueLen)+uint64(keyLen)+valuelog.HeaderSize > math.MaxInt {
		return ErrValueTooLarge
	}

	return nil
}

func mutationsSorted(muts []tree.Mutation) (sorted bool) {
	for i := 1; i < len(muts); i++ {
		if bytes.Compare(muts[i-1].Key, muts[i].Key) > 0 {
			return false
		}
	}

	return true
}

func mutationRefBytes(muts []tree.Mutation) (dead uint64) {
	for _, m := range muts {
		if !m.Remove && m.HasRef {
			dead += uint64(valuelog.HeaderSize + len(m.Key) + int(m.Ref.Length))
		}
	}

	return dead
}

func keyShard(key []byte) (shard uint32) {
	var (
		n = len(key)
		h = uint32(n)
	)

	switch {
	case n >= 4:
		h ^= binary.LittleEndian.Uint32(key)
		if n > 4 {
			h ^= binary.LittleEndian.Uint32(key[n-4:]) * 0x9e3779b1
		}
	case n > 0:
		h ^= uint32(key[0]) | uint32(key[n-1])<<8
	}

	h ^= h >> 16
	h *= 0x85ebca6b
	return (h ^ (h >> 15)) & refShardMask
}

func prefixEnd(prefix []byte) (end []byte) {
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] < 0xff {
			end = make([]byte, i+1)
			copy(end, prefix[:i+1])
			end[i]++
			return end
		}
	}

	return nil
}

func bucketChildBounds(parentPrefix []byte) (start, end []byte) {
	var pathLen = len(parentPrefix) - 1
	start = make([]byte, pathLen+1)
	copy(start, parentPrefix[:pathLen])
	start[pathLen] = bucketSegmentSep
	return start, prefixEnd(start)
}

func appendNextPrefix(dst, prefix, suffix []byte) (out []byte, ok bool) {
	for i := len(suffix) - 1; i >= 0; i-- {
		if suffix[i] < 0xff {
			out = append(dst[:0], prefix...)
			out = append(out, suffix[:i]...)
			out = append(out, suffix[i]+1)
			return out, true
		}
	}

	return dst, false
}

func setGroupName(g *bucketLenGroup, raw []byte) (err error) {
	if raw == nil {
		g.hasCur = false
		return nil
	}

	var nameStart = len(g.prefix)
	if len(raw) < nameStart+g.nameLen {
		return fmt.Errorf("invalid bucket key framing")
	}

	if g.cur == nil {
		g.cur = []byte{}
	}

	g.cur = append(g.cur[:0], raw[nameStart:nameStart+g.nameLen]...)
	g.hasCur = true
	return nil
}

func resolveAutoCompactOptions(options Options) (disabled bool, minBytes int64, deadRatio float64) {
	if options.DisableAutoCompact {
		return true, 0, 0
	}

	minBytes = options.AutoCompactMinBytes
	if minBytes <= 0 {
		minBytes = defaultAutoCompactMinBytes
	}

	deadRatio = options.AutoCompactDeadRatio
	switch {
	case deadRatio <= 0:
		deadRatio = defaultAutoCompactDeadRatio
	case deadRatio > 1:
		deadRatio = 1
	}

	return false, minBytes, deadRatio
}

func findOverlayIndex(overlay []txOverlayEntry, target []byte) (idx int) {
	var (
		lo = 0
		hi = len(overlay)
	)

	for lo < hi {
		var mid = int(uint(lo+hi) >> 1)
		switch bytes.Compare(overlay[mid].key, target) < 0 {
		case true:
			lo = mid + 1
		default:
			hi = mid
		}
	}

	return lo
}

func comparePrefixed(raw, prefix, suffix []byte) (cmp int) {
	if len(prefix) == 0 {
		return bytes.Compare(raw, suffix)
	}

	var pLen = len(prefix)
	if len(raw) < pLen {
		if cmp = bytes.Compare(raw, prefix[:len(raw)]); cmp != 0 {
			return cmp
		}

		return -1
	}

	if cmp = bytes.Compare(raw[:pLen], prefix); cmp != 0 {
		return cmp
	}

	return bytes.Compare(raw[pLen:], suffix)
}

func nextEpochTag(cur uint64) (tag uint64) {
	tag = (cur + epochTagStep) &^ epochSealedBit
	if tag == 0 {
		return epochTagStep
	}

	return tag
}

func prepareStoreDirectory(path string) (dir string, err error) {
	if dir, err = filepath.Abs(path); err != nil {
		return "", fmt.Errorf("resolve store directory: %w", err)
	}
	if err = os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("create store directory %q: %w", dir, err)
	}
	return dir, nil
}

func prepareBackupDirectory(path string) (dir string, err error) {
	if path == "" {
		return "", errors.New("backup directory must not be empty")
	}
	if dir, err = filepath.Abs(path); err != nil {
		return "", fmt.Errorf("resolve backup directory: %w", err)
	}
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create backup directory %q: %w", dir, err)
	}

	var entries []os.DirEntry
	if entries, err = os.ReadDir(dir); err != nil {
		return "", fmt.Errorf("read backup directory %q: %w", dir, err)
	}
	if len(entries) > 0 {
		return "", fmt.Errorf("backup directory %q is not empty", dir)
	}

	return dir, nil
}

func cleanupBackup(dst *generation, dstDir string, renamed bool) (err error) {
	if renamed {
		var manifest = filepath.Join(dstDir, currentFile)
		if removeErr := os.Remove(manifest); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove backup manifest %q: %w", manifest, removeErr))
		}
	}
	if dst != nil {
		err = errors.Join(err, dst.discard())
	}

	return err
}

func syncDirectory(path string) (err error) {
	var f *os.File
	if f, err = os.Open(path); err != nil {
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

func loadGeneration(dir string, syncMode SyncMode) (g *generation, err error) {
	var data []byte
	data, err = os.ReadFile(filepath.Join(dir, currentFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return createStoreGeneration(dir, syncMode)
	case err != nil:
		return nil, fmt.Errorf("read generation manifest: %w", err)
	}

	var name, ok = strings.CutSuffix(string(data), "\n")
	if !ok || !strings.HasPrefix(name, generationPrefix) || filepath.Base(name) != name || strings.ContainsAny(name, "\r\n") {
		return nil, fmt.Errorf("invalid generation manifest in %q", dir)
	}

	return newGeneration(filepath.Join(dir, name), false, syncMode)
}

func createStoreGeneration(dir string, syncMode SyncMode) (g *generation, err error) {
	// The opener that wins the file lock also makes the store's directory
	// entry durable, even if another opener just created the directory.
	if err = syncDirectory(filepath.Dir(dir)); err != nil {
		return nil, err
	}

	if g, err = createDetachedGeneration(dir, syncMode); err != nil {
		return nil, err
	}

	if err = g.values.Sync(); err != nil {
		return nil, errors.Join(err, g.discard())
	}
	var renamed bool
	if renamed, err = g.publish(); err != nil {
		if !renamed {
			return nil, errors.Join(err, g.discard())
		}
		return nil, errors.Join(err, g.retire())
	}

	return g, nil
}

func createDetachedGeneration(dir string, syncMode SyncMode) (g *generation, err error) {
	var path string
	if path, err = os.MkdirTemp(dir, generationPrefix); err != nil {
		return nil, fmt.Errorf("create generation directory: %w", err)
	}

	if g, err = newGeneration(path, true, syncMode); err != nil {
		return nil, errors.Join(err, removeGeneration(path))
	}

	return g, nil
}

func createManifest(dir, name string) (path string, err error) {
	var f *os.File
	if f, err = os.CreateTemp(dir, ".current-"); err != nil {
		return "", fmt.Errorf("create generation manifest in %q: %w", dir, err)
	}
	if err = writeManifest(f, name); err != nil {
		return "", errors.Join(err, removeManifest(f.Name()))
	}

	return f.Name(), nil
}

func writeManifest(f *os.File, name string) (err error) {
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close generation manifest: %w", closeErr))
		}
	}()

	if _, err = f.WriteString(name + "\n"); err != nil {
		return fmt.Errorf("write generation manifest: %w", err)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("sync generation manifest: %w", err)
	}

	return nil
}

func removeManifest(path string) (err error) {
	if err = os.Remove(path); err != nil {
		return fmt.Errorf("remove temporary generation manifest: %w", err)
	}

	return nil
}

func removeGeneration(dir string) (err error) {
	if err = os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove generation %q: %w", dir, err)
	}

	return syncDirectory(filepath.Dir(dir))
}

func mapStreamWriteErr(err error) (out error) {
	if errors.Is(err, valuelog.ErrInvalidRecord) {
		return ErrValueTooLarge
	}

	return err
}

func runStreamCallback(sw *scopedWriter, fn func(w io.Writer) error) (err error, panicked bool, panicVal any) {
	defer func() {
		sw.invalidate()
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()

	return fn(sw), false, nil
}

func copyCompactionStreamRefs(src, dst *valuelog.Log, muts []tree.Mutation) (err error) {
	var copyBuf []byte
	for i := range muts {
		if muts[i].Remove || !muts[i].HasRef {
			continue
		}
		if copyBuf == nil {
			copyBuf = make([]byte, streamCopyChunkSize)
		}

		var ref valuelog.Ref
		if ref, err = copyStreamRef(src, dst, muts[i].Key, muts[i].Ref, copyBuf); err != nil {
			return err
		}

		muts[i].Ref = ref
	}

	return nil
}

func copyStreamRef(src, dst *valuelog.Log, key []byte, srcRef valuelog.Ref, copyBuf []byte) (ref valuelog.Ref, err error) {
	var (
		mapped  []byte
		section *io.SectionReader
		sw      *valuelog.StreamWriter
	)

	if mapped, section, err = src.OpenValueSection(key, srcRef, true); err != nil {
		return ref, err
	}
	if sw, err = dst.BeginStream(key); err != nil {
		return ref, err
	}

	switch section {
	case nil:
		_, err = sw.Write(mapped)
	default:
		_, err = io.CopyBuffer(sw, section, copyBuf)
	}
	if err != nil {
		return ref, errors.Join(err, sw.Abort())
	}

	if ref, err = sw.Commit(); err != nil {
		return ref, errors.Join(err, sw.Abort())
	}

	return ref, nil
}

func resolveBulkSortBufferBytes(opts BulkOptions) (limit int64) {
	if opts.SortBufferBytes <= 0 {
		return defaultBulkSortBufferBytes
	}

	return opts.SortBufferBytes
}

func compareBulkRecords(a, b bulkRecord) (cmp int) {
	if cmp = bytes.Compare(a.key, b.key); cmp != 0 {
		return cmp
	}

	switch {
	case a.seq < b.seq:
		return -1
	case a.seq > b.seq:
		return 1
	default:
		return 0
	}
}

func writeBulkRecord(w io.Writer, hdr *[23]byte, rec bulkRecord) (err error) {
	binary.LittleEndian.PutUint64(hdr[0:8], rec.seq)
	binary.LittleEndian.PutUint16(hdr[8:10], uint16(len(rec.key)))

	switch rec.ref.Length == 0 {
	case true:
		hdr[10] = bulkRecordFlagInline
		hdr[11] = byte(len(rec.value))
		if _, err = w.Write(hdr[:12]); err != nil {
			return err
		}

		if _, err = w.Write(rec.key); err != nil {
			return err
		}

		if len(rec.value) > 0 {
			if _, err = w.Write(rec.value); err != nil {
				return err
			}
		}

		return nil

	default:
		hdr[10] = bulkRecordFlagExternal
		binary.LittleEndian.PutUint64(hdr[11:19], rec.ref.Offset)
		binary.LittleEndian.PutUint32(hdr[19:23], rec.ref.Length)
		if _, err = w.Write(hdr[:23]); err != nil {
			return err
		}

		if _, err = w.Write(rec.key); err != nil {
			return err
		}

		return nil
	}
}
