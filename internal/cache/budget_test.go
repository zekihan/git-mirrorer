package cache

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zekihan/git-mirrorer/internal/cachefs"
	"github.com/zekihan/git-mirrorer/internal/git"
	"github.com/zekihan/git-mirrorer/internal/testutil"
)

func TestBudgetScanRetriesOnlyFileInstability(t *testing.T) {
	for _, failures := range []int{0, 1, 2, 3} {
		t.Run(fmt.Sprint(failures), func(t *testing.T) {
			root := testutil.TempDir(t)
			writeFixture(t, filepath.Join(root, repositoryDirName, "objects", "ab", strings.Repeat("c", 38)), []byte("payload"))
			calls := 0
			used, err := retryScan(t.Context(), func() (usage, error) {
				calls++
				if calls <= failures {
					return usage{1000, 1000, 1000}, fmt.Errorf("wrapped: %w", cachefs.ErrFileChanged)
				}
				return scan(t.Context(), root, usage{7, 4, 1})
			})
			if failures == 3 {
				if calls != 3 || !errors.Is(err, cachefs.ErrFileChanged) {
					t.Fatalf("unbounded churn: calls=%d err=%v", calls, err)
				}
			} else if err != nil || calls != failures+1 || used != (usage{7, 4, 1}) {
				t.Fatalf("accounting did not restart: calls=%d used=%+v err=%v", calls, used, err)
			}
		})
	}
	for _, failure := range []error{errors.New("symlinked cache entry"), errors.New("cache contains a special file"), errors.New("cache directory identity changed"), errors.New("cache byte budget exceeded"), os.ErrPermission} {
		calls := 0
		_, err := retryScan(t.Context(), func() (usage, error) {
			calls++
			return usage{}, failure
		})
		if calls != 1 || !errors.Is(err, failure) {
			t.Fatalf("retried permanent failure: calls=%d err=%v", calls, err)
		}
	}
}

func TestBudgetScanRetryKeepsDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	_, err := retryScan(ctx, func() (usage, error) {
		calls++
		cancel()
		return usage{}, cachefs.ErrFileChanged
	})
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("retried canceled scan: calls=%d err=%v", calls, err)
	}
}

func TestBudgetCheckRetriesAtomicReplacement(t *testing.T) {
	for _, scope := range []string{"total", "source"} {
		for _, tc := range []struct {
			name      string
			failures  int
			payload   string
			wantError string
		}{
			{"one-replacement", 1, "new", ""},
			{"two-replacements", 2, "new", ""},
			{"continuous-churn", 3, "new", "identity changed"},
			{"oversized-replacement", 1, "oversized", "byte budget"},
		} {
			t.Run(scope+"/"+tc.name, func(t *testing.T) {
				lease := acquireTestLease(t, testutil.TempDir(t), "active")
				target := filepath.Join(lease.entry, "FETCH_HEAD")
				writeFixture(t, target, []byte("x"))
				staging := filepath.Join(testutil.TempDir(t), "replacement")
				limits := DefaultLimits()
				limits.SourceBytes = 3
				limits.TotalBytes = 3
				scanRoot := filepath.Dir(lease.entry)
				if scope == "source" {
					scanRoot = lease.entry
					limits.TotalBytes = 100
				}
				originalWalk := walkTree
				t.Cleanup(func() { walkTree = originalWalk })
				attempts, replacements := 0, 0
				walkTree = func(ctx context.Context, root string, maxEntries int64, visit func(string, os.FileInfo) error) (int64, error) {
					if root != scanRoot {
						return originalWalk(ctx, root, maxEntries, visit)
					}
					attempts++
					return originalWalk(ctx, root, maxEntries, func(path string, info os.FileInfo) error {
						if err := visit(path, info); err != nil {
							return err
						}
						if path != target || attempts > tc.failures {
							return nil
						}
						// Fail after partial accounting and a real rename. cachefs tests
						// separately force the Lstat/Open boundary that emits this error.
						writeFixture(t, staging, []byte(tc.payload))
						done := make(chan error, 1)
						go func() { done <- os.Rename(staging, path) }()
						if err := <-done; err != nil {
							return err
						}
						replacements++
						return cachefs.ErrFileChanged
					})
				}
				err := lease.checkBudget(t.Context(), limits)
				if attempts != min(tc.failures+1, 3) || replacements != tc.failures {
					t.Fatalf("retry wiring: attempts=%d replacements=%d err=%v", attempts, replacements, err)
				}
				if tc.wantError == "" {
					if err != nil {
						t.Fatalf("atomic replacement failed budget check: %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), scope+" cache") || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected %s cache: %s; got %v", scope, tc.wantError, err)
				}
				if (tc.failures == 3) != errors.Is(err, cachefs.ErrFileChanged) {
					t.Fatalf("unexpected retry exhaustion: %v", err)
				}
			})
		}
	}
}

func acquireTestLease(t *testing.T, state, source string) *Lease {
	t.Helper()
	lease, err := Acquire(state, source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	return lease
}

func writeFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func packHeader(objects uint32) []byte {
	header := make([]byte, 12)
	copy(header, "PACK")
	binary.BigEndian.PutUint32(header[4:], 2)
	binary.BigEndian.PutUint32(header[8:], objects)
	return header
}

func TestBudgetPreflightIncludesIdleSourcesAndAbandonedClones(t *testing.T) {
	for _, name := range []string{"idle", ".clone-abandoned"} {
		t.Run(name, func(t *testing.T) {
			lease := acquireTestLease(t, testutil.TempDir(t), "active")
			limits := DefaultLimits()
			limits.SourceBytes = 16
			limits.TotalBytes = 32
			writeFixture(t, filepath.Join(filepath.Dir(lease.entry), name, "data"), make([]byte, 33))
			called := false
			err := lease.Mutate(t.Context(), limits, time.Second, func(context.Context) error { called = true; return nil })
			if err == nil || !strings.Contains(err.Error(), "total cache") || called {
				t.Fatalf("preflight: called=%v err=%v", called, err)
			}
		})
	}
}

func TestBudgetStopsGrowingOperationAndReleasesLock(t *testing.T) {
	lease := acquireTestLease(t, testutil.TempDir(t), "active")
	limits := DefaultLimits()
	limits.SourceBytes = 16
	limits.TotalBytes = 128
	start := time.Now()
	err := lease.Mutate(t.Context(), limits, 2*time.Second, func(ctx context.Context) error {
		writeFixture(t, filepath.Join(lease.entry, "oversized"), make([]byte, 17))
		<-ctx.Done()
		return ctx.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "source cache") || time.Since(start) > time.Second {
		t.Fatalf("growth monitor: %v (%v)", err, time.Since(start))
	}
	if err := os.Remove(filepath.Join(lease.entry, "oversized")); err != nil {
		t.Fatal(err)
	}
	if err := lease.Mutate(t.Context(), limits, time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("accounting lock leaked: %v", err)
	}
}

func TestBudgetChecksCompletedFastWritesAndReserve(t *testing.T) {
	lease := acquireTestLease(t, testutil.TempDir(t), "active")
	limits := DefaultLimits()
	limits.SourceBytes = 16
	err := lease.Mutate(t.Context(), limits, time.Second, func(context.Context) error {
		writeFixture(t, filepath.Join(lease.entry, "fast"), make([]byte, 17))
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "byte budget") {
		t.Fatalf("postflight: %v", err)
	}
	limits = DefaultLimits()
	limits.ReserveBytes = 1 << 62
	called := false
	err = lease.Mutate(t.Context(), limits, time.Second, func(context.Context) error { called = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "reserve") || called {
		t.Fatalf("reserve: %v called=%v", err, called)
	}
}

func TestBudgetCountsIncomingPackObjects(t *testing.T) {
	for _, scope := range []string{"total", "source"} {
		t.Run(scope, func(t *testing.T) {
			lease := acquireTestLease(t, testutil.TempDir(t), "active")
			limits := DefaultLimits()
			limits.SourceObjects = 100
			limits.TotalObjects = 200
			objects := uint32(101)
			if scope == "total" {
				objects = 201
			}
			// index-pack --stdin writes this header before finalizing the pack.
			header := packHeader(objects)
			incoming := filepath.Join(lease.Path, "objects", "pack", "tmp_pack_ABC123")
			writeFixture(t, incoming, header[:11])
			if err := lease.checkBudget(t.Context(), limits); err != nil {
				t.Fatalf("partial pack header: %v", err)
			}
			writeFixture(t, incoming, header)
			if err := lease.checkBudget(t.Context(), limits); err == nil || !strings.Contains(err.Error(), scope+" cache: cache object budget exceeded") {
				t.Fatalf("pack declares %d objects before finalization: %v", objects, err)
			}
		})
	}
}

func TestBudgetCountsFinalizingPackOnce(t *testing.T) {
	root := testutil.TempDir(t)
	packDir := filepath.Join(root, repositoryDirName, "objects", "pack")
	incoming := filepath.Join(packDir, "tmp_pack_ABC123")
	writeFixture(t, incoming, packHeader(100))
	// Git may link the final filename before unlinking the temporary name.
	if err := os.Link(incoming, filepath.Join(packDir, "pack-finalized.pack")); err != nil {
		t.Fatal(err)
	}
	limit := usage{1 << 20, 1000, 100}
	if used, err := scan(t.Context(), root, limit); err != nil || used.objects != 100 {
		t.Fatalf("one pack under two names: %+v %v", used, err)
	}
	writeFixture(t, filepath.Join(packDir, "pack-distinct.pack"), packHeader(1))
	if _, err := scan(t.Context(), root, limit); err == nil || !strings.Contains(err.Error(), "object budget") {
		t.Fatalf("distinct pack did not count: %v", err)
	}
}

func TestBudgetIgnoresObjectLikeFilesOutsideRepository(t *testing.T) {
	root := testutil.TempDir(t)
	writeFixture(t, filepath.Join(root, "refs", "objects", "ab", strings.Repeat("c", 38)), nil)
	writeFixture(t, filepath.Join(root, "refs", "objects", "pack", "release.pack"), packHeader(1))
	if used, err := scan(t.Context(), root, usage{1 << 20, 1000, 100}); err != nil || used.objects != 0 {
		t.Fatalf("object accounting outside repo.git: %+v, %v", used, err)
	}
}

func TestBudgetLockWaitHasDeadline(t *testing.T) {
	lease := acquireTestLease(t, testutil.TempDir(t), "active")
	path := filepath.Join(filepath.Dir(filepath.Dir(lease.entry)), "locks", "budget.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	called := false
	err = lease.Mutate(t.Context(), DefaultLimits(), 20*time.Millisecond, func(context.Context) error { called = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) || called {
		t.Fatalf("lock wait: %v called=%v", err, called)
	}
}

func TestStreamingScanEntryDeadlineObjectAndSymlinkLimits(t *testing.T) {
	root := testutil.TempDir(t)
	for i := range 256 {
		writeFixture(t, filepath.Join(root, fmt.Sprintf("%04d", i)), nil)
	}
	if used, err := scan(t.Context(), root, usage{1 << 20, 10, 100}); err == nil || used.entries != 11 {
		t.Fatalf("entry bound: %+v %v", used, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	if _, err := scan(ctx, root, usage{1 << 20, 1000, 100}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
	root = testutil.TempDir(t)
	writeFixture(t, filepath.Join(root, repositoryDirName, "objects", "pack", "pack-test.pack"), packHeader(101))
	if _, err := scan(t.Context(), root, usage{1 << 20, 1000, 100}); err == nil || !strings.Contains(err.Error(), "object budget") {
		t.Fatalf("pack objects: %v", err)
	}
	root = testutil.TempDir(t)
	writeFixture(t, filepath.Join(root, repositoryDirName, "objects", "ab", strings.Repeat("c", 38)), nil)
	if used, err := scan(t.Context(), root, usage{1 << 20, 1000, 100}); err != nil || used.objects != 1 {
		t.Fatalf("loose objects: %+v %v", used, err)
	}
	if err := os.Symlink(testutil.TempDir(t), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := scan(t.Context(), root, usage{1 << 20, 1000, 100}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink: %v", err)
	}
}

func TestCloneBudgetFailureDoesNotPublish(t *testing.T) {
	testutil.Isolate(t)
	source := testutil.Repository(t, false)
	testutil.Commit(t, source, "data", strings.Repeat("a", 100))
	client, err := git.New(t.Context(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	lease := acquireTestLease(t, testutil.TempDir(t), source)
	limits := DefaultLimits()
	limits.SourceBytes = 1
	lease.SetLimits(limits)
	err = lease.Mutate(t.Context(), limits, 5*time.Second, func(ctx context.Context) error { _, err := lease.Prepare(ctx, client); return err })
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("clone limit: %v", err)
	}
	if _, err := os.Lstat(lease.entry); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversize clone published: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(lease.entry))
	if err != nil || len(entries) != 0 {
		t.Fatalf("clone leaked: %v %v", entries, err)
	}
}

func TestCloneOverTotalBudgetDoesNotBlockOtherSources(t *testing.T) {
	testutil.Isolate(t)
	source := testutil.Repository(t, false)
	testutil.Commit(t, source, "data", "snapshot")
	client, err := git.New(t.Context(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	state := testutil.TempDir(t)
	lease := acquireTestLease(t, state, source)
	limits := DefaultLimits()
	limits.SourceBytes, limits.TotalBytes = 1<<20, 1<<20
	lease.SetLimits(limits)
	other := acquireTestLease(t, state, "other")
	writeFixture(t, filepath.Join(other.entry, "data"), make([]byte, limits.TotalBytes-1))
	err = lease.Mutate(t.Context(), limits, 5*time.Second, func(ctx context.Context) error {
		_, err := lease.Prepare(ctx, client)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "total cache: cache byte budget exceeded") {
		t.Fatalf("expected total budget failure, got %v", err)
	}
	if _, err := os.Lstat(lease.entry); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("over-budget clone published: %v", err)
	}
	if err := other.Mutate(t.Context(), limits, time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("failed clone blocked another source: %v", err)
	}
}

func TestOwnershipMetadataReadIsBounded(t *testing.T) {
	lease := acquireTestLease(t, testutil.TempDir(t), "source")
	writeFixture(t, filepath.Join(lease.entry, "metadata.json"), make([]byte, 64*1024+1))
	if err := lease.validateMetadata(t.Context()); err == nil || !strings.Contains(err.Error(), "metadata size") {
		t.Fatalf("metadata bound: %v", err)
	}
}

func TestBudgetRejectsUnsafeStateDirectoryAndLock(t *testing.T) {
	state := testutil.TempDir(t)
	if err := os.Chmod(state, 0o777); err != nil {
		t.Fatal(err)
	}
	if lease, err := Acquire(state, "source"); err == nil {
		lease.Close()
		t.Fatal("accepted writable shared state")
	}
	lease := acquireTestLease(t, testutil.TempDir(t), "source")
	lock := filepath.Join(filepath.Dir(filepath.Dir(lease.entry)), "locks", "budget.lock")
	if err := os.Symlink(filepath.Join(testutil.TempDir(t), "target"), lock); err != nil {
		t.Fatal(err)
	}
	called := false
	err := lease.Mutate(t.Context(), DefaultLimits(), time.Second, func(context.Context) error { called = true; return nil })
	if err == nil || called {
		t.Fatalf("symlinked budget lock: %v called=%v", err, called)
	}
}

func TestCleanupRequiresLiveSourceLease(t *testing.T) {
	lease := acquireTestLease(t, testutil.TempDir(t), "source")
	payload := filepath.Join(lease.Path, "lfs", "objects", "payload")
	writeFixture(t, payload, []byte("required"))
	if err := ForPath(lease.Path).ClearLFS(t.Context(), DefaultLimits()); err == nil {
		t.Fatal("cleanup without source lease accepted")
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease.ClearLFS(t.Context(), DefaultLimits()); err == nil {
		t.Fatal("cleanup with closed source lease accepted")
	}
	if err := lease.Reclaim(t.Context(), nil); err == nil {
		t.Fatal("Git reclamation with closed source lease accepted")
	}
	if got, err := os.ReadFile(payload); err != nil || string(got) != "required" {
		t.Fatalf("unleased cleanup touched payload: %q %v", got, err)
	}
}

func TestAccountingLockRejectsUnsafeModeAndHardlink(t *testing.T) {
	for _, kind := range []string{"mode", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			state := testutil.TempDir(t)
			lease, err := Acquire(state, "source")
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			path := filepath.Join(state, "locks", "budget.lock")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if kind == "mode" {
				if err := os.Chmod(path, 0o666); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Link(path, path+".alias"); err != nil {
				t.Fatal(err)
			}
			called := false
			err = lease.Mutate(t.Context(), DefaultLimits(), time.Second, func(context.Context) error { called = true; return nil })
			if err == nil || called {
				t.Fatalf("unsafe accounting lock used: %v %v", called, err)
			}
		})
	}
}
