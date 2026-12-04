package memmon

import (
	"log/slog"
	"sync"
	"time"
)

const (
	defaultStartRejectingPressure = 0.92
	defaultStopRejectingPressure  = 0.85
	defaultSampleCacheTTL         = 75 * time.Millisecond
	defaultElevatedSampleCacheTTL = 25 * time.Millisecond
	defaultMaxRejectDuration      = 10 * time.Second
	defaultWakePressure           = defaultSoftEnter
)

// AdmissionConfig tunes the AdmissionGate. Zero-valued fields take defaults.
type AdmissionConfig struct {
	// StartRejectingPressure is the pressure at or above which new connections are refused.
	StartRejectingPressure float64
	// StopRejectingPressure is the pressure below which an active rejection lifts. Kept under
	// StartRejectingPressure so a recovering footprint does not re-trip immediately.
	StopRejectingPressure float64
	// SampleCacheTTL is the single-flight window for the footprint read every dial
	// takes, so a burst of dials costs one read rather than one per connection.
	SampleCacheTTL time.Duration
	// ElevatedSampleCacheTTL replaces SampleCacheTTL while the last read was at or
	// above WakePressure, so a climb toward the cap is seen sooner.
	ElevatedSampleCacheTTL time.Duration
	// MaxRejectDuration lifts a rejection after this long even if pressure stays
	// high, so a non-connection-driven leak cannot wedge intake permanently.
	MaxRejectDuration time.Duration
	// WakePressure is the pressure at or above which a fresh read wakes the
	// monitor for an immediate tick, so it reacts within a burst rather than on its
	// next scheduled tick.
	WakePressure float64
}

func (c AdmissionConfig) applyDefaults() AdmissionConfig {
	if c.StartRejectingPressure <= 0 {
		c.StartRejectingPressure = defaultStartRejectingPressure
	}
	if c.StopRejectingPressure <= 0 {
		c.StopRejectingPressure = defaultStopRejectingPressure
	}
	if c.SampleCacheTTL <= 0 {
		c.SampleCacheTTL = defaultSampleCacheTTL
	}
	if c.ElevatedSampleCacheTTL <= 0 {
		c.ElevatedSampleCacheTTL = defaultElevatedSampleCacheTTL
	}
	if c.MaxRejectDuration <= 0 {
		c.MaxRejectDuration = defaultMaxRejectDuration
	}
	if c.WakePressure <= 0 {
		c.WakePressure = defaultWakePressure
	}
	return c
}

// Sampler reads one memory Sample. The monitor and the admission gate each hold
// their own Sampler and read them concurrently, so an implementation that reuses
// internal buffers (notably *Sensor) must not be shared between the two.
type Sampler interface {
	Sample(now time.Time) Sample
}

// AdmissionGate decides when to refuse new connections depending on
// memory pressure. It calls setReject when triggered, it does not itself
// reject connections. RecordDial runs on the dial path; Observe runs on the
// monitor tick. setReject and wake must not re-enter the gate.
type AdmissionGate struct {
	cfg       AdmissionConfig
	sampler   Sampler
	setReject func(bool)
	wake      func()

	mu          sync.Mutex
	cached      Sample
	cachedAt    time.Time
	haveCached  bool
	rejecting   bool
	rejectSince time.Time
}

// NewAdmissionGate builds a gate. sampler is the dedicated footprint sampler;
// setReject toggles reject mode. wake, if non-nil, requests an immediate monitor
// tick and must not block.
func NewAdmissionGate(cfg AdmissionConfig, sampler Sampler, setReject func(bool), wake func()) *AdmissionGate {
	return &AdmissionGate{cfg: cfg.applyDefaults(), sampler: sampler, setReject: setReject, wake: wake}
}

// RecordDial records one inbound connection and may latch rejection. The current
// connection always proceeds; rejection takes effect for subsequent dials at the
// routing layer.
func (g *AdmissionGate) RecordDial(now time.Time) {
	g.mu.Lock()
	if g.rejecting {
		g.mu.Unlock()
		return
	}
	p, fresh := g.samplePressureLocked(now)
	if p >= g.cfg.StartRejectingPressure {
		g.rejecting = true
		g.rejectSince = now
		g.setReject(true)
		slog.Info("admission gate latched reject",
			"pressure", logRound2(p),
			"threshold", logRound2(g.cfg.StartRejectingPressure),
		)
	}
	g.mu.Unlock()

	if fresh && p >= g.cfg.WakePressure && g.wake != nil {
		g.wake()
	}
}

// Observe lifts an active rejection once pressure recedes below
// StopRejectingPressure or MaxRejectDuration elapses.
func (g *AdmissionGate) Observe(pressure float64, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.rejecting && (pressure < g.cfg.StopRejectingPressure || now.Sub(g.rejectSince) >= g.cfg.MaxRejectDuration) {
		g.rejecting = false
		// A dial reusing the read that latched would re-latch without a wake.
		g.haveCached = false
		g.setReject(false)
		reason := "recovered"
		if pressure >= g.cfg.StopRejectingPressure {
			reason = "max_duration"
		}
		slog.Info("admission gate cleared reject", "reason", reason, "pressure", logRound2(pressure))
	}
}

// samplePressureLocked returns the current pressure from a single-flight cached
// read, and reports whether this call took the read.
func (g *AdmissionGate) samplePressureLocked(now time.Time) (pressure float64, fresh bool) {
	ttl := g.cfg.SampleCacheTTL
	if g.haveCached && g.cached.PressureRatio() >= g.cfg.WakePressure {
		ttl = g.cfg.ElevatedSampleCacheTTL
	}
	if !g.haveCached || now.Sub(g.cachedAt) >= ttl {
		g.cached = g.sampler.Sample(now)
		g.cachedAt = now
		g.haveCached = true
		fresh = true
	}
	return g.cached.PressureRatio(), fresh
}
