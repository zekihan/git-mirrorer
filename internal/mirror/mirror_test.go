package mirror

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/git-mirrorer/internal/cache"
	"github.com/zekihan/git-mirrorer/internal/config"
	"github.com/zekihan/git-mirrorer/internal/git"
	"github.com/zekihan/git-mirrorer/internal/testutil"
)

func configured(t *testing.T, source string, destinations ...string) config.Config {
	t.Helper()
	repo := config.Repository{Name: "source", Source: source}
	for i, dest := range destinations {
		repo.Destinations = append(repo.Destinations, config.Destination{Name: fmt.Sprintf("dest-%d", i), URL: dest})
	}
	return config.Config{StateDir: testutil.TempDir(t), Concurrency: 2, OperationTimeout: 10 * time.Second, Repositories: []config.Repository{repo}}
}

func realRunner(t *testing.T, cfg config.Config) *Runner {
	t.Helper()
	client, err := git.New(t.Context(), cfg.OperationTimeout)
	if err != nil {
		t.Fatal(err)
	}
	return &Runner{Config: cfg, Git: CachedGit{Client: client, StateDir: cfg.StateDir, Limits: cfg.Cache, Timeout: cfg.OperationTimeout}}
}

func TestPartialFailureAndStaleCache(t *testing.T) {
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Commit(t, source, "a", "one")
	cfg := configured(t, source, filepath.Join(testutil.TempDir(t), "missing"), dest)
	runner := realRunner(t, cfg)
	result := runner.Run(t.Context())
	if result.Outcome != Failed || result.Totals.Failed != 1 || result.Totals.Succeeded != 1 || result.Totals.Attempted != 2 {
		t.Fatalf("partial result: %+v", result)
	}
	testutil.EqualRefs(t, source, dest)
	before := testutil.Refs(t, dest)
	if err := os.Rename(source, source+"-offline"); err != nil {
		t.Fatal(err)
	}
	result = runner.Run(t.Context())
	if result.Totals.Skipped != 2 || result.Totals.Attempted != 0 || result.Sources[0].Error.Stage != "fetch" {
		t.Fatalf("stale cache result: %+v", result)
	}
	if testutil.Refs(t, dest) != before {
		t.Fatal("pushed after failed source refresh")
	}
}

func TestShallowRefreshCannotPublishStaleRefs(t *testing.T) {
	testutil.Isolate(t)
	upstream := testutil.Repository(t, false)
	first := testutil.Commit(t, upstream, "data", "one")
	source := filepath.Join(testutil.TempDir(t), "source.git")
	testutil.Git(t, upstream, "clone", "--bare", "--no-local", upstream, source)
	dest := testutil.Repository(t, true)
	runner := realRunner(t, configured(t, source, dest))
	if result := runner.Run(t.Context()); result.Outcome != Succeeded {
		t.Fatalf("initial mirror: %+v", result)
	}
	testutil.EqualRefs(t, source, dest)

	// A shallow replacement cannot supply the full history of the new tip.
	testutil.Commit(t, upstream, "data", "two")
	testutil.Commit(t, upstream, "data", "three")
	if err := os.Rename(source, source+".full"); err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, upstream, "clone", "--bare", "--no-local", "--depth=1", upstream, source)
	testutil.Git(t, dest, "update-ref", "refs/tags/keep", first)
	before := testutil.Refs(t, dest)
	result := runner.Run(t.Context())
	if got := testutil.Refs(t, dest); got != before {
		t.Errorf("incomplete fetch changed destination refs:\nbefore:\n%s\nafter:\n%s", before, got)
	}
	if result.Outcome != Failed || result.Sources[0].Refresh != Failed || result.Sources[0].Error == nil || result.Sources[0].Error.Stage != "fetch" ||
		result.Totals.Skipped != 1 || result.Totals.Attempted != 0 {
		t.Fatalf("shallow refresh: %+v", result)
	}

	testutil.Git(t, source, "fetch", "--unshallow", upstream, "+refs/heads/*:refs/heads/*")
	if result := runner.Run(t.Context()); result.Outcome != Succeeded {
		t.Fatalf("full refresh: %+v, source error: %+v", result, result.Sources[0].Error)
	}
	testutil.EqualRefs(t, source, dest)
}

func TestEmptySnapshotPrunesRefsVisibleToReceivePack(t *testing.T) {
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, true), testutil.Repository(t, true)
	ref := "refs/tags/stale"
	object := testutil.Git(t, dest, "hash-object", "-w", "--stdin")
	testutil.Git(t, dest, "update-ref", ref, object)
	testutil.Git(t, dest, "config", "uploadpack.hideRefs", ref)
	if refs := testutil.Git(t, source, "ls-remote", "--refs", dest); refs != "" {
		t.Fatalf("upload-pack advertised stale ref: %s", refs)
	}

	runner := realRunner(t, configured(t, source, dest))
	result := runner.Run(t.Context())
	if result.Outcome != Succeeded {
		t.Fatalf("mirror did not succeed: %+v, destination: %+v", result, result.Sources[0].Destinations[0].Error)
	}
	testutil.EqualRefs(t, source, dest)
	if deleted := result.Sources[0].Destinations[0].Changes.Deleted; deleted != 1 {
		t.Fatalf("deleted refs = %d, want 1", deleted)
	}

	result = runner.Run(t.Context())
	if result.Outcome != Succeeded || result.Sources[0].Destinations[0].Changes != (git.Changes{}) {
		t.Fatalf("empty-to-empty mirror: %+v, destination: %+v", result, result.Sources[0].Destinations[0].Error)
	}
}

type observedBackend struct {
	Backend
	prepareCount   int
	pushCount      int
	afterFirstPush func()
}

func (b *observedBackend) Prepare(ctx context.Context, source string) (string, func() error, string, error) {
	b.prepareCount++
	return b.Backend.Prepare(ctx, source)
}

func (b *observedBackend) Push(ctx context.Context, path, dest string, atomic bool, mappings ...git.RefMapping) (git.Changes, error) {
	changes, err := b.Backend.Push(ctx, path, dest, atomic, mappings...)
	b.pushCount++
	if b.pushCount == 1 {
		b.afterFirstPush()
	}
	return changes, err
}

func TestOneSnapshotForEveryDestination(t *testing.T) {
	testutil.Isolate(t)
	source, dest1, dest2 := testutil.Repository(t, false), testutil.Repository(t, true), testutil.Repository(t, true)
	first := testutil.Commit(t, source, "a", "one")
	cfg := configured(t, source, dest1, dest2)
	runner := realRunner(t, cfg)
	backend := &observedBackend{Backend: runner.Git, afterFirstPush: func() { testutil.Commit(t, source, "a", "two") }}
	runner.Git = backend
	result := runner.Run(t.Context())
	if result.Outcome != Succeeded || backend.prepareCount != 1 {
		t.Fatalf("%+v; prepares=%d", result, backend.prepareCount)
	}
	testutil.EqualRefs(t, dest1, dest2)
	if testutil.Git(t, dest2, "rev-parse", "refs/heads/main") != first {
		t.Fatal("destinations saw different snapshots")
	}
	result = runner.Run(t.Context())
	if result.Outcome != Succeeded || backend.prepareCount != 2 {
		t.Fatal("second invocation did not refresh once")
	}
	testutil.EqualRefs(t, source, dest2)
}

type fakeBackend struct {
	mu                                                   sync.Mutex
	active, maximum, prepares                            int
	entered                                              chan string
	proceed                                              chan struct{}
	prepareError, pushError, lfsFetchError, lfsPushError error
	events                                               []string
	pushErrors                                           map[string]error
	gates                                                map[string]chan struct{}
	pushed                                               chan string
}

func (b *fakeBackend) event(event string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, event)
}

func (b *fakeBackend) Prepare(ctx context.Context, source string) (string, func() error, string, error) {
	b.mu.Lock()
	b.active++
	b.prepares++
	b.maximum = max(b.maximum, b.active)
	b.mu.Unlock()
	b.event("prepare")
	release := func() error { b.mu.Lock(); b.active--; b.mu.Unlock(); return nil }
	if b.entered != nil {
		b.entered <- source
	}
	if gate := b.gates[source]; gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return "", release, "fetch", ctx.Err()
		}
	}
	if b.proceed != nil {
		select {
		case <-b.proceed:
		case <-ctx.Done():
			return "", release, "fetch", ctx.Err()
		}
	}
	return source, release, "fetch", b.prepareError
}
func (b *fakeBackend) Push(_ context.Context, _, destination string, _ bool, _ ...git.RefMapping) (git.Changes, error) {
	b.event("push")
	if b.pushed != nil {
		b.pushed <- destination
	}
	if err := b.pushErrors[destination]; err != nil {
		return git.Changes{}, err
	}
	return git.Changes{}, b.pushError
}

func TestReportKeepsConfigurationOrder(t *testing.T) {
	first, second := make(chan struct{}), make(chan struct{})
	backend := &fakeBackend{gates: map[string]chan struct{}{"first": first, "second": second}, entered: make(chan string, 2), pushed: make(chan string, 2)}
	cfg := configured(t, "first", "first-dest")
	cfg.Repositories = append(cfg.Repositories, config.Repository{Name: "second", Source: "second", Destinations: []config.Destination{{Name: "backup", URL: "second-dest"}}})
	done := make(chan Report, 1)
	go func() { done <- (&Runner{Config: cfg, Git: backend}).Run(t.Context()) }()
	for range 2 {
		select {
		case <-backend.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("workers not ready")
		}
	}
	close(second)
	select {
	case name := <-backend.pushed:
		if name != "second-dest" {
			t.Fatal(name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second job did not finish first")
	}
	close(first)
	result := <-done
	if result.Outcome != Succeeded || result.Sources[0].Name != cfg.Repositories[0].Name || result.Sources[1].Name != "second" {
		t.Fatalf("unordered result: %+v", result)
	}
}

func TestOperationTimeoutDoesNotCancelOtherDestinations(t *testing.T) {
	backend := &fakeBackend{pushErrors: map[string]error{"slow": context.DeadlineExceeded}}
	result := (&Runner{Config: configured(t, "source", "slow", "healthy"), Git: backend}).Run(t.Context())
	if result.Totals.Failed != 1 || result.Totals.Succeeded != 1 || result.Sources[0].Destinations[0].Error.Code != "timeout" {
		t.Fatalf("%+v", result)
	}
}

type retryBackend struct {
	fakeBackend
	push func(string, string) (git.Changes, error)
}

func (b *retryBackend) Push(_ context.Context, path, destination string, _ bool, _ ...git.RefMapping) (git.Changes, error) {
	return b.push(path, destination)
}

func TestRetryTransientDestinations(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		persistent   bool
		budget       time.Duration
		timeout      time.Duration
		wantAttempts int
		wantOutcome  Outcome
	}{
		{"recovers", "remote: ERROR: The git server, Gitaly, is not available at this time", false, 2 * time.Minute, 0, 2, Succeeded},
		{"persistent", "Connection reset by peer", true, 2 * time.Minute, 0, 2, Failed},
		{"public key", "git@gitlab.com: Permission denied (publickey)", false, 2 * time.Minute, 0, 1, Failed},
		{"disabled", "Connection reset by peer", false, 0, 0, 1, Failed},
		{"deadline during wait", "Connection reset by peer", false, 2 * time.Minute, time.Second, 1, Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const source = "git@example.org:owner/source.git"
			const remote = "git@gitlab.com:owner/mirror.git"
			const other = "git@example.net:owner/mirror.git"
			cfg := configured(t, source, remote, other)
			cfg.TransientRetry, cfg.RunTimeout = tc.budget, tc.timeout
			synctest.Test(t, func(t *testing.T) {
				backend := &retryBackend{}
				attempts, otherAttempts := 0, 0
				start := time.Now()
				backend.push = func(path, destination string) (git.Changes, error) {
					if path != source || backend.active != 1 {
						t.Errorf("push did not use the locked snapshot: path=%q, leases=%d", path, backend.active)
					}
					if destination == other {
						otherAttempts++
						return git.Changes{Unchanged: 1}, nil
					}
					attempts++
					if attempts == 2 && (otherAttempts != 1 || time.Since(start) != destinationRetryDelay) {
						t.Errorf("second pass started before healthy destination or delay: healthy=%d, elapsed=%s", otherAttempts, time.Since(start))
					}
					if attempts == 1 || tc.persistent {
						return git.Changes{}, &git.CommandError{ExitCode: 128, Detail: tc.detail, Cause: errors.New("exit status 128")}
					}
					return git.Changes{Updated: 1}, nil
				}
				result := (&Runner{Config: cfg, Git: backend}).Run(t.Context())
				if attempts != tc.wantAttempts || otherAttempts != 1 || backend.prepares != 1 || backend.active != 0 {
					t.Fatalf("attempts=%d, other=%d, prepares=%d, leases=%d", attempts, otherAttempts, backend.prepares, backend.active)
				}
				if result.Outcome != tc.wantOutcome || result.Totals.Attempted != 2 {
					t.Fatalf("report: %+v", result)
				}
				destination := result.Sources[0].Destinations[0]
				if tc.wantOutcome == Succeeded {
					if destination.Error != nil || destination.Changes.Updated != 1 || result.Totals.Failed != 0 {
						t.Fatalf("recovered destination: %+v", destination)
					}
				} else if destination.Outcome != Failed || destination.Error == nil || result.Totals.Failed != 1 {
					t.Fatalf("failed destination: %+v", destination)
				}
			})
		})
	}
}

func TestSourceFailureDoesNotStopOtherSources(t *testing.T) {
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Commit(t, source, "a", "one")
	cfg := configured(t, source, dest)
	cfg.Concurrency = 1
	bad := config.Repository{Name: "offline", Source: filepath.Join(testutil.TempDir(t), "missing"), Destinations: []config.Destination{{Name: "backup", URL: filepath.Join(testutil.TempDir(t), "unused")}}}
	cfg.Repositories = append([]config.Repository{bad}, cfg.Repositories...)
	result := realRunner(t, cfg).Run(t.Context())
	if result.Totals.Skipped != 1 || result.Totals.Succeeded != 1 || result.Sources[0].Error.Stage != "fetch" {
		t.Fatalf("%+v", result)
	}
	testutil.EqualRefs(t, source, dest)
}
func (b *fakeBackend) LFSFetch(context.Context, string, string) error {
	b.event("lfs-fetch")
	return b.lfsFetchError
}
func (b *fakeBackend) LFSPush(context.Context, string, string) error {
	b.event("lfs-push")
	return b.lfsPushError
}

func TestBoundedConcurrencyCancellationAndOrder(t *testing.T) {
	backend := &fakeBackend{entered: make(chan string, 4), proceed: make(chan struct{})}
	cfg := configured(t, "first", "dest")
	for _, name := range []string{"second", "third", "fourth"} {
		cfg.Repositories = append(cfg.Repositories, config.Repository{Name: name, Source: name, Destinations: []config.Destination{{Name: "dest", URL: name + "-dest"}}})
	}
	runner := Runner{Config: cfg, Git: backend}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan Report, 1)
	go func() { done <- runner.Run(ctx) }()
	for range 2 {
		select {
		case <-backend.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("workers did not start")
		}
	}
	cancel()
	result := <-done
	if backend.maximum != 2 || backend.prepares != 2 || result.Totals.Canceled != 4 || result.Totals.Attempted != 0 {
		t.Fatalf("concurrency/cancel: %+v, %+v", backend, result)
	}
	for i, source := range result.Sources {
		if source.Name != cfg.Repositories[i].Name {
			t.Fatal("report lost config order")
		}
	}
	if backend.active != 0 {
		t.Fatal("source lease leaked")
	}
}

func TestCanceledBeforeDispatchAndRunDeadline(t *testing.T) {
	backend := &fakeBackend{}
	runner := Runner{Config: configured(t, "source", "dest"), Git: backend}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result := runner.Run(ctx)
	if backend.prepares != 0 || result.Totals.Canceled != 1 {
		t.Fatalf("%+v", result)
	}
	runner.Config.RunTimeout = 20 * time.Millisecond
	backend.proceed = make(chan struct{})
	result = runner.Run(t.Context())
	if result.Error == nil || result.Error.Code != "timeout" || result.Totals.Canceled != 1 {
		t.Fatalf("deadline: %+v", result)
	}
}

func TestLFSOrderingAndFailurePropagation(t *testing.T) {
	for _, scenario := range []string{"success", "fetch failure", "push failure", "disabled"} {
		t.Run(scenario, func(t *testing.T) {
			backend := &fakeBackend{}
			cfg := configured(t, "source", "dest1", "dest2")
			cfg.Repositories[0].LFS = scenario != "disabled"
			if scenario == "fetch failure" {
				backend.lfsFetchError = errors.New("missing payload")
			}
			if scenario == "push failure" {
				backend.lfsPushError = errors.New("upload rejected")
			}
			result := (&Runner{Config: cfg, Git: backend}).Run(t.Context())
			want := "[prepare lfs-fetch lfs-push push lfs-push push]"
			switch scenario {
			case "fetch failure":
				want = "[prepare lfs-fetch]"
				if result.Totals.Skipped != 2 {
					t.Fatal(result)
				}
			case "push failure":
				want = "[prepare lfs-fetch lfs-push lfs-push]"
				if result.Totals.Failed != 2 {
					t.Fatal(result)
				}
			case "disabled":
				want = "[prepare push push]"
			}
			if fmt.Sprint(backend.events) != want {
				t.Fatalf("events: %v", backend.events)
			}
		})
	}
}

func TestCacheLockConflictAndInvalidCache(t *testing.T) {
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Commit(t, source, "a", "one")
	cfg := configured(t, source, dest)
	runner := realRunner(t, cfg)
	lease, err := cache.Acquire(cfg.StateDir, source)
	if err != nil {
		t.Fatal(err)
	}
	result := runner.Run(t.Context())
	if result.Sources[0].Error.Stage != "lock" || result.Totals.Skipped != 1 {
		t.Fatal(result)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if result = runner.Run(t.Context()); result.Outcome != Succeeded {
		t.Fatal(result)
	}
	metadata := filepath.Join(cfg.StateDir, "repositories", cache.Key(source), "metadata.json")
	if err := os.WriteFile(metadata, []byte(`{"version":99,"source":"other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	result = runner.Run(t.Context())
	if result.Sources[0].Error.Stage != "cache" || result.Totals.Attempted != 0 {
		t.Fatal(result)
	}
}

func TestRefreshReclaimsCacheAfterInterruptedGC(t *testing.T) {
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, true), testutil.Repository(t, true)
	tree := testutil.Git(t, source, "mktree")
	first := testutil.Git(t, source, "commit-tree", tree, "-m", "Old snapshot")
	testutil.Git(t, source, "update-ref", "refs/heads/main", first)
	cfg := configured(t, source, dest)
	runner := realRunner(t, cfg)
	if result := runner.Run(t.Context()); result.Outcome != Succeeded {
		t.Fatalf("initial mirror: %+v", result)
	}

	repoPath := filepath.Join(cfg.StateDir, "repositories", cache.Key(source), "repo.git")
	// An interrupted foreground gc can leave a fresh marker in the cache
	// with the hostname of a previous invocation's container.
	if err := os.WriteFile(filepath.Join(repoPath, "gc.pid"), []byte("1 mirror-previous-host.invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := testutil.Git(t, source, "commit-tree", tree, "-m", "Replacement snapshot")
	testutil.Git(t, source, "update-ref", "refs/heads/main", next)

	result := runner.Run(t.Context())
	if result.Outcome != Succeeded {
		t.Fatalf("refresh after interrupted gc: %+v, source error: %+v", result, result.Sources[0].Error)
	}
	testutil.EqualRefs(t, source, dest)
	if _, err := os.Lstat(filepath.Join(repoPath, "gc.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("gc left its PID marker: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), "git", "cat-file", "-t", first)
	cmd.Dir = repoPath
	if err := cmd.Run(); err == nil {
		t.Fatal("reclamation retained the old snapshot")
	}
}

func TestHighCardinalityCacheDoesNotStopHealthySource(t *testing.T) {
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Commit(t, source, "data", "old")
	cfg := configured(t, source, dest)
	if result := realRunner(t, cfg).Run(t.Context()); result.Outcome != Succeeded {
		t.Fatal(result)
	}
	path := filepath.Join(cfg.StateDir, "repositories", cache.Key(source), "repo.git", "extra")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 256 {
		if err := os.WriteFile(filepath.Join(path, fmt.Sprintf("%04d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	healthy, backup := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Commit(t, healthy, "healthy", "new")
	cfg.Cache = cache.DefaultLimits()
	cfg.Cache.SourceEntries = 128
	cfg.Repositories = append(cfg.Repositories, config.Repository{Name: "healthy", Source: healthy, Destinations: []config.Destination{{Name: "backup", URL: backup}}})
	cfg.Concurrency = 2 // RunTimeout is deliberately disabled.
	start := time.Now()
	result := realRunner(t, cfg).Run(t.Context())
	if result.Totals.Skipped != 1 || result.Totals.Succeeded != 1 || result.Sources[0].Error.Stage != "cache" || !strings.Contains(result.Sources[0].Error.Detail, "entry budget") || time.Since(start) > 5*time.Second {
		t.Fatalf("cardinality isolation: %+v (%v)", result, time.Since(start))
	}
	testutil.EqualRefs(t, healthy, backup)
}

func TestRefreshMirrorsLooseRefsWithObjectLikePaths(t *testing.T) {
	for _, branch := range []string{"objects/pack/release.pack", "objects/ab/" + strings.Repeat("c", 38)} {
		t.Run(branch, func(t *testing.T) {
			testutil.Isolate(t)
			t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(testutil.TempDir(t), "gitconfig"))
			testutil.Git(t, "", "config", "--global", "gc.packRefs", "false")

			source, dest := testutil.Repository(t, false), testutil.Repository(t, true)
			testutil.Commit(t, source, "data", "snapshot")
			cfg := configured(t, source, dest)
			cfg.Cache = cache.DefaultLimits()
			runner := realRunner(t, cfg)
			if result := runner.Run(t.Context()); result.Outcome != Succeeded {
				t.Fatalf("initial mirror: %+v", result.Sources[0].Error)
			}
			testutil.EqualRefs(t, source, dest)
			before := assertCacheObjectCount(t, cfg, source)

			testutil.Git(t, source, "branch", branch)
			result := runner.Run(t.Context())
			if result.Outcome != Succeeded {
				t.Fatalf("ref-only refresh: %+v", result.Sources[0].Error)
			}
			testutil.EqualRefs(t, source, dest)
			ref := filepath.Join(cfg.StateDir, "repositories", cache.Key(source), "repo.git", "refs", "heads", branch)
			if _, err := os.Stat(ref); err != nil {
				t.Fatalf("expected a loose cached ref: %v", err)
			}
			if after := assertCacheObjectCount(t, cfg, source); after != before {
				t.Fatalf("ref-only refresh changed cached object count from %d to %d", before, after)
			}
		})
	}
}

func assertCacheObjectCount(t *testing.T, cfg config.Config, source string) int64 {
	t.Helper()
	lease, err := cache.Acquire(cfg.StateDir, source)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	objects, err := lease.CountObjects(t.Context(), cfg.Cache)
	if err != nil {
		t.Fatalf("scan cached objects: %v", err)
	}

	output := testutil.Git(t, lease.Path, "count-objects", "-v")
	counts := make(map[string]int64, 2)
	for line := range strings.Lines(output) {
		key, value, _ := strings.Cut(line, ": ")
		if key != "count" && key != "in-pack" {
			continue
		}
		count, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || count < 0 {
			t.Fatalf("invalid git object count: %q", line)
		}
		counts[key] = count
	}
	if len(counts) != 2 {
		t.Fatalf("missing git object counts: %s", output)
	}
	if want := counts["count"] + counts["in-pack"]; objects != want {
		t.Fatalf("cache scan counted %d objects, git counted %d", objects, want)
	}
	return objects
}

func TestReclaimsDisjointGitAndLFSSnapshotsUnderLease(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("Git LFS is not installed")
	}
	testutil.Isolate(t)
	source, dest1, dest2 := testutil.Repository(t, false), testutil.Repository(t, true), testutil.Repository(t, true)
	testutil.Git(t, source, "lfs", "install", "--local")
	cfg := configured(t, source, dest1, dest2)
	cfg.Repositories[0].LFS = true
	cfg.Cache = cache.DefaultLimits()
	cfg.Cache.SourceBytes = 1 << 20
	cfg.Cache.SourceObjects = 100
	runner := realRunner(t, cfg)
	repoPath := filepath.Join(cfg.StateDir, "repositories", cache.Key(source), "repo.git")
	sentinel := filepath.Join(dest1, "hook-executed")
	if err := os.WriteFile(filepath.Join(dest1, "hooks", "update"), []byte("#!/bin/sh\nprintf executed > '"+sentinel+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var previous, previousPayload string
	for generation := range 4 {
		if generation > 0 {
			testutil.Git(t, source, "checkout", "--orphan", "next")
			testutil.Git(t, source, "rm", "-rf", ".")
			testutil.Git(t, source, "branch", "-D", "main")
			testutil.Git(t, source, "branch", "-m", "main")
		}
		testutil.Commit(t, source, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
		payload := fmt.Sprintf("payload generation %d", generation)
		current := testutil.Commit(t, source, "asset.bin", payload)
		oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
		payloadPath := filepath.Join(repoPath, "lfs", "objects", oid[:2], oid[2:4], oid)
		backend := &observedBackend{Backend: realRunner(t, cfg).Git, afterFirstPush: func() {
			if lease, err := cache.Acquire(cfg.StateDir, source); err == nil {
				lease.Close()
				t.Error("source lease released before second destination")
			}
			if got, err := os.ReadFile(payloadPath); err != nil || string(got) != payload {
				t.Errorf("payload removed during fan-out: %q %v", got, err)
			}
		}}
		runner.Git = backend
		result := runner.Run(t.Context())
		if result.Outcome != Succeeded || result.Totals.Succeeded != 2 {
			t.Fatalf("generation %d: %+v source error: %+v", generation, result, result.Sources[0].Error)
		}
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
			t.Fatal("reclamation/LFS fan-out executed local receive hook")
		}
		testutil.EqualRefs(t, source, dest1)
		testutil.EqualRefs(t, source, dest2)
		for _, dest := range []string{dest1, dest2} {
			if got, err := os.ReadFile(filepath.Join(dest, "lfs", "objects", oid[:2], oid[2:4], oid)); err != nil || string(got) != payload {
				t.Fatalf("destination payload: %q %v", got, err)
			}
		}
		if previous != "" {
			cmd := exec.CommandContext(t.Context(), "git", "cat-file", "-e", previous)
			cmd.Dir = repoPath
			if err := cmd.Run(); err == nil {
				t.Fatal("unreachable Git history retained")
			}
			oldOID := fmt.Sprintf("%x", sha256.Sum256([]byte(previousPayload)))
			if _, err := os.Lstat(filepath.Join(repoPath, "lfs", "objects", oldOID[:2], oldOID[2:4], oldOID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unreachable LFS payload retained: %v", err)
			}
		}
		previous, previousPayload = current, payload
	}
}

func TestLFSRefreshIgnoresDetachedCacheHEAD(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("Git LFS is not installed")
	}
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Git(t, source, "lfs", "install", "--local")
	testutil.Commit(t, source, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	testutil.Git(t, source, "checkout", "--detach")
	detachedPayload := "payload from detached HEAD"
	detached := testutil.Commit(t, source, "asset.bin", detachedPayload)
	cfg := configured(t, source, dest)
	cfg.Repositories[0].LFS = true
	runner := realRunner(t, cfg)
	if result := runner.Run(t.Context()); result.Outcome != Succeeded {
		t.Fatalf("initial mirror: source error=%+v destination error=%+v", result.Sources[0].Error, result.Sources[0].Destinations[0].Error)
	}
	testutil.EqualRefs(t, source, dest)
	repoPath := filepath.Join(cfg.StateDir, "repositories", cache.Key(source), "repo.git")
	if head := testutil.Git(t, repoPath, "rev-parse", "HEAD"); head != detached {
		t.Fatalf("cached HEAD = %s, want detached commit %s", head, detached)
	}

	testutil.Git(t, source, "checkout", "main")
	detachedOID := fmt.Sprintf("%x", sha256.Sum256([]byte(detachedPayload)))
	if err := os.Remove(filepath.Join(source, ".git", "lfs", "objects", detachedOID[:2], detachedOID[2:4], detachedOID)); err != nil {
		t.Fatal(err)
	}
	payload := "payload from the refreshed branch"
	testutil.Commit(t, source, "asset.bin", payload)
	if result := runner.Run(t.Context()); result.Outcome != Succeeded {
		t.Fatalf("refreshed mirror: source error=%+v destination error=%+v", result.Sources[0].Error, result.Sources[0].Destinations[0].Error)
	}
	testutil.EqualRefs(t, source, dest)
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	if got, err := os.ReadFile(filepath.Join(dest, "lfs", "objects", oid[:2], oid[2:4], oid)); err != nil || string(got) != payload {
		t.Fatalf("destination payload: %q %v", got, err)
	}
}

func TestCacheBudgetFailureSkipsEveryDestination(t *testing.T) {
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Commit(t, source, "data", "one")
	cfg := configured(t, source, dest)
	cfg.Cache = cache.DefaultLimits()
	cfg.Cache.SourceBytes = 1
	result := realRunner(t, cfg).Run(t.Context())
	if result.Totals.Attempted != 0 || result.Totals.Skipped != 1 || result.Sources[0].Error == nil || !strings.Contains(result.Sources[0].Error.Detail, "budget") {
		t.Fatalf("oversize snapshot published: %+v", result)
	}
	if testutil.Refs(t, dest) != "" {
		t.Fatal("destination changed on cache failure")
	}
}

func TestLFSBudgetFailureBlocksGitPublication(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("Git LFS is not installed")
	}
	testutil.Isolate(t)
	source, dest := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Git(t, source, "lfs", "install", "--local")
	testutil.Commit(t, source, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	testutil.Commit(t, source, "large.bin", strings.Repeat("payload", 20_000))
	cfg := configured(t, source, dest)
	cfg.Repositories[0].LFS = true
	cfg.Cache = cache.DefaultLimits()
	cfg.Cache.SourceBytes = 64 << 10
	result := realRunner(t, cfg).Run(t.Context())
	if result.Totals.Attempted != 0 || result.Totals.Skipped != 1 || result.Sources[0].Error == nil || result.Sources[0].Error.Stage != "lfs-fetch" || !strings.Contains(result.Sources[0].Error.Detail, "byte budget") {
		t.Fatalf("oversize LFS snapshot published: %+v source error: %+v", result, result.Sources[0].Error)
	}
	if testutil.Refs(t, dest) != "" {
		t.Fatal("Git refs published despite oversized LFS payload")
	}
	// The failed refresh is not reused or pushed on a subsequent invocation.
	result = realRunner(t, cfg).Run(t.Context())
	if result.Totals.Attempted != 0 || result.Totals.Skipped != 1 {
		t.Fatalf("oversize cache reused: %+v", result)
	}
}

func TestLoadedEndpointIdentityPreventsPublication(t *testing.T) {
	for _, replaceSource := range []bool{false, true} {
		t.Run(fmt.Sprint(replaceSource), func(t *testing.T) {
			testutil.Isolate(t)
			source, destination := testutil.Repository(t, false), testutil.Repository(t, true)
			testutil.Commit(t, source, "a", "one")
			input := fmt.Sprintf("stateDir: %q\nrepositories:\n- name: fixture\n  source: %q\n  destinations:\n  - name: backup\n    url: %q\n", filepath.Join(testutil.TempDir(t), "state"), source, destination)
			cfg, err := config.Decode(strings.NewReader(input), testutil.TempDir(t))
			if err != nil {
				t.Fatal(err)
			}
			target := destination
			if replaceSource {
				target = source
			}
			if err := os.Rename(target, target+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatal(err)
			}
			testutil.Git(t, target, "init", "--bare", "--initial-branch=main")
			result := realRunner(t, cfg).Run(t.Context())
			if result.Outcome != Failed {
				t.Fatalf("accepted replaced endpoint: %+v", result)
			}
			if got := testutil.Refs(t, destination); got != "" {
				t.Fatalf("published to replacement: %s", got)
			}
			if replaceSource && result.Sources[0].Error.Stage != "source-path" {
				t.Fatalf("source was used: %+v", result)
			}
			if !replaceSource && result.Sources[0].Destinations[0].Error.Stage != "destination-path" {
				t.Fatalf("destination was used: %+v", result)
			}
		})
	}
}

type rotatingDestination struct {
	Backend
	target, replacement string
}

func (b rotatingDestination) LFSPush(ctx context.Context, path, destination string) error {
	if err := b.Backend.LFSPush(ctx, path, destination); err != nil || destination != b.target {
		return err
	}
	if err := os.Rename(destination, destination+".old"); err != nil {
		return err
	}
	return os.Rename(b.replacement, destination)
}

func TestDestinationRotationAfterLFSUploadStopsRefPush(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("Git LFS is not installed")
	}
	testutil.Isolate(t)
	source, healthy := testutil.Repository(t, false), testutil.Repository(t, true)
	testutil.Git(t, source, "lfs", "install", "--local")
	testutil.Commit(t, source, ".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	const payload = "payload"
	testutil.Commit(t, source, "asset.bin", payload)
	base := testutil.TempDir(t)
	target := filepath.Join(base, "target.git")
	testutil.Git(t, base, "init", "--bare", target)
	input := fmt.Sprintf(`repositories:
- name: fixture
  source: %q
  lfs: true
  destinations:
  - name: rotated
    url: %q
  - name: healthy
    url: %q
`, source, target, healthy)
	cfg, err := config.Decode(strings.NewReader(input), base)
	if err != nil {
		t.Fatal(err)
	}
	runner := realRunner(t, cfg)
	runner.Git = rotatingDestination{runner.Git, target, testutil.Repository(t, true)}
	result := runner.Run(t.Context())
	testutil.EqualRefs(t, source, healthy)
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	for _, path := range []string{target + ".old", healthy} {
		if data, err := os.ReadFile(filepath.Join(path, "lfs", "objects", oid[:2], oid[2:4], oid)); err != nil || string(data) != payload {
			t.Fatalf("expected uploaded payload: %q, %v", data, err)
		}
	}
	if refs := testutil.Refs(t, target); refs != "" {
		t.Errorf("published refs to a destination without the uploaded payload: %s", refs)
	}
	failed := result.Sources[0].Destinations[0]
	if failed.Outcome != Failed || failed.Error == nil || failed.Error.Stage != "destination-path" || result.Totals.Succeeded != 1 {
		t.Fatalf("destination rotation: %+v, error: %+v", result, failed.Error)
	}
}

func TestDestinationRefMappingDoesNotAffectOtherDestinations(t *testing.T) {
	testutil.Isolate(t)
	source, mapped, plain := testutil.Repository(t, false), testutil.Repository(t, true), testutil.Repository(t, true)
	first := testutil.Commit(t, source, "a", "one")
	testutil.Git(t, source, "update-ref", "refs/pull/1/head", first)
	testutil.Git(t, mapped, "config", "receive.hideRefs", "refs/pull/")
	cfg := configured(t, source, mapped, plain)
	cfg.Repositories[0].Destinations[0].RefMappings = []git.RefMapping{{From: "refs/pull/", To: "refs/upstream/github/pull/"}}
	result := realRunner(t, cfg).Run(t.Context())
	if result.Outcome != Succeeded {
		t.Fatalf("mapping run: %+v", result)
	}
	testutil.EqualRefs(t, source, plain)
	if testutil.Refs(t, mapped) != strings.ReplaceAll(testutil.Refs(t, source), "refs/pull/", "refs/upstream/github/pull/") {
		t.Fatal("runner did not apply destination mapping")
	}
}
