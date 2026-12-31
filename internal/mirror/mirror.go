package mirror

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/zekihan/git-mirrorer/internal/cache"
	"github.com/zekihan/git-mirrorer/internal/config"
	"github.com/zekihan/git-mirrorer/internal/git"
	"github.com/zekihan/git-mirrorer/internal/redact"
)

type Outcome string

const (
	Succeeded Outcome = "succeeded"
	Failed    Outcome = "failed"
	Skipped   Outcome = "skipped"
	Canceled  Outcome = "canceled"
)

type Failure struct {
	Stage  string `json:"stage"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

type DestinationResult struct {
	Name      string        `json:"name"`
	Outcome   Outcome       `json:"outcome"`
	Attempted bool          `json:"attempted"`
	Duration  time.Duration `json:"durationNs"`
	Changes   git.Changes   `json:"changes"`
	Error     *Failure      `json:"error,omitempty"`
}

type SourceResult struct {
	Name         string              `json:"name"`
	Outcome      Outcome             `json:"outcome"`
	Refresh      Outcome             `json:"refresh"`
	Duration     time.Duration       `json:"durationNs"`
	Error        *Failure            `json:"error,omitempty"`
	Destinations []DestinationResult `json:"destinations"`
}

type Totals struct {
	Sources      int `json:"sources"`
	Destinations int `json:"destinations"`
	Attempted    int `json:"attempted"`
	Succeeded    int `json:"succeeded"`
	Failed       int `json:"failed"`
	Skipped      int `json:"skipped"`
	Canceled     int `json:"canceled"`
	Unsuccessful int `json:"unsuccessful"`
}

type Report struct {
	SchemaVersion int            `json:"schemaVersion"`
	Started       time.Time      `json:"started"`
	Finished      time.Time      `json:"finished"`
	Duration      time.Duration  `json:"durationNs"`
	Outcome       Outcome        `json:"outcome"`
	Error         *Failure       `json:"error,omitempty"`
	Totals        Totals         `json:"totals"`
	Sources       []SourceResult `json:"sources"`
}

// Backend owns one locked source snapshot until its release function is called.
type Backend interface {
	Prepare(context.Context, string) (path string, release func() error, stage string, err error)
	Push(context.Context, string, string, bool, ...git.RefMapping) (git.Changes, error)
	LFSFetch(context.Context, string, string) error
	LFSPush(context.Context, string, string) error
}

type CachedGit struct {
	Client   *git.Client
	StateDir string
	Limits   cache.Limits
	Timeout  time.Duration
}

func (b CachedGit) Prepare(ctx context.Context, source string) (string, func() error, string, error) {
	lease, err := cache.Acquire(b.StateDir, source)
	if err != nil {
		return "", nil, "lock", err
	}
	limits, timeout := b.policy()
	lease.SetLimits(limits)
	stage := "cache"
	err = lease.Mutate(ctx, limits, timeout, func(ctx context.Context) error {
		cloned, err := lease.Prepare(ctx, b.Client)
		if err != nil {
			var refresh *cache.RefreshError
			if errors.As(err, &refresh) {
				stage = "fetch"
			}
			return err
		}
		if !cloned {
			stage = "fetch"
			if err := b.Client.Fetch(ctx, lease.Path, source); err != nil {
				return err
			}
		}
		stage = "cache"
		if err := lease.Reclaim(ctx, b.Client); err != nil {
			return err
		}
		return lease.ClearLFS(ctx, limits)
	})
	if err != nil {
		return "", lease.Close, stage, err
	}
	return lease.Path, lease.Close, "", nil
}

func (b CachedGit) policy() (cache.Limits, time.Duration) {
	limits, timeout := b.Limits, b.Timeout
	if limits == (cache.Limits{}) {
		limits = cache.DefaultLimits()
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	return limits, timeout
}

func (b CachedGit) Push(ctx context.Context, path, destination string, atomic bool, mappings ...git.RefMapping) (git.Changes, error) {
	if len(mappings) == 0 {
		return b.Client.Push(ctx, path, destination, atomic)
	}
	lease := cache.ForPath(path)
	limits, timeout := b.policy()
	var changes git.Changes
	err := lease.Mutate(ctx, limits, timeout, func(ctx context.Context) error {
		var err error
		changes, err = b.Client.Push(ctx, path, destination, atomic, mappings...)
		return err
	})
	return changes, err
}
func (b CachedGit) LFSFetch(ctx context.Context, path, source string) error {
	// Prepare's source lease is still held. Use it for budget accounting without
	// taking the same source lock again.
	lease := cache.ForPath(path)
	limits, timeout := b.policy()
	return lease.Mutate(ctx, limits, timeout, func(ctx context.Context) error { return b.Client.LFSFetch(ctx, path, source) })
}
func (b CachedGit) LFSPush(ctx context.Context, path, destination string) error {
	lease := cache.ForPath(path)
	limits, timeout := b.policy()
	return lease.Mutate(ctx, limits, timeout, func(ctx context.Context) error { return b.Client.LFSPush(ctx, path, destination) })
}

type Runner struct {
	Config config.Config
	Git    Backend
	Logger *slog.Logger
}

const destinationRetryDelay = 15 * time.Second

func failure(stage string, err error) *Failure {
	code := stage
	if errors.Is(err, context.DeadlineExceeded) {
		code = "timeout"
	}
	if errors.Is(err, context.Canceled) {
		code = "canceled"
	}
	return &Failure{Stage: stage, Code: code, Detail: redact.Text(err.Error())}
}

func (r *Runner) Run(ctx context.Context) Report {
	if r.Config.RunTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Config.RunTimeout)
		defer cancel()
	}
	report := Report{SchemaVersion: 1, Started: time.Now().UTC(), Outcome: Succeeded, Sources: make([]SourceResult, len(r.Config.Repositories))}
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(r.Config.Concurrency, len(r.Config.Repositories)) {
		workers.Go(func() {
			for index := range jobs {
				report.Sources[index] = r.runSource(ctx, r.Config.Repositories[index])
			}
		})
	}
	for index, repo := range r.Config.Repositories {
		if ctx.Err() != nil {
			report.Sources[index] = canceledSource(repo, ctx.Err())
			continue
		}
		select {
		case jobs <- index:
		case <-ctx.Done():
			report.Sources[index] = canceledSource(repo, ctx.Err())
		}
	}
	close(jobs)
	workers.Wait()
	for _, source := range report.Sources {
		report.Totals.Sources++
		if source.Outcome != Succeeded {
			report.Outcome = Failed
		}
		for _, dest := range source.Destinations {
			report.Totals.Destinations++
			if dest.Attempted {
				report.Totals.Attempted++
			}
			switch dest.Outcome {
			case Succeeded:
				report.Totals.Succeeded++
			case Failed:
				report.Totals.Failed++
			case Skipped:
				report.Totals.Skipped++
			case Canceled:
				report.Totals.Canceled++
			}
			if dest.Outcome != Succeeded {
				report.Totals.Unsuccessful++
			}
		}
	}
	if ctx.Err() != nil {
		report.Outcome = Canceled
		report.Error = failure("run", ctx.Err())
	}
	report.Finished = time.Now().UTC()
	report.Duration = report.Finished.Sub(report.Started)
	return report
}

func canceledSource(repo config.Repository, err error) SourceResult {
	result := SourceResult{Name: repo.Name, Outcome: Canceled, Refresh: Canceled, Error: failure("run", err)}
	for _, dest := range repo.Destinations {
		result.Destinations = append(result.Destinations, DestinationResult{Name: dest.Name, Outcome: Canceled, Error: failure("run", err)})
	}
	return result
}

func (r *Runner) runSource(ctx context.Context, repo config.Repository) (result SourceResult) {
	if ctx.Err() != nil {
		return canceledSource(repo, ctx.Err())
	}
	start := time.Now()
	result = SourceResult{Name: repo.Name, Outcome: Succeeded, Refresh: Succeeded, Destinations: make([]DestinationResult, 0, len(repo.Destinations))}
	defer func() { result.Duration = time.Since(start) }()
	if r.Logger != nil {
		r.Logger.InfoContext(ctx, "Refreshing source", "source", repo.Name)
	}
	var path, stage string
	var release func() error
	err := r.Config.CheckLocalPath(repo.Source)
	if err != nil {
		stage = "source-path"
	} else {
		path, release, stage, err = r.Git.Prepare(ctx, repo.Source)
	}
	if release != nil {
		defer func() {
			if err := release(); err != nil {
				result.Outcome, result.Error = Failed, failure("lock", err)
			}
		}()
	}
	if err == nil && repo.LFS {
		stage, err = "source-path", r.Config.CheckLocalPath(repo.Source)
		if err == nil {
			stage, err = "lfs-fetch", r.Git.LFSFetch(ctx, path, repo.Source)
		}
	}
	if err != nil {
		result.Outcome, result.Refresh, result.Error = Failed, Failed, failure(stage, err)
		for _, dest := range repo.Destinations {
			outcome := Skipped
			if ctx.Err() != nil {
				outcome = Canceled
				result.Outcome, result.Refresh = Canceled, Canceled
			}
			result.Destinations = append(result.Destinations, DestinationResult{Name: dest.Name, Outcome: outcome, Error: failure(stage, err)})
		}
		return result
	}
	var retryDestinations []int
	for i, dest := range repo.Destinations {
		destination, retryable := r.runDestination(ctx, repo, path, dest)
		result.Destinations = append(result.Destinations, destination)
		if retryable && r.Config.TransientRetry > 0 {
			retryDestinations = append(retryDestinations, i)
		}
	}
	if len(retryDestinations) > 0 && ctx.Err() == nil {
		if r.Logger != nil {
			r.Logger.InfoContext(ctx, "Retrying transient destination failures", "source", repo.Name, "destinations", len(retryDestinations), "delay", destinationRetryDelay)
		}
		select {
		case <-ctx.Done():
		case <-time.After(destinationRetryDelay):
			for _, i := range retryDestinations {
				if ctx.Err() != nil {
					break
				}
				destination, _ := r.runDestination(ctx, repo, path, repo.Destinations[i])
				if !destination.Attempted {
					break
				}
				destination.Duration += result.Destinations[i].Duration
				result.Destinations[i] = destination
			}
		}
	}
	for _, destination := range result.Destinations {
		if destination.Outcome != Succeeded {
			result.Outcome = Failed
		}
	}
	if ctx.Err() != nil {
		result.Outcome = Canceled
	}
	return result
}

func (r *Runner) runDestination(ctx context.Context, repo config.Repository, path string, dest config.Destination) (DestinationResult, bool) {
	destination := DestinationResult{Name: dest.Name, Outcome: Succeeded}
	if ctx.Err() != nil {
		destination.Outcome, destination.Error = Canceled, failure("run", ctx.Err())
		return destination, false
	}
	if r.Logger != nil {
		r.Logger.InfoContext(ctx, "Mirroring destination", "source", repo.Name, "destination", dest.Name)
	}
	start := time.Now()
	destination.Attempted = true
	operationCtx := ctx
	if dest.TrustedLocalHooks {
		operationCtx = git.WithTrustedLocalHooks(ctx)
	}
	stage, err := "destination-path", r.Config.CheckLocalPath(dest.URL)
	if err == nil && repo.LFS {
		stage, err = "lfs-push", r.Git.LFSPush(operationCtx, path, dest.URL)
		if err == nil {
			stage, err = "destination-path", r.Config.CheckLocalPath(dest.URL)
		}
	}
	if err == nil {
		stage = "push"
		destination.Changes, err = r.Git.Push(operationCtx, path, dest.URL, dest.AtomicEnabled(), dest.RefMappings...)
	}
	destination.Duration = time.Since(start)
	if err == nil {
		return destination, false
	}
	destination.Outcome, destination.Error = Failed, failure(stage, err)
	if ctx.Err() != nil {
		destination.Outcome = Canceled
		return destination, false
	}
	return destination, git.IsTransientRemoteError(dest.URL, err)
}
