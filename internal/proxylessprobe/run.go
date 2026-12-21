package proxylessprobe

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"

	C "github.com/getlantern/common"
)

const (
	maxJitter = 60 * time.Second
	// defaultPathRetry is how often Run rechecks Path while probes are waiting.
	defaultPathRetry = time.Minute
	// takeRetry is how often Run retries take while another runner, ending,
	// still holds a probe.
	takeRetry = time.Second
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

// Run runs probes until ctx ends. A probe ended by ctx goes back on the front
// of the queue.
func (r *Runner) Run(ctx context.Context) {
	if r.prober.now == nil {
		r.prober.now = time.Now
	}
	jitter := r.jitter
	if jitter == nil {
		jitter = func() time.Duration { return rand.N(maxJitter) }
	}
	loggedSelfCapture := false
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
			if !sleep(ctx, takeRetry) {
				return
			}
			continue
		}
		result, ok := r.prober.run(ctx, path, p.probe)
		failed := ok && result.Outcome != C.ProxylessProbeOutcomeCompleted
		switch {
		// A failure over a path that has since gone says nothing about that path.
		case ctx.Err() != nil, failed && r.pathChanged(path):
			r.Store.requeue(p)
		// A failure after self-capture may be the host's, not the network's, and
		// self-capture lasts the session, so the probe is dropped, not retried.
		case failed && selfCaptured(path):
			if !loggedSelfCapture {
				loggedSelfCapture = true
				slog.Debug("Discarding failed proxyless probes while the TUN captures the tunnel's own sockets")
			}
			r.Store.finish(p, nil)
		case !ok:
			r.Store.finish(p, nil)
		default:
			slog.Debug("Proxyless probe finished", "network", p.probe.Network, "outcome", result.Outcome)
			r.Store.finish(p, &result)
		}
	}
}

// pathChanged reports whether the runner no longer has a path, or has one
// with a different identity from path.
func (r *Runner) pathChanged(path Path) bool {
	now, ok := r.Path()
	return !ok || pathIdentity(now) != pathIdentity(path)
}

// selfCaptured reports whether path implements SelfCaptured and it returns
// true.
func selfCaptured(path Path) bool {
	p, ok := path.(interface{ SelfCaptured() bool })
	return ok && p.SelfCaptured()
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
