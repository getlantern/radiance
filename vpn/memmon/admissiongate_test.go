package memmon

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var gateBase = time.Unix(1_700_000_000, 0).UTC()

type fakeSampler struct {
	mu       sync.Mutex
	pressure float64
	calls    int
	times    []time.Time
}

func (f *fakeSampler) Sample(now time.Time) Sample {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.times = append(f.times, now)
	return Sample{Footprint: uint64(f.pressure * float64(testCap)), Cap: testCap, Timestamp: now}
}

func (f *fakeSampler) sampleTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.times...)
}

func (f *fakeSampler) sampleCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type rejectLog struct {
	mu     sync.Mutex
	states []bool
}

func (r *rejectLog) set(b bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, b)
}

func (r *rejectLog) snapshot() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.states...)
}

type wakeCounter struct {
	n atomic.Int32
}

func (w *wakeCounter) wake()      { w.n.Add(1) }
func (w *wakeCounter) count() int { return int(w.n.Load()) }

func newTestGate(cfg AdmissionConfig, pressure float64) (*AdmissionGate, *fakeSampler, *rejectLog, *wakeCounter) {
	fs := &fakeSampler{pressure: pressure}
	rl := &rejectLog{}
	wc := &wakeCounter{}
	return NewAdmissionGate(cfg, fs, rl.set, wc.wake), fs, rl, wc
}

func TestAdmitBelowWakeOnlyReads(t *testing.T) {
	g, fs, rl, wc := newTestGate(AdmissionConfig{}, 0.80)
	g.RecordDial(gateBase)
	assert.Equal(t, 1, fs.sampleCount(), "every dial reads memory")
	assert.Empty(t, rl.snapshot(), "below StartRejectingPressure does not reject")
	assert.Zero(t, wc.count(), "below WakePressure does not wake the monitor")
}

func TestAdmitRejectsAtEnter(t *testing.T) {
	g, _, rl, wc := newTestGate(AdmissionConfig{SampleCacheTTL: time.Hour}, 0.95)
	for range 5 {
		g.RecordDial(gateBase)
	}
	assert.Equal(t, []bool{true}, rl.snapshot(), "pressure at/above StartRejectingPressure latches reject once")
	assert.Equal(t, 1, wc.count(), "the latching read wakes the monitor; later dials skip the read")
}

func TestAdmitSingleFlightRead(t *testing.T) {
	g, fs, _, _ := newTestGate(AdmissionConfig{SampleCacheTTL: time.Hour}, 0.80)
	for range 10 {
		g.RecordDial(gateBase)
	}
	assert.Equal(t, 1, fs.sampleCount(), "a burst within CacheTTL coalesces onto one read")
}

func TestWakeOncePerFreshRead(t *testing.T) {
	ttl := 25 * time.Millisecond
	g, fs, rl, wc := newTestGate(AdmissionConfig{ElevatedSampleCacheTTL: ttl}, 0.90)
	for i := range 5 {
		g.RecordDial(gateBase.Add(time.Duration(i) * time.Millisecond))
	}
	assert.Equal(t, 1, wc.count(), "dials served from the cache do not wake again")
	assert.Empty(t, rl.snapshot(), "between WakePressure and StartRejectingPressure only wakes")

	g.RecordDial(gateBase.Add(ttl))
	assert.Equal(t, 2, fs.sampleCount())
	assert.Equal(t, 2, wc.count(), "the next fresh read wakes again")
}

func TestCacheShortensAtWakePressure(t *testing.T) {
	cfg := AdmissionConfig{SampleCacheTTL: 75 * time.Millisecond, ElevatedSampleCacheTTL: 25 * time.Millisecond}

	g, fs, _, _ := newTestGate(cfg, 0.80)
	g.RecordDial(gateBase)
	g.RecordDial(gateBase.Add(25 * time.Millisecond))
	assert.Equal(t, 1, fs.sampleCount(), "below WakePressure the read is cached for SampleCacheTTL")
	g.RecordDial(gateBase.Add(75 * time.Millisecond))
	assert.Equal(t, 2, fs.sampleCount())

	g, fs, _, _ = newTestGate(cfg, 0.90)
	g.RecordDial(gateBase)
	g.RecordDial(gateBase.Add(24 * time.Millisecond))
	assert.Equal(t, 1, fs.sampleCount())
	g.RecordDial(gateBase.Add(25 * time.Millisecond))
	assert.Equal(t, 2, fs.sampleCount(), "at or above WakePressure the read is cached for ElevatedSampleCacheTTL")
}

func TestExitOnRecoverWithHysteresis(t *testing.T) {
	g, _, rl, _ := newTestGate(AdmissionConfig{}, 0.95)
	g.RecordDial(gateBase)
	require.Equal(t, []bool{true}, rl.snapshot())

	// Between StopRejectingPressure (0.85) and StartRejectingPressure (0.92): hold, no lift.
	g.Observe(0.88, gateBase.Add(time.Second))
	assert.Equal(t, []bool{true}, rl.snapshot(), "pressure in the hysteresis band holds reject")

	// Below StopRejectingPressure: lift.
	g.Observe(0.80, gateBase.Add(2*time.Second))
	assert.Equal(t, []bool{true, false}, rl.snapshot(), "receding below StopRejectingPressure lifts reject")
}

func TestFailOpenLiftsWhilePressureHigh(t *testing.T) {
	g, _, rl, _ := newTestGate(AdmissionConfig{MaxRejectDuration: 10 * time.Second}, 0.97)
	g.RecordDial(gateBase)
	require.Equal(t, []bool{true}, rl.snapshot())

	// Still over StartRejectingPressure and before the hold elapses: stay rejecting.
	g.Observe(0.97, gateBase.Add(5*time.Second))
	assert.Equal(t, []bool{true}, rl.snapshot(), "before MaxRejectDuration, a high footprint holds reject")

	// Hold elapsed: fail open even though pressure is still high.
	g.Observe(0.97, gateBase.Add(10*time.Second))
	assert.Equal(t, []bool{true, false}, rl.snapshot(), "MaxRejectDuration fails open so a leak cannot wedge intake")
}

func TestRejectEdgeTriggered(t *testing.T) {
	g, _, rl, _ := newTestGate(AdmissionConfig{SampleCacheTTL: time.Hour}, 0.95)
	for range 5 {
		g.RecordDial(gateBase)
	}
	assert.Equal(t, []bool{true}, rl.snapshot(), "reject latches once, not once per dial")

	g.Observe(0.50, gateBase.Add(time.Second)) // recover → lift once
	g.Observe(0.50, gateBase.Add(2*time.Second))
	assert.Equal(t, []bool{true, false}, rl.snapshot(), "lift latches once, not once per tick")
}

func TestConcurrentAdmitObserve(t *testing.T) {
	g, _, _, _ := newTestGate(AdmissionConfig{SampleCacheTTL: 10 * time.Millisecond}, 0.95)

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			now := gateBase.Add(time.Duration(i) * time.Millisecond)
			g.RecordDial(now)
		})
	}
	for i := range 8 {
		wg.Go(func() {
			now := gateBase.Add(time.Duration(i) * time.Millisecond)
			g.Observe(0.90, now)
		})
	}
	wg.Wait()
}

func TestLiftDropsLatchingRead(t *testing.T) {
	g, fs, rl, _ := newTestGate(AdmissionConfig{}, 0.95)
	g.RecordDial(gateBase)
	require.Equal(t, []bool{true}, rl.snapshot())

	fs.setPressure(0.80)
	g.Observe(0.80, gateBase.Add(10*time.Millisecond))
	g.RecordDial(gateBase.Add(20 * time.Millisecond))
	assert.Equal(t, []bool{true, false}, rl.snapshot(), "a dial after the lift reads current pressure")
}
