package api

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/kaushalacts/vyom/internal/metrics"
	"github.com/kaushalacts/vyom/internal/providererr"
)

// jobs runs background work: at most one job per kind at a time, all bound
// to a context that shutdown cancels, so a stopped server records its jobs as
// cancelled instead of leaving them "running".
type jobs struct {
	mx     *metrics.Metrics
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	busy   map[string]bool
}

func newJobs(mx *metrics.Metrics) *jobs {
	ctx, cancel := context.WithCancel(context.Background())
	return &jobs{mx: mx, ctx: ctx, cancel: cancel, busy: map[string]bool{}}
}

// createdWait bounds how long a request waits for a job record to exist.
const createdWait = 30 * time.Second

// start runs fn in the background. fn must call created(v) once its job is
// recorded; start returns v, or fn's error if it fails first. The slot for
// kind stays taken until fn returns. launched is false when fn never ran
// (slot busy or shutting down), so the caller still owns any resources it
// prepared for fn.
func start[T any](j *jobs, kind, metric string, fn func(ctx context.Context, created func(T)) error) (v T, launched bool, err error) {
	var zero T
	j.mu.Lock()
	if j.ctx.Err() != nil {
		j.mu.Unlock()
		return zero, false, providererr.New(providererr.KindUnavailable, "api", kind, nil, providererr.WithMessage("server is shutting down"))
	}
	if j.busy[kind] {
		j.mu.Unlock()
		return zero, false, providererr.New(providererr.KindConflict, "api", kind, nil,
			providererr.WithMessage("a "+kind+" is already running; wait for it to finish"))
	}
	j.busy[kind] = true
	j.wg.Add(1)
	j.mu.Unlock()

	createdCh := make(chan T, 1)
	errCh := make(chan error, 1)
	j.mx.JobStarted(metric)
	began := time.Now()
	go func() {
		var ferr error
		defer func() {
			j.mx.JobFinished(metric, outcome(ferr), time.Since(began))
			j.mu.Lock()
			j.busy[kind] = false
			j.mu.Unlock()
			j.wg.Done()
		}()
		ferr = fn(j.ctx, func(v T) {
			select {
			case createdCh <- v:
			default:
			}
		})
		errCh <- ferr
	}()

	select {
	case v := <-createdCh:
		return v, true, nil
	case err := <-errCh:
		// Finished (or failed) before reporting creation; prefer a created
		// value if both are ready.
		select {
		case v := <-createdCh:
			return v, true, nil
		default:
		}
		if err == nil {
			err = providererr.Internal("api", kind, errors.New("job ended without being recorded"))
		}
		return zero, true, err
	case <-time.After(createdWait):
		return zero, true, providererr.New(providererr.KindTimeout, "api", kind, nil,
			providererr.WithMessage("the job did not start in time; check the server log"))
	}
}

// outcome is the metric label for a finished job.
func outcome(err error) string {
	switch {
	case err == nil:
		return "succeeded"
	case errors.Is(err, context.Canceled) || providererr.Is(err, providererr.KindCancelled):
		return "cancelled"
	default:
		return "failed"
	}
}

// shutdown cancels running jobs and waits for them to record their state.
func (j *jobs) shutdown(ctx context.Context) error {
	j.mu.Lock()
	j.cancel()
	j.mu.Unlock()
	done := make(chan struct{})
	go func() { j.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
