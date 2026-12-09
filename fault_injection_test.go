package kura

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/mojura/kura/internal/disk"
	"github.com/mojura/kura/internal/tree"
	"github.com/mojura/kura/internal/valuelog"
)

func Test_Store_SimulatedPowerLossStateMachine(t *testing.T) {
	const (
		seed     = 0x5A7E_C2A5_2026_0001
		cycles   = 520
		keySpace = 48
	)

	var (
		rng       = rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		dir       = t.TempDir()
		oracle    = make(map[string][]byte, keySpace)
		keys      = make([][]byte, keySpace)
		errCrash  = errors.New("simulated power loss")
		opts      = Options{VerifyValueChecksum: true, SyncMode: SyncNormal}
		crashHits [5]int
		compacts  int
		reopens   int
		s         *Store
		err       error
	)

	for i := range keySpace {
		keys[i] = []byte(fmt.Sprintf("k-%03d", i))
	}

	if s, err = NewStoreWithOptions(dir, opts); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			if closeErr := s.Close(); closeErr != nil {
				t.Error(closeErr)
			}
		}
	}()

	var reopenAndVerify = func(cycle int, targetDir string) {
		t.Helper()
		if s != nil {
			if closeErr := s.Close(); closeErr != nil {
				t.Fatalf("cycle %d: close store: %v", cycle, closeErr)
			}
			s = nil
		}

		reopens++
		if s, err = NewStoreWithOptions(targetDir, opts); err != nil {
			t.Fatalf("cycle %d: reopen store: %v", cycle, err)
		}

		assertOracleMatchesStore(t, cycle, s, oracle)
		for _, k := range keys {
			if _, live := oracle[string(k)]; !live {
				if _, getErr := s.Get(k); !errors.Is(getErr, ErrNotFound) {
					t.Fatalf("cycle %d: deleted/absent key %q returned %v, want ErrNotFound", cycle, string(k), getErr)
				}
			}
		}
	}

	var makeValue = func(cycle int) []byte {
		var size int
		switch rng.IntN(6) {
		case 0:
			size = 0
		case 1:
			size = 1 + rng.IntN(valuelog.InlineLimit-1)
		case 2:
			size = valuelog.InlineLimit
		case 3:
			size = valuelog.InlineLimit + 1
		case 4:
			size = valuelog.InlineLimit + 1 + rng.IntN(320)
		default:
			size = 1024 + rng.IntN(1024)
		}

		var val = make([]byte, size)
		for i := range val {
			val[i] = byte(rng.Uint32())
		}

		if size >= 4 {
			val[0] = byte(cycle)
			val[1] = byte(cycle >> 8)
		}

		return val
	}

	var buildBatch = func(cycle int) (muts []tree.Mutation, inFlight map[string][]byte) {
		var count = 1 + rng.IntN(4)
		muts = make([]tree.Mutation, 0, count)
		inFlight = make(map[string][]byte, len(oracle)+count)
		for k, v := range oracle {
			inFlight[k] = v
		}

		for range count {
			var key = keys[rng.IntN(keySpace)]
			switch rng.IntN(3) {
			case 0:
				muts = append(muts, tree.Mutation{Key: key, Remove: true})
				delete(inFlight, string(key))
			default:
				var val = makeValue(cycle)
				muts = append(muts, tree.Mutation{Key: key, Value: val})
				inFlight[string(key)] = val
			}
		}

		return muts, inFlight
	}

	for cycle := range cycles {
		var roll = rng.IntN(100)
		switch {
		case roll < 52:
			// Normal Put/Delete/batch commit.
			muts, nextOracle := buildBatch(cycle)
			switch {
			case len(muts) == 1 && muts[0].Remove:
				err = s.Delete(muts[0].Key)
			case len(muts) == 1:
				err = s.Put(muts[0].Key, muts[0].Value)
			default:
				err = s.write(muts)
			}
			if err != nil {
				t.Fatalf("cycle %d: normal write: %v", cycle, err)
			}

			oracle = nextOracle

		case roll < 76:
			// Simulated power loss during commit.
			muts, nextOracle := buildBatch(cycle)
			var g = s.live.Load().generation
			var kind = rng.IntN(4)

			switch kind {
			case 0:
				// Crash after valuelog write/sync, before index.StageCommit.
				g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
					return disk.PendingCommit{}, errCrash
				}
				var wErr = s.write(muts)
				g.stageIndex = nil
				switch {
				case wErr != nil:
					if !errors.Is(wErr, errCrash) {
						t.Fatalf("cycle %d: unexpected fault A error: %v", cycle, wErr)
					}
					crashHits[0]++
					reopenAndVerify(cycle, dir)
				default:
					// No-op batch (e.g. deleting absent keys) did not enter stageIndex.
					oracle = nextOracle
				}

			case 1:
				// Crash after index.StageCommit, before PublishCommit.
				g.publishIndex = func(pending disk.PendingCommit) error {
					return errCrash
				}
				var wErr = s.write(muts)
				g.publishIndex = nil
				switch {
				case wErr != nil:
					if !errors.Is(wErr, errCrash) {
						t.Fatalf("cycle %d: unexpected fault B error: %v", cycle, wErr)
					}
					crashHits[1]++
					reopenAndVerify(cycle, dir)
				default:
					oracle = nextOracle
				}

			case 2:
				// Torn superblock write during PublishCommit.
				g.index.SetFaultHooks(nil, nil, func(offset uint64, page []byte, write func([]byte) (int, error)) error {
					if _, tearErr := write(page[:16]); tearErr != nil {
						return tearErr
					}

					return errCrash
				})
				var wErr = s.write(muts)
				g.index.SetFaultHooks(nil, nil, nil)
				switch {
				case wErr != nil:
					if !errors.Is(wErr, errCrash) {
						t.Fatalf("cycle %d: unexpected fault C error: %v", cycle, wErr)
					}
					crashHits[2]++
					reopenAndVerify(cycle, dir)
				default:
					oracle = nextOracle
				}

			default:
				// Clean commit immediately followed by simulated power cut & reopen.
				if err = s.write(muts); err != nil {
					t.Fatalf("cycle %d: pre-reopen write: %v", cycle, err)
				}
				oracle = nextOracle
				crashHits[3]++
				reopenAndVerify(cycle, dir)
			}

		case roll < 92:
			// Compaction (normal or simulated crash before/after CURRENT rename).
			switch rng.IntN(3) {
			case 0:
				// Crash right before CURRENT rename; leave orphan generation on disk.
				var crashDir = t.TempDir()
				var copyErr error
				s.publishManifestHook = func(dst *generation, manifest string) (bool, error) {
					copyErr = copyEntireStoreDir(dir, crashDir)
					return false, errCrash
				}
				var cErr = s.Compact()
				s.publishManifestHook = nil
				if !errors.Is(cErr, errCrash) || copyErr != nil {
					t.Fatalf("cycle %d: compact pre-rename crash: cErr=%v, copyErr=%v", cycle, cErr, copyErr)
				}

				crashHits[4]++
				dir = crashDir
				reopenAndVerify(cycle, dir)

			case 1:
				// Crash right after CURRENT rename (with Phase 2 deltas).
				var (
					crashDir = t.TempDir()
					deltaKey = keys[rng.IntN(keySpace)]
					deltaVal = makeValue(cycle)
					deltaErr error
					copyErr  error
				)

				s.compactHook = func() error {
					deltaErr = s.Put(deltaKey, deltaVal)
					return deltaErr
				}
				s.publishManifestHook = func(dst *generation, manifest string) (bool, error) {
					var renamed, pubErr = dst.publishManifest(manifest)
					if pubErr == nil && renamed {
						copyErr = copyEntireStoreDir(dir, crashDir)
					}

					return renamed, pubErr
				}
				var cErr = s.Compact()
				s.compactHook = nil
				s.publishManifestHook = nil
				if cErr != nil || deltaErr != nil || copyErr != nil {
					t.Fatalf("cycle %d: compact post-rename crash: cErr=%v, deltaErr=%v, copyErr=%v", cycle, cErr, deltaErr, copyErr)
				}

				oracle[string(deltaKey)] = deltaVal
				compacts++
				dir = crashDir
				reopenAndVerify(cycle, dir)

			default:
				if err = s.Compact(); err != nil {
					t.Fatalf("cycle %d: normal compact: %v", cycle, err)
				}
				compacts++
			}

		default:
			// Periodic clean reopen and full oracle check.
			reopenAndVerify(cycle, dir)
		}
	}

	// Final reopen and full verification.
	reopenAndVerify(cycles, dir)

	for i, hits := range crashHits {
		if hits == 0 {
			t.Fatalf("crash scenario %d never executed in %d cycles (hits=%v)", i, cycles, crashHits)
		}
	}

	if compacts == 0 || reopens < 50 {
		t.Fatalf("insufficient state machine coverage: compacts=%d, reopens=%d", compacts, reopens)
	}
}

func Test_Store_DeterministicFaultBoundaries(t *testing.T) {
	t.Run("FaultA_AbortAfterValueLogSyncBeforeIndexStage", func(t *testing.T) {
		var (
			dir      = t.TempDir()
			s        = openVerifiedStore(t, dir)
			errAbort = errors.New("fault A: abort before index.StageCommit")
			v1       = []byte("inline-v1")
			v2       = bytes.Repeat([]byte{0xA1}, 512)
			v3       = bytes.Repeat([]byte{0xA2}, 512)
		)

		if err := s.Put([]byte("k-inline"), v1); err != nil {
			t.Fatal(err)
		}
		if err := s.Put([]byte("k-ext"), v2); err != nil {
			t.Fatal(err)
		}

		var (
			before          = s.live.Load()
			g               = before.generation
			beforeMeta      = g.index.Metadata()
			beforeSB        = readGenerationSuperblocks(t, g.dir)
			beforeLogSize   = g.values.Size()
			valueSynced     = make(chan struct{})
			sawSyncedLogLen uint64
		)

		g.syncValues = func() error {
			var syncErr = g.values.Sync()
			if syncErr == nil {
				sawSyncedLogLen = g.values.Size()
				close(valueSynced)
			}

			return syncErr
		}
		g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
			<-valueSynced
			return disk.PendingCommit{}, errAbort
		}

		var writeErr = s.write([]tree.Mutation{
			{Key: []byte("k-ext"), Value: v3},
			{Key: []byte("k-new"), Value: v3},
			{Key: []byte("k-inline"), Remove: true},
		})
		g.syncValues = nil
		g.stageIndex = nil
		if !errors.Is(writeErr, errAbort) {
			t.Fatalf("write error = %v, want %v", writeErr, errAbort)
		}
		if sawSyncedLogLen <= beforeLogSize {
			t.Fatalf("valuelog did not grow before abort: before=%d, after=%d", beforeLogSize, sawSyncedLogLen)
		}
		if s.live.Load() != before || g.index.Metadata() != beforeMeta {
			t.Fatalf("fault A mutated live snapshot or metadata")
		}
		if gotSB := readGenerationSuperblocks(t, g.dir); !bytes.Equal(gotSB, beforeSB) {
			t.Fatal("fault A modified index superblocks on disk")
		}

		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		var model = map[string][]byte{
			"k-inline": v1,
			"k-ext":    v2,
		}

		reopened := openVerifiedStore(t, dir)
		assertOracleMatchesStore(t, 0, reopened, model)

		var vPost = bytes.Repeat([]byte{0xA3}, 256)
		if err := reopened.Put([]byte("k-after"), vPost); err != nil {
			t.Fatal(err)
		}
		model["k-after"] = vPost
		if err := reopened.Compact(); err != nil {
			t.Fatal(err)
		}

		assertOracleMatchesStore(t, 1, reopened, model)
	})

	t.Run("FaultB_AbortAfterIndexStageWithRecycledPagesBeforePublish", func(t *testing.T) {
		const keyCount = 420
		var makeRound = func(round byte) ([]tree.Mutation, map[string][]byte) {
			var (
				muts  = make([]tree.Mutation, keyCount)
				model = make(map[string][]byte, keyCount)
			)

			for i := range keyCount {
				var prefix = fmt.Sprintf("fb-%04d-", i)
				var key = append([]byte(prefix), bytes.Repeat([]byte{'k'}, 1400-len(prefix))...)
				var val = bytes.Repeat([]byte{round, byte(i)}, 96)
				muts[i] = tree.Mutation{Key: key, Value: val}
				model[string(key)] = val
			}

			return muts, model
		}

		var (
			dir      = t.TempDir()
			crashDir = t.TempDir()
			s        = openVerifiedStore(t, dir)
			errAbort = errors.New("fault B: abort before PublishCommit")
		)

		// Commit 1 and Commit 2 establish two valid superblocks and retire >=128 pages.
		round1, _ := makeRound(1)
		if err := s.write(round1); err != nil {
			t.Fatal(err)
		}

		round2, model2 := makeRound(2)
		if err := s.write(round2); err != nil {
			t.Fatal(err)
		}

		var (
			before        = s.live.Load()
			g             = before.generation
			prevNext      = g.index.NextOffset()
			beforeSB      = readGenerationSuperblocks(t, g.dir)
			recycledPages int
			copyErr       error
		)

		g.stageIndex = func(root uint64, offsets []uint64, pages []byte) (disk.PendingCommit, error) {
			for _, off := range offsets {
				if off < prevNext {
					recycledPages++
				}
			}

			return g.index.StageCommitPages(root, offsets, pages)
		}
		g.publishIndex = func(pending disk.PendingCommit) error {
			copyErr = copyEntireStoreDir(dir, crashDir)
			return errAbort
		}

		round3, model3 := makeRound(3)
		var writeErr = s.write(round3)
		g.stageIndex = nil
		g.publishIndex = nil
		if !errors.Is(writeErr, errAbort) || copyErr != nil {
			t.Fatalf("fault B writeErr=%v, copyErr=%v", writeErr, copyErr)
		}
		if recycledPages == 0 {
			t.Fatal("expected StageCommitPages to overwrite recycled pages via pwrite")
		}
		if s.live.Load() != before {
			t.Fatal("fault B updated live snapshot")
		}
		if gotSB := readGenerationSuperblocks(t, g.dir); !bytes.Equal(gotSB, beforeSB) {
			t.Fatal("fault B modified superblocks before PublishCommit")
		}

		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name string
			path string
		}{
			{name: "crashed snapshot", path: crashDir},
			{name: "original store", path: dir},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reopened := openVerifiedStore(t, tc.path)
				assertOracleMatchesStore(t, 0, reopened, model2)

				if err := reopened.write(round3); err != nil {
					t.Fatal(err)
				}
				if err := reopened.Compact(); err != nil {
					t.Fatal(err)
				}

				assertOracleMatchesStore(t, 1, reopened, model3)
			})
		}
	})

	t.Run("FaultC_TornSuperblockInPublishCommit", func(t *testing.T) {
		var cases = []struct {
			name string
			tear func(page []byte, write func([]byte) (int, error)) error
		}{
			{
				name: "partial header 16 bytes",
				tear: func(page []byte, write func([]byte) (int, error)) error {
					_, err := write(page[:16])
					return err
				},
			},
			{
				name: "half page with zeroed checksum",
				tear: func(page []byte, write func([]byte) (int, error)) error {
					var half [disk.PageSize / 2]byte
					copy(half[:16], page[:16])
					_, err := write(half[:])
					return err
				},
			},
			{
				name: "corrupted CRC bytes",
				tear: func(page []byte, write func([]byte) (int, error)) error {
					var corrupt = slices.Clone(page)
					corrupt[32] ^= 0xff
					corrupt[35] ^= 0xaa
					_, err := write(corrupt)
					return err
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var (
					dir   = t.TempDir()
					s     = openVerifiedStore(t, dir)
					v1    = []byte("inline-1")
					v2    = bytes.Repeat([]byte{0xC1}, 512)
					v3    = bytes.Repeat([]byte{0xC2}, 512)
					vPost = bytes.Repeat([]byte{0xC3}, 256)
				)

				if err := s.Put([]byte("k1"), v1); err != nil {
					t.Fatal(err)
				}
				if err := s.Put([]byte("k2"), v2); err != nil {
					t.Fatal(err)
				}

				var (
					g            = s.live.Load().generation
					expectedTxID = g.index.Metadata().TxID
				)

				g.index.SetFaultHooks(nil, nil, func(offset uint64, page []byte, write func([]byte) (int, error)) error {
					if tearErr := tc.tear(page, write); tearErr != nil {
						return tearErr
					}

					return syscall.EIO
				})

				var writeErr = s.write([]tree.Mutation{
					{Key: []byte("k1"), Value: []byte("should-rollback")},
					{Key: []byte("k2"), Value: v3},
					{Key: []byte("k3"), Value: v3},
				})
				g.index.SetFaultHooks(nil, nil, nil)
				if !errors.Is(writeErr, syscall.EIO) {
					t.Fatalf("torn publish error = %v, want EIO", writeErr)
				}
				if !errors.Is(g.index.WriteError(), syscall.EIO) {
					t.Fatalf("WriteError = %v, want EIO", g.index.WriteError())
				}

				// Fail-closed latch must reject subsequent writes until reopen.
				if err := s.Put([]byte("blocked"), []byte("x")); !errors.Is(err, syscall.EIO) {
					t.Fatalf("Put after torn publish = %v, want EIO", err)
				}

				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				var model = map[string][]byte{
					"k1": v1,
					"k2": v2,
				}

				reopened := openVerifiedStore(t, dir)
				if gotTx := reopened.live.Load().generation.index.Metadata().TxID; gotTx != expectedTxID {
					t.Fatalf("recovered TxID = %d, want %d", gotTx, expectedTxID)
				}

				assertOracleMatchesStore(t, 0, reopened, model)

				if err := reopened.Put([]byte("after-recover"), vPost); err != nil {
					t.Fatal(err)
				}
				model["after-recover"] = vPost
				if err := reopened.Compact(); err != nil {
					t.Fatal(err)
				}

				assertOracleMatchesStore(t, 1, reopened, model)
			})
		}
	})

	t.Run("FaultD_CrashMidCompactBeforeCurrentRename", func(t *testing.T) {
		var (
			dir      = t.TempDir()
			crashDir = t.TempDir()
			s        = openVerifiedStore(t, dir)
			model    = make(map[string][]byte)
			errCrash = errors.New("fault D: crash before CURRENT rename")
		)

		for i := range 32 {
			var key = fmt.Sprintf("pre-%02d", i)
			var val = bytes.Repeat([]byte{byte(i + 1)}, 128)
			if i%2 == 0 {
				val = []byte(fmt.Sprintf("inline-%02d", i))
			}
			if err := s.Put([]byte(key), val); err != nil {
				t.Fatal(err)
			}
			model[key] = val
		}

		var (
			oldGenName = filepath.Base(s.live.Load().generation.dir)
			deltaExt   = bytes.Repeat([]byte{0xD1}, 300)
			deltaErr   error
			copyErr    error
			dstGenName string
		)

		s.compactHook = func() error {
			deltaErr = s.write([]tree.Mutation{
				{Key: []byte("pre-00"), Remove: true},
				{Key: []byte("delta-inline"), Value: []byte("phase2-inline")},
				{Key: []byte("delta-ext"), Value: deltaExt},
			})
			return deltaErr
		}
		s.publishManifestHook = func(dst *generation, manifest string) (bool, error) {
			dstGenName = filepath.Base(dst.dir)
			copyErr = copyEntireStoreDir(dir, crashDir)
			return false, errCrash
		}

		var compactErr = s.Compact()
		s.compactHook = nil
		s.publishManifestHook = nil
		if !errors.Is(compactErr, errCrash) || deltaErr != nil || copyErr != nil {
			t.Fatalf("compactErr=%v, deltaErr=%v, copyErr=%v", compactErr, deltaErr, copyErr)
		}

		delete(model, "pre-00")
		model["delta-inline"] = []byte("phase2-inline")
		model["delta-ext"] = deltaExt

		// Verify crash snapshot contains the orphan new generation directory.
		if _, err := os.Stat(filepath.Join(crashDir, dstGenName)); err != nil {
			t.Fatalf("expected orphan generation dir %q in crashDir: %v", dstGenName, err)
		}

		reopened := openVerifiedStore(t, crashDir)
		if gotGen := filepath.Base(reopened.live.Load().generation.dir); gotGen != oldGenName {
			t.Fatalf("booted generation = %q, want old generation %q", gotGen, oldGenName)
		}

		assertOracleMatchesStore(t, 0, reopened, model)

		// Subsequent writes and Compact must succeed cleanly despite the orphan dir.
		var postVal = bytes.Repeat([]byte{0xD2}, 256)
		if err := reopened.Put([]byte("post-crash"), postVal); err != nil {
			t.Fatal(err)
		}
		model["post-crash"] = postVal
		if err := reopened.Compact(); err != nil {
			t.Fatal(err)
		}

		assertOracleMatchesStore(t, 1, reopened, model)
	})

	t.Run("FaultD_CrashMidCompactAfterCurrentRename", func(t *testing.T) {
		var (
			dir      = t.TempDir()
			crashDir = t.TempDir()
			s        = openVerifiedStore(t, dir)
			model    = make(map[string][]byte)
		)

		for i := range 32 {
			var key = fmt.Sprintf("pre-%02d", i)
			var val = bytes.Repeat([]byte{byte(i + 1)}, 128)
			if i%2 == 0 {
				val = []byte(fmt.Sprintf("inline-%02d", i))
			}
			if err := s.Put([]byte(key), val); err != nil {
				t.Fatal(err)
			}
			model[key] = val
		}

		var (
			oldGenName = filepath.Base(s.live.Load().generation.dir)
			deltaExt   = bytes.Repeat([]byte{0xD3}, 384)
			deltaErr   error
			copyErr    error
			dstGenName string
		)

		s.compactHook = func() error {
			deltaErr = s.write([]tree.Mutation{
				{Key: []byte("pre-01"), Remove: true},
				{Key: []byte("pre-02"), Value: deltaExt},
				{Key: []byte("delta-inline"), Value: []byte("phase2-inline")},
				{Key: []byte("delta-ext"), Value: deltaExt},
			})
			return deltaErr
		}
		s.publishManifestHook = func(dst *generation, manifest string) (bool, error) {
			dstGenName = filepath.Base(dst.dir)
			var renamed, pubErr = dst.publishManifest(manifest)
			if pubErr == nil && renamed {
				copyErr = copyEntireStoreDir(dir, crashDir)
			}

			return renamed, pubErr
		}

		var compactErr = s.Compact()
		s.compactHook = nil
		s.publishManifestHook = nil
		if compactErr != nil || deltaErr != nil || copyErr != nil {
			t.Fatalf("compactErr=%v, deltaErr=%v, copyErr=%v", compactErr, deltaErr, copyErr)
		}

		delete(model, "pre-01")
		model["pre-02"] = deltaExt
		model["delta-inline"] = []byte("phase2-inline")
		model["delta-ext"] = deltaExt

		// Verify crash snapshot contains BOTH old and new generation dirs.
		if _, err := os.Stat(filepath.Join(crashDir, oldGenName)); err != nil {
			t.Fatalf("expected old generation dir %q in crashDir: %v", oldGenName, err)
		}

		reopened := openVerifiedStore(t, crashDir)
		if gotGen := filepath.Base(reopened.live.Load().generation.dir); gotGen != dstGenName {
			t.Fatalf("booted generation = %q, want new generation %q", gotGen, dstGenName)
		}

		assertOracleMatchesStore(t, 0, reopened, model)

		var postVal = bytes.Repeat([]byte{0xD4}, 256)
		if err := reopened.Put([]byte("post-crash"), postVal); err != nil {
			t.Fatal(err)
		}
		model["post-crash"] = postVal
		if err := reopened.Compact(); err != nil {
			t.Fatal(err)
		}

		assertOracleMatchesStore(t, 1, reopened, model)
	})

	t.Run("FaultE_ENOSPCAndEIOFailClosedLatching", func(t *testing.T) {
		var errTypes = []struct {
			name string
			err  error
		}{
			{name: "ENOSPC", err: syscall.ENOSPC},
			{name: "EIO", err: syscall.EIO},
		}

		for _, et := range errTypes {
			t.Run("disk_pwrite_"+et.name, func(t *testing.T) {
				var (
					dir   = t.TempDir()
					s     = openVerifiedStore(t, dir)
					v1    = []byte("seed-inline")
					v2    = bytes.Repeat([]byte{0xE1}, 512)
					model = map[string][]byte{"k1": v1, "k2": v2}
				)

				if err := s.Put([]byte("k1"), v1); err != nil {
					t.Fatal(err)
				}
				if err := s.Put([]byte("k2"), v2); err != nil {
					t.Fatal(err)
				}

				var g = s.live.Load().generation
				g.index.SetFaultHooks(func(offset uint64, pages []byte) error {
					return et.err
				}, nil, nil)

				if err := s.Put([]byte("k3"), bytes.Repeat([]byte{0xE2}, 256)); !errors.Is(err, et.err) {
					t.Fatalf("Put error = %v, want %v", err, et.err)
				}
				if !errors.Is(g.index.WriteError(), et.err) {
					t.Fatalf("WriteError = %v, want %v", g.index.WriteError(), et.err)
				}

				// Even after clearing the fault hook, latched writeErr must reject all writes.
				g.index.SetFaultHooks(nil, nil, nil)
				if err := s.Put([]byte("k4"), []byte("blocked")); !errors.Is(err, et.err) {
					t.Fatalf("Put after latch = %v, want %v", err, et.err)
				}
				if err := s.Delete([]byte("k1")); !errors.Is(err, et.err) {
					t.Fatalf("Delete after latch = %v, want %v", err, et.err)
				}
				if err := s.Compact(); !errors.Is(err, et.err) {
					t.Fatalf("Compact after latch = %v, want %v", err, et.err)
				}

				assertOracleMatchesStore(t, 0, s, model)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				reopened := openVerifiedStore(t, dir)
				assertOracleMatchesStore(t, 1, reopened, model)

				if err := reopened.Put([]byte("k-recovered"), v2); err != nil {
					t.Fatal(err)
				}
				model["k-recovered"] = v2
				assertOracleMatchesStore(t, 2, reopened, model)
			})

			t.Run("disk_sync_"+et.name, func(t *testing.T) {
				var (
					dir   = t.TempDir()
					s     = openVerifiedStore(t, dir)
					v1    = []byte("seed-inline")
					v2    = bytes.Repeat([]byte{0xE3}, 512)
					model = map[string][]byte{"k1": v1, "k2": v2}
				)

				if err := s.Put([]byte("k1"), v1); err != nil {
					t.Fatal(err)
				}
				if err := s.Put([]byte("k2"), v2); err != nil {
					t.Fatal(err)
				}

				var g = s.live.Load().generation
				g.index.SetFaultHooks(nil, func() error {
					return et.err
				}, nil)

				if err := s.Put([]byte("k3"), bytes.Repeat([]byte{0xE4}, 256)); !errors.Is(err, et.err) {
					t.Fatalf("Put error = %v, want %v", err, et.err)
				}
				if !errors.Is(g.index.WriteError(), et.err) {
					t.Fatalf("WriteError = %v, want %v", g.index.WriteError(), et.err)
				}

				// Clear hook and confirm fail-closed latch rejects subsequent writes.
				g.index.SetFaultHooks(nil, nil, nil)
				if err := s.Put([]byte("k4"), []byte("blocked")); !errors.Is(err, et.err) {
					t.Fatalf("Put after latch = %v, want %v", err, et.err)
				}
				if err := s.Delete([]byte("k1")); !errors.Is(err, et.err) {
					t.Fatalf("Delete after latch = %v, want %v", err, et.err)
				}
				if err := s.Compact(); !errors.Is(err, et.err) {
					t.Fatalf("Compact after latch = %v, want %v", err, et.err)
				}

				assertOracleMatchesStore(t, 0, s, model)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				reopened := openVerifiedStore(t, dir)
				assertOracleMatchesStore(t, 1, reopened, model)

				if err := reopened.Put([]byte("k-recovered"), v2); err != nil {
					t.Fatal(err)
				}
				model["k-recovered"] = v2
				assertOracleMatchesStore(t, 2, reopened, model)
			})

			t.Run("disk_superblock_sync_"+et.name, func(t *testing.T) {
				var (
					dir   = t.TempDir()
					s     = openVerifiedStore(t, dir)
					v1    = []byte("seed-inline")
					v2    = bytes.Repeat([]byte{0xEB}, 512)
					v3    = bytes.Repeat([]byte{0xEC}, 256)
					model = map[string][]byte{"k1": v1, "k2": v2}
				)

				if err := s.Put([]byte("k1"), v1); err != nil {
					t.Fatal(err)
				}
				if err := s.Put([]byte("k2"), v2); err != nil {
					t.Fatal(err)
				}

				var (
					g     = s.live.Load().generation
					calls atomic.Int32
				)

				// First sync is syncData (succeeds); second sync is superblock sync (fails).
				g.index.SetFaultHooks(nil, func() error {
					if calls.Add(1) == 2 {
						return et.err
					}

					return nil
				}, nil)

				if err := s.Put([]byte("k3"), v3); !errors.Is(err, et.err) {
					t.Fatalf("Put error = %v, want %v", err, et.err)
				}
				if !errors.Is(g.index.WriteError(), et.err) {
					t.Fatalf("WriteError = %v, want %v", g.index.WriteError(), et.err)
				}

				// Clear hook and confirm fail-closed latch rejects subsequent writes.
				g.index.SetFaultHooks(nil, nil, nil)
				if err := s.Put([]byte("k4"), []byte("blocked")); !errors.Is(err, et.err) {
					t.Fatalf("Put after latch = %v, want %v", err, et.err)
				}
				if err := s.Compact(); !errors.Is(err, et.err) {
					t.Fatalf("Compact after latch = %v, want %v", err, et.err)
				}

				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				// Superblock was written before sync failed, so reopen recovers cleanly
				// to either pre-batch or post-batch state with valid checksums.
				reopened := openVerifiedStore(t, dir)
				if _, err := reopened.Get([]byte("k3")); err == nil {
					model["k3"] = v3
				}
				assertOracleMatchesStore(t, 1, reopened, model)

				if err := reopened.Put([]byte("k-recovered"), v2); err != nil {
					t.Fatal(err)
				}
				model["k-recovered"] = v2
				assertOracleMatchesStore(t, 2, reopened, model)
			})

			t.Run("valuelog_pwrite_"+et.name, func(t *testing.T) {
				var (
					dir   = t.TempDir()
					s     = openVerifiedStore(t, dir)
					v1    = []byte("seed-inline")
					v2    = bytes.Repeat([]byte{0xE5}, 512)
					model = map[string][]byte{"k1": v1, "k2": v2}
				)

				if err := s.Put([]byte("k1"), v1); err != nil {
					t.Fatal(err)
				}
				if err := s.Put([]byte("k2"), v2); err != nil {
					t.Fatal(err)
				}

				var (
					g        = s.live.Load().generation
					beforeSB = readGenerationSuperblocks(t, g.dir)
					calls    atomic.Int32
				)

				g.values.SetFaultHooks(func(offset uint64, records []byte) (int, error) {
					calls.Add(1)
					return 0, et.err
				}, nil)

				if err := s.Put([]byte("k3"), bytes.Repeat([]byte{0xE6}, 256)); !errors.Is(err, et.err) {
					t.Fatalf("Put error = %v, want %v", err, et.err)
				}
				if err := s.Put([]byte("k4"), bytes.Repeat([]byte{0xE7}, 256)); !errors.Is(err, et.err) {
					t.Fatalf("second Put error = %v, want %v", err, et.err)
				}
				if calls.Load() != 2 {
					t.Fatalf("valuelog write hook calls = %d, want 2", calls.Load())
				}
				if gotSB := readGenerationSuperblocks(t, g.dir); !bytes.Equal(gotSB, beforeSB) {
					t.Fatal("valuelog pwrite error modified index superblocks")
				}

				g.values.SetFaultHooks(nil, nil)
				assertOracleMatchesStore(t, 0, s, model)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				reopened := openVerifiedStore(t, dir)
				assertOracleMatchesStore(t, 1, reopened, model)

				if err := reopened.Put([]byte("k-recovered"), v2); err != nil {
					t.Fatal(err)
				}
				model["k-recovered"] = v2
				assertOracleMatchesStore(t, 2, reopened, model)
			})

			t.Run("valuelog_sync_"+et.name, func(t *testing.T) {
				var (
					dir   = t.TempDir()
					s     = openVerifiedStore(t, dir)
					v1    = []byte("seed-inline")
					v2    = bytes.Repeat([]byte{0xE8}, 512)
					model = map[string][]byte{"k1": v1, "k2": v2}
				)

				if err := s.Put([]byte("k1"), v1); err != nil {
					t.Fatal(err)
				}
				if err := s.Put([]byte("k2"), v2); err != nil {
					t.Fatal(err)
				}

				var (
					g        = s.live.Load().generation
					beforeSB = readGenerationSuperblocks(t, g.dir)
				)

				g.values.SetFaultHooks(nil, func() error {
					return et.err
				})

				if err := s.Put([]byte("k3"), bytes.Repeat([]byte{0xE9}, 256)); !errors.Is(err, et.err) {
					t.Fatalf("Put error = %v, want %v", err, et.err)
				}
				if err := s.Put([]byte("k4"), bytes.Repeat([]byte{0xEA}, 256)); !errors.Is(err, et.err) {
					t.Fatalf("second Put error = %v, want %v", err, et.err)
				}
				if gotSB := readGenerationSuperblocks(t, g.dir); !bytes.Equal(gotSB, beforeSB) {
					t.Fatal("valuelog sync error modified index superblocks")
				}

				g.values.SetFaultHooks(nil, nil)
				assertOracleMatchesStore(t, 0, s, model)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}

				reopened := openVerifiedStore(t, dir)
				assertOracleMatchesStore(t, 1, reopened, model)

				if err := reopened.Put([]byte("k-recovered"), v2); err != nil {
					t.Fatal(err)
				}
				model["k-recovered"] = v2
				assertOracleMatchesStore(t, 2, reopened, model)
			})
		}
	})
}

func openVerifiedStore(t *testing.T, dir string) (s *Store) {
	t.Helper()
	var err error
	if s, err = NewStoreWithOptions(dir, Options{VerifyValueChecksum: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := s.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	return s
}

func assertOracleMatchesStore(t *testing.T, cycle int, s *Store, oracle map[string][]byte) {
	t.Helper()
	var sortedKeys = make([]string, 0, len(oracle))
	for k := range oracle {
		sortedKeys = append(sortedKeys, k)
	}

	slices.Sort(sortedKeys)

	for _, k := range sortedKeys {
		var got, err = s.Get([]byte(k))
		if err != nil {
			t.Fatalf("cycle %d: Get(%q): %v", cycle, k, err)
		}
		if !bytes.Equal(got, oracle[k]) {
			t.Fatalf("cycle %d: Get(%q) mismatch: got %d bytes, want %d bytes", cycle, k, len(got), len(oracle[k]))
		}
	}

	var it, err = s.Scan(nil, nil)
	if err != nil {
		t.Fatalf("cycle %d: Scan: %v", cycle, err)
	}

	var idx int
	for k, _ := it.Next(); k != nil; k, _ = it.Next() {
		if idx >= len(sortedKeys) {
			_ = it.Close()
			t.Fatalf("cycle %d: Scan returned extra key %q (expected %d keys)", cycle, string(it.Key()), len(sortedKeys))
		}

		var wantKey = sortedKeys[idx]
		if gotKey := string(it.Key()); gotKey != wantKey {
			_ = it.Close()
			t.Fatalf("cycle %d: Scan key[%d] = %q, want %q", cycle, idx, gotKey, wantKey)
		}
		if !bytes.Equal(it.Value(), oracle[wantKey]) {
			_ = it.Close()
			t.Fatalf("cycle %d: Scan value[%q] mismatch", cycle, wantKey)
		}
		idx++
	}

	if closeErr := errors.Join(it.Err(), it.Close()); closeErr != nil {
		t.Fatalf("cycle %d: Scan close: %v", cycle, closeErr)
	}
	if idx != len(sortedKeys) {
		t.Fatalf("cycle %d: Scan returned %d keys, want %d", cycle, idx, len(sortedKeys))
	}
}

func copyEntireStoreDir(srcDir, dstDir string) (err error) {
	var entries []os.DirEntry
	if entries, err = os.ReadDir(srcDir); err != nil {
		return err
	}

	for _, entry := range entries {
		var name = entry.Name()
		if name == "LOCK" {
			continue
		}

		var (
			srcPath = filepath.Join(srcDir, name)
			dstPath = filepath.Join(dstDir, name)
		)

		switch entry.IsDir() {
		case true:
			if err = os.MkdirAll(dstPath, 0o700); err != nil {
				return err
			}
			if err = copyEntireStoreDir(srcPath, dstPath); err != nil {
				return err
			}
		default:
			var data []byte
			if data, err = os.ReadFile(srcPath); err != nil {
				return err
			}
			if err = os.WriteFile(dstPath, data, 0o600); err != nil {
				return err
			}
		}
	}

	return nil
}
