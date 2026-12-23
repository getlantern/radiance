package proxylessprobe

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"slices"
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
	// network is the last known network the device was on, "" before any.
	network string
	// pathRetry overrides defaultPathRetry when set.
	pathRetry time.Duration
	prober    prober
}

// Run runs probes until ctx ends. A probe ended by ctx goes back on the front
// of the queue. When the device changes network, the probe running and those
// waiting are dropped: the server attributes them to the network they were
// issued on.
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
	for ctx.Err() == nil {
		if !r.hasPending() {
			select {
			case <-ctx.Done():
				return
			case <-r.Store.wake:
			}
			continue
		}
		path, ok := r.Path()
		if !ok {
			if !sleep(ctx, retry) {
				return
			}
			continue
		}
		if r.movedNetwork(path) {
			continue
		}
		if !sleep(ctx, jitter()) {
			return
		}
		path, ok = r.Path()
		if !ok || r.movedNetwork(path) {
			continue
		}
		p, ok := r.Store.take(r.prober.now())
		if !ok {
			if !sleep(ctx, takeRetry) {
				return
			}
			continue
		}
		result, ok := r.prober.run(ctx, path, p.probe, func() bool {
			return r.pathChanged(path) || path.Network() != r.network
		})
		switch {
		case r.movedNetwork(path):
			r.Store.finish(p, nil)
		case ctx.Err() != nil, r.pathChanged(path):
			r.Store.requeue(p)
		case !ok:
			r.Store.finish(p, nil)
		// A failure after self-capture may be the host's, not the network's, and
		// self-capture lasts the session, so the probe is dropped, not retried.
		case selfCaptured(path) && !allCompleted(result):
			if !loggedSelfCapture {
				loggedSelfCapture = true
				slog.Debug("Discarding failed proxyless probes while the TUN captures the tunnel's own sockets")
			}
			r.Store.finish(p, nil)
		default:
			slog.Debug("Proxyless probe finished", "network", p.probe.Network, "control", result.ControlBefore, "attempts", len(result.Attempts))
			r.Store.finish(p, &result)
		}
	}
}

// movedNetwork reports whether the device is on another network than when it
// was last called, and if so drops the waiting probes.
func (r *Runner) movedNetwork(path Path) bool {
	now := path.Network()
	moved := r.network != "" && now != r.network
	r.network = now
	if moved {
		r.Store.dropPending()
	}
	return moved
}

func allCompleted(result C.ProxylessProbeResult) bool {
	return result.ControlBefore == C.ProxylessProbeOutcomeCompleted && result.ControlAfter == C.ProxylessProbeOutcomeCompleted &&
		!slices.ContainsFunc(result.Attempts, func(a C.ProxylessProbeAttempt) bool { return a.Outcome != C.ProxylessProbeOutcomeCompleted })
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
