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

// Run runs probes until ctx ends. A probe interrupted before it tried a
// strategy goes back on the front of the queue, unless it has already started
// maxTries times; one interrupted later is dropped. When the device changes
// network, the probes that arrived on the old one are dropped, the running one
// included.
func (r *Runner) Run(ctx context.Context) {
	if r.prober.now == nil {
		r.prober.now = time.Now
	}
	jitter := r.jitter
	if jitter == nil {
		jitter = func() time.Duration { return rand.N(maxJitter) }
	}
	r.Store.setNetwork(func() string {
		path, ok := r.Path()
		if !ok {
			return ""
		}
		return path.Network()
	})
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
		if !ok || !r.Store.runnableOn(path.Network()) {
			if r.hasPending() && !sleep(ctx, retry) {
				return
			}
			continue
		}
		if !sleep(ctx, jitter()) {
			return
		}
		path, ok = r.Path()
		if !ok {
			continue
		}
		network := path.Network()
		if !r.Store.runnableOn(network) {
			continue
		}
		p, ok := r.Store.take(r.prober.now(), network)
		if !ok {
			if !sleep(ctx, takeRetry) {
				return
			}
			continue
		}
		var interrupted, moved bool
		result, ok := r.prober.run(ctx, path, p.probe, func() bool {
			now := path.Network()
			// Probes that arrived while the network was unknown learn it here, the
			// running one included.
			r.Store.runnableOn(now)
			moved = moved || (p.network != "" && now != "" && now != p.network)
			if p.network == "" {
				p.network = now
			}
			interrupted = interrupted || now != network || r.pathChanged(path)
			return interrupted
		})
		switch {
		case moved:
			r.Store.finish(p, nil)
		// A censor may still be blocking the site because of the fetches already
		// made, which would fail the strategies of a second run.
		case !ok && len(result.Attempts) > 0:
			r.Store.finish(p, nil)
		case !ok && (ctx.Err() != nil || interrupted):
			r.Store.requeue(p)
		case !ok:
			slog.Debug("Dropping a proxyless probe this device can't run", "network", p.probe.Network, "strategies", len(p.probe.Strategies))
			r.Store.finish(p, nil)
		// A failure after self-capture may be the host's, not the network's.
		// Dropping only the failures would make every strategy look better.
		case selfCaptured(path):
			if !loggedSelfCapture {
				loggedSelfCapture = true
				slog.Debug("Discarding proxyless probes while the TUN captures the tunnel's own sockets")
			}
			r.Store.finish(p, nil)
		default:
			slog.Debug("Proxyless probe finished", "network", p.probe.Network, "control", result.ControlBefore, "attempts", len(result.Attempts))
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
