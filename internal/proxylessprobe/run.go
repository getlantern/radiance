package proxylessprobe

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"
)

const (
	maxJitter = 60 * time.Second
	// defaultPathRetry is how often Run rechecks Path while probes are waiting.
	defaultPathRetry = time.Minute
)

// Runner runs the probes queued in a store, one at a time.
type Runner struct {
	Store *Store
	// Path returns the proxyless path, or false while there is none.
	Path func() (Path, bool)
	// jitter returns the wait before each probe; random up to maxJitter
	// when nil.
	jitter func() time.Duration
	// pathRetry overrides defaultPathRetry when set.
	pathRetry time.Duration
	prober    prober
}

// Run runs probes until ctx ends. A probe ended by ctx goes back on the
// queue unless the queue is full.
func (r *Runner) Run(ctx context.Context) {
	if r.prober.now == nil {
		r.prober.now = time.Now
	}
	jitter := r.jitter
	if jitter == nil {
		jitter = func() time.Duration { return rand.N(maxJitter) }
	}
	retry := r.pathRetry
	if retry <= 0 {
		retry = defaultPathRetry
	}
	for {
		if !r.hasPending() {
			select {
			case <-ctx.Done():
				return
			case <-r.Store.wake:
			}
			continue
		}
		if _, ok := r.Path(); !ok {
			if !sleep(ctx, retry) {
				return
			}
			continue
		}
		if !sleep(ctx, jitter()) {
			return
		}
		path, ok := r.Path()
		if !ok {
			continue
		}
		p, ok := r.Store.take(r.prober.now())
		if !ok {
			continue
		}
		result, ok := r.prober.run(ctx, path, p.probe)
		switch {
		case ctx.Err() != nil:
			r.Store.requeue(p)
		case !ok:
			r.Store.finish(p, nil)
		default:
			slog.Debug("Proxyless probe finished", "network", p.probe.Network, "outcome", result.Outcome)
			r.Store.finish(p, &result)
		}
	}
}

func (r *Runner) hasPending() bool {
	r.Store.mu.Lock()
	defer r.Store.mu.Unlock()
	r.Store.expireLocked(r.prober.now())
	return len(r.Store.pending) > 0
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
