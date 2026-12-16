package kura

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mojura/enkodo"
	"github.com/mojura/kura/internal/valuelog"
)

func openTestStore(t *testing.T, dir string) (s *Store) {
	t.Helper()
	return openTestStoreWithOptions(t, dir, Options{})
}

func openTestStoreWithOptions(t *testing.T, dir string, options Options) (s *Store) {
	t.Helper()
	var err error
	if s, err = NewStoreWithOptions(dir, options); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	return s
}

func assertStoreValue(t *testing.T, s *Store, key, want []byte) {
	t.Helper()
	got, err := s.Get(key)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get(%q) returned %q, %v, want %q", key, got, err, want)
	}
	if len(got) == 0 {
		return
	}
	got[0] ^= 1
	got, err = s.Get(key)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get(%q) changed after mutating the previous result", key)
	}
}

func assertStoreContents(t *testing.T, s *Store, want map[string][]byte) {
	t.Helper()
	var keys = make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}

	slices.Sort(keys)
	it, err := s.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := it.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
	for i, key := range keys {
		if k, _ := it.Next(); k == nil || string(it.Key()) != key || !bytes.Equal(it.Value(), want[key]) {
			t.Fatalf("scan entry %d does not match the sorted model (error %v)", i, it.Err())
		}

		assertStoreValue(t, s, []byte(key), want[key])
	}

	if k, _ := it.Next(); k != nil || it.Err() != nil {
		t.Fatalf("expected scan exhaustion, got extra entry or error %v", it.Err())
	}
}

func countCompactPages(t *testing.T, g *generation, offset uint64) (count uint64) {
	t.Helper()
	n, err := g.read.ReadNode(offset)
	if err != nil {
		t.Fatal(err)
	}
	count = 1
	if n.IsBranch() {
		for i := 0; i < n.Count(); i++ {
			var child uint64
			if child, err = n.Child(i, offset); err != nil {
				t.Fatal(err)
			}
			count += countCompactPages(t, g, child)
		}
	}

	return count
}

func benchmarkFileSize(path string) (size int64, err error) {
	var info os.FileInfo
	if info, err = os.Stat(path); err != nil {
		return 0, fmt.Errorf("stat benchmark file %q: %w", path, err)
	}

	return info.Size(), nil
}

func Test_mapStreamWriteErr(t *testing.T) {
	var sentinel = errors.New("disk I/O failure")

	type testcase struct {
		name string
		in   error
		want error
	}

	var tests = []testcase{
		{name: "nil", in: nil, want: nil},
		{name: "direct_invalid_record", in: valuelog.ErrInvalidRecord, want: ErrValueTooLarge},
		{name: "wrapped_invalid_record", in: fmt.Errorf("wrap: %w", valuelog.ErrInvalidRecord), want: ErrValueTooLarge},
		{name: "other_error_passthrough", in: sentinel, want: sentinel},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got = mapStreamWriteErr(tt.in)
			if !errors.Is(got, tt.want) {
				t.Fatalf("mapStreamWriteErr(%v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func Test_copyStreamRef(t *testing.T) {
	t.Run("mapped_and_section_paths", func(t *testing.T) {
		var (
			dir     = t.TempDir()
			srcPath = filepath.Join(dir, "src.log")
			dstPath = filepath.Join(dir, "dst.log")
		)

		src, err := valuelog.NewLog(srcPath, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := src.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		dst, err := valuelog.NewLog(dstPath, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := dst.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		// Write a small (<=64 KiB) record at offset 0, then grow src past 4 MiB so segment 0 is mapped.
		var (
			mappedKey = []byte("mapped-small")
			mappedVal = bytes.Repeat([]byte{0x1a}, 1024)
		)

		mappedRef, err := src.Append(mappedKey, mappedVal)
		if err != nil {
			t.Fatal(err)
		}

		// Large (>64 KiB) record forces the section reader path even when segment 0 is mapped.
		var (
			sectionKey = []byte("section-large")
			sectionVal = bytes.Repeat([]byte{0x2b}, 128<<10)
		)

		sectionRef, err := src.Append(sectionKey, sectionVal)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = src.Append([]byte("pad-seg0"), bytes.Repeat([]byte{0x3c}, 4<<20)); err != nil {
			t.Fatal(err)
		}

		var copyBuf = make([]byte, streamCopyChunkSize)
		copiedMappedRef, err := copyStreamRef(src, dst, mappedKey, mappedRef, copyBuf)
		if err != nil {
			t.Fatalf("copyStreamRef(mapped) = %v", err)
		}
		gotMapped, err := dst.Read(mappedKey, copiedMappedRef, true)
		if err != nil || !bytes.Equal(gotMapped, mappedVal) {
			t.Fatalf("dst.Read(mapped) = (len=%d, %v), want len=%d", len(gotMapped), err, len(mappedVal))
		}

		copiedSectionRef, err := copyStreamRef(src, dst, sectionKey, sectionRef, copyBuf)
		if err != nil {
			t.Fatalf("copyStreamRef(section) = %v", err)
		}
		gotSection, err := dst.Read(sectionKey, copiedSectionRef, true)
		if err != nil || !bytes.Equal(gotSection, sectionVal) {
			t.Fatalf("dst.Read(section) = (len=%d, %v), want len=%d", len(gotSection), err, len(sectionVal))
		}
	})

	t.Run("error_paths", func(t *testing.T) {
		var (
			dir     = t.TempDir()
			srcPath = filepath.Join(dir, "src.log")
			dstPath = filepath.Join(dir, "dst.log")
			copyBuf = make([]byte, streamCopyChunkSize)
			key     = []byte("k")
			val     = bytes.Repeat([]byte{0x4d}, 256)
		)

		src, err := valuelog.NewLog(srcPath, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if closeErr := src.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}()

		ref, err := src.Append(key, val)
		if err != nil {
			t.Fatal(err)
		}

		dst, err := valuelog.NewLog(dstPath, true)
		if err != nil {
			t.Fatal(err)
		}

		// OpenValueSection error (out-of-bounds ref).
		if _, err = copyStreamRef(src, dst, key, valuelog.Ref{Offset: 1 << 20, Length: 256}, copyBuf); !errors.Is(err, valuelog.ErrInvalidRecord) {
			t.Fatalf("copyStreamRef invalid srcRef = %v, want ErrInvalidRecord", err)
		}

		// BeginStream error (closed dst).
		if closeErr := dst.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if _, err = copyStreamRef(src, dst, key, ref, copyBuf); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("copyStreamRef closed dst = %v, want os.ErrClosed", err)
		}
	})
}

func Test_utils_poolAndEpochHelpers(t *testing.T) {
	putEnkodoWriter(nil)

	var w = enkodo.NewWriter(nil)
	if err := w.Encode(&testRecord{Payload: make([]byte, maxPooledEnkodoWriter+1)}); err != nil {
		t.Fatal(err)
	}
	putEnkodoWriter(w)

	var wrapPrev = ^uint64(0) - epochTagStep + 1
	if got := nextEpochTag(wrapPrev); got != epochTagStep {
		t.Fatalf("nextEpochTag wrap = %#x, want %#x", got, epochTagStep)
	}
}

func Test_resolveAutoCompactOptions(t *testing.T) {
	type testcase struct {
		name          string
		opts          Options
		wantDisabled  bool
		wantMinBytes  int64
		wantDeadRatio float64
	}

	var tests = []testcase{
		{
			name:          "defaults",
			opts:          Options{},
			wantDisabled:  false,
			wantMinBytes:  defaultAutoCompactMinBytes,
			wantDeadRatio: defaultAutoCompactDeadRatio,
		},
		{
			name: "disabled",
			opts: Options{
				DisableAutoCompact:   true,
				AutoCompactMinBytes:  1024,
				AutoCompactDeadRatio: 0.25,
			},
			wantDisabled:  true,
			wantMinBytes:  0,
			wantDeadRatio: 0,
		},
		{
			name: "negative_uses_defaults",
			opts: Options{
				AutoCompactMinBytes:  -1,
				AutoCompactDeadRatio: -0.5,
			},
			wantDisabled:  false,
			wantMinBytes:  defaultAutoCompactMinBytes,
			wantDeadRatio: defaultAutoCompactDeadRatio,
		},
		{
			name: "ratio_above_one_clamped",
			opts: Options{
				AutoCompactMinBytes:  4096,
				AutoCompactDeadRatio: 1.5,
			},
			wantDisabled:  false,
			wantMinBytes:  4096,
			wantDeadRatio: 1,
		},
		{
			name: "custom_values",
			opts: Options{
				AutoCompactMinBytes:  8192,
				AutoCompactDeadRatio: 0.75,
			},
			wantDisabled:  false,
			wantMinBytes:  8192,
			wantDeadRatio: 0.75,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var disabled, minBytes, deadRatio = resolveAutoCompactOptions(tt.opts)
			if disabled != tt.wantDisabled || minBytes != tt.wantMinBytes || deadRatio != tt.wantDeadRatio {
				t.Fatalf("resolveAutoCompactOptions(%+v) = (%v, %d, %v), want (%v, %d, %v)",
					tt.opts, disabled, minBytes, deadRatio, tt.wantDisabled, tt.wantMinBytes, tt.wantDeadRatio)
			}
		})
	}
}

func Test_comparePrefixed(t *testing.T) {
	type testcase struct {
		name   string
		raw    []byte
		prefix []byte
		suffix []byte
		want   int
	}

	var tests = []testcase{
		{name: "empty_prefix_equal", raw: []byte("abc"), prefix: nil, suffix: []byte("abc"), want: 0},
		{name: "empty_prefix_less", raw: []byte("abb"), prefix: nil, suffix: []byte("abc"), want: -1},
		{name: "raw_shorter_prefix_mismatch_less", raw: []byte("a"), prefix: []byte("bc"), suffix: []byte("d"), want: -1},
		{name: "raw_shorter_prefix_mismatch_greater", raw: []byte("c"), prefix: []byte("bc"), suffix: []byte("d"), want: 1},
		{name: "raw_shorter_prefix_match", raw: []byte("ab"), prefix: []byte("abc"), suffix: []byte("d"), want: -1},
		{name: "prefix_mismatch_less", raw: []byte("abx"), prefix: []byte("ac"), suffix: []byte("d"), want: -1},
		{name: "prefix_mismatch_greater", raw: []byte("adx"), prefix: []byte("ac"), suffix: []byte("d"), want: 1},
		{name: "prefix_match_suffix_equal", raw: []byte("abcd"), prefix: []byte("ab"), suffix: []byte("cd"), want: 0},
		{name: "prefix_match_suffix_less", raw: []byte("abcc"), prefix: []byte("ab"), suffix: []byte("cd"), want: -1},
		{name: "prefix_match_suffix_greater", raw: []byte("abce"), prefix: []byte("ab"), suffix: []byte("cd"), want: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got = comparePrefixed(tt.raw, tt.prefix, tt.suffix)
			if got != tt.want {
				t.Fatalf("comparePrefixed(%q, %q, %q) = %d, want %d", tt.raw, tt.prefix, tt.suffix, got, tt.want)
			}
		})
	}
}

func Test_setGroupName_InvalidFraming(t *testing.T) {
	var g = bucketLenGroup{
		nameLen: 5,
		prefix:  []byte{0x01, 0x05},
	}

	if err := setGroupName(&g, []byte{0x01, 0x05, 'a', 'b'}); err == nil {
		t.Fatal("expected error for truncated bucket key framing")
	}
}

func Test_utils_ManifestAndBackupHelpers(t *testing.T) {
	// removeManifest on missing path returns an error.
	var missing = filepath.Join(t.TempDir(), "does-not-exist")
	if err := removeManifest(missing); err == nil {
		t.Fatal("expected removeManifest on missing file to fail")
	}

	// cleanupBackup with renamed=true removes the CURRENT manifest.
	var dir = t.TempDir()
	var manifest = filepath.Join(dir, currentFile)
	if err := os.WriteFile(manifest, []byte("gen-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanupBackup(nil, dir, true); err != nil {
		t.Fatalf("cleanupBackup(renamed=true) = %v", err)
	}
	if _, err := os.Stat(manifest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected manifest to be removed, stat err = %v", err)
	}

	// prepareBackupDirectory fails when path is an existing file.
	var filePath = filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareBackupDirectory(filePath); err == nil {
		t.Fatal("expected prepareBackupDirectory on file path to fail")
	}

	// loadGeneration fails when CURRENT is a directory.
	var badStoreDir = t.TempDir()
	if err := os.Mkdir(filepath.Join(badStoreDir, currentFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadGeneration(badStoreDir, SyncNone); err == nil {
		t.Fatal("expected loadGeneration to fail when CURRENT is a directory")
	}
}
