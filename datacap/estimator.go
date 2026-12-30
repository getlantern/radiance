// Package datacap estimates device usage between server readings.
// Counting metered bytes locally avoids the periodic heartbeats of a persistent
// SSE stream, which can wake the CPU and cellular radio even when traffic is idle.
package datacap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getlantern/radiance/events"
)

const (
	uncappedRetry = time.Hour
	stepPct       = 5
	nearPct       = 90
	nearStepPct   = 2
	// Traffic readings are spaced from the start of the previous request.
	minGap     = time.Minute
	maxBackoff = 30 * time.Minute
	// Allow 15s of slack beyond the 10s proxy and 60s sidecar reporting intervals.
	confirmDelay    = 85 * time.Second
	publishGap      = time.Minute
	readTimeout     = 30 * time.Second
	noByteThreshold = math.MaxInt64
)

// InfoEvent signals that a new datacap snapshot is available.
type InfoEvent struct{ events.Event }

// ReadFunc fetches the server's datacap figures for this device.
type ReadFunc func(context.Context) (*Info, error)

// ErrUnavailable means no estimate is cached until the next successful reading.
var ErrUnavailable = errors.New("datacap usage unavailable")

var errClosed = errors.New("datacap estimator closed")

// Estimator verifies usage on live traffic and at each known allotment end.
type Estimator struct {
	read  ReadFunc
	total atomic.Int64
	next  atomic.Int64

	mu                sync.Mutex
	wg                sync.WaitGroup
	closed, connected bool
	cancel            context.CancelFunc
	expiry            *time.Timer

	superseded                bool
	startTotal                int64
	r                         *reading
	due                       bool
	step                      int64
	confirmUsed, confirmTotal int64
	confirmAfter              time.Time

	notBefore   time.Time
	failures    int
	lastPct     int64
	lastPublish time.Time
}

type reading struct {
	info     Info
	used     int64
	allotted int64
	start    time.Time // zero if unknown
	end      time.Time // zero if unknown
	base     int64     // the total when the reading was applied
}

// New returns a disconnected estimator.
func New(read ReadFunc) *Estimator {
	return &Estimator{read: read}
}

// Start requests an initial reading asynchronously, even while disconnected.
func (e *Estimator) Start() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.r != nil || e.cancel != nil || e.failures != 0 {
		return
	}
	e.baselineLocked()
}

func (e *Estimator) baselineLocked() {
	now := wallNow()
	if e.cancel == nil {
		e.startLocked(now)
	}
	e.armLocked(now, e.total.Load())
}

// Close stops rollover checks, cancels outstanding requests and waits for them to finish.
func (e *Estimator) Close() {
	e.mu.Lock()
	e.closed = true
	e.stopExpiryLocked()
	e.connected = false
	e.next.Store(noByteThreshold)
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Unlock()
	e.wg.Wait()
}

// SetConnected sets whether traffic can start readings. A reading in flight
// continues through a disconnect.
func (e *Estimator) SetConnected(connected bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || connected == e.connected {
		return
	}
	e.connected = connected
	if connected {
		e.next.Store(0)
	} else {
		e.next.Store(noByteThreshold)
	}
}

// Refresh discards the previous account's estimate and requests a new baseline asynchronously.
func (e *Estimator) Refresh() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	e.resetLocked(nil)
}

func (e *Estimator) resetLocked(r *reading) {
	e.stopExpiryLocked()
	if e.cancel != nil {
		e.cancel()
		e.superseded = true
	}
	e.r = r
	e.failures = 0
	e.due, e.step = false, 0
	e.lastPct = 0
	if r != nil {
		e.step = r.totalAt(markAbove(0, r.allotted))
	}
	e.clearConfirmationLocked()
	e.baselineLocked()
}

func (e *Estimator) stopExpiryLocked() {
	if e.expiry != nil && e.expiry.Stop() {
		// A stopped callback cannot release its own wait group slot.
		e.wg.Done()
	}
	e.expiry = nil
}

func (e *Estimator) scheduleExpiryLocked(end time.Time) {
	e.stopExpiryLocked()
	if end.IsZero() {
		return
	}
	e.wg.Add(1)
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(end), func() {
		defer e.wg.Done()
		e.mu.Lock()
		if e.expiry != timer {
			e.mu.Unlock()
			return
		}
		e.expiry = nil
		emit := e.rolloverLocked(wallNow())
		if !emit {
			// The wall clock moved backwards after the timer was armed.
			e.scheduleExpiryLocked(end)
		}
		e.mu.Unlock()
		if emit {
			events.Emit(InfoEvent{})
		}
	})
	e.expiry = timer
}

func (e *Estimator) rolloverLocked(now time.Time) bool {
	r := e.r
	if r == nil || !r.ended(now) {
		return false
	}
	e.resetLocked(&reading{
		info:     Info{Enabled: true, Usage: &Usage{BytesAllotted: r.info.Usage.BytesAllotted, BytesUsed: "0"}},
		allotted: r.allotted,
		base:     e.total.Load(),
	})
	return true
}

// The monotonic clock can stop during device sleep.
func wallNow() time.Time { return time.Now().Round(0) }

func (e *Estimator) clearConfirmationLocked() {
	e.confirmUsed, e.confirmAfter = 0, time.Time{}
}

// Sample arms a deadline check on the next live traffic without starting a request.
func (e *Estimator) Sample() {
	e.next.Store(0)
}

// Add counts live bytes and may start a reading even when n is zero.
func (e *Estimator) Add(n int64) { e.add(n, true) }

// AddIdle counts delayed bytes without starting a reading.
func (e *Estimator) AddIdle(n int64) { e.add(n, false) }

func (e *Estimator) add(n int64, live bool) {
	if n < 0 || (n == 0 && e.next.Load() != 0) || e.total.Add(n) < e.next.Load() {
		return
	}
	e.mu.Lock()
	emit := e.trafficLocked(wallNow(), live)
	e.mu.Unlock()
	if emit {
		events.Emit(InfoEvent{})
	}
}

func (e *Estimator) trafficLocked(now time.Time, live bool) bool {
	if !e.connected {
		e.next.Store(noByteThreshold)
		return false
	}
	if live && e.rolloverLocked(now) {
		return true
	}
	total := e.total.Load()
	r := e.r
	if r.active(now) {
		e.crossingsLocked(now, total)
	}
	confirm := !e.confirmAfter.IsZero() && !now.Before(e.confirmAfter)
	due := e.due || confirm || r == nil || !r.capped()
	if due && e.cancel == nil && !now.Before(e.notBefore) {
		if !live {
			e.next.Store(0)
			return false
		}
		e.due = false
		e.startLocked(now)
	}
	pct := e.armLocked(now, total)
	if pct <= e.lastPct {
		return false
	}
	e.lastPct = pct
	if e.cancel != nil || now.Sub(e.lastPublish) < publishGap {
		return false
	}
	e.lastPublish = now
	return true
}

func (e *Estimator) crossingsLocked(now time.Time, total int64) {
	r := e.r
	if total < e.step {
		return
	}
	e.due = true
	used := r.estimate(total)
	e.step = r.totalAt(markAbove(used, r.allotted))
	// A lagging server can miss consecutive steps before the first one is reported.
	if e.confirmUsed != 0 {
		used = max(used, e.confirmUsed+total-e.confirmTotal)
	}
	e.confirmUsed, e.confirmTotal = used, total
	e.confirmAfter = now.Add(confirmDelay)
}

func (e *Estimator) armLocked(now time.Time, total int64) (pct int64) {
	r := e.r
	next := int64(noByteThreshold)
	if e.connected && r.active(now) {
		pct = percent(r.estimate(total), r.allotted)
		next = min(e.step, r.totalAt(levelBytes(r.allotted, pct+1)))
	}
	e.next.Store(next)
	return pct
}

func (e *Estimator) startLocked(start time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
	e.cancel = cancel
	if e.failures == 0 {
		e.startTotal = e.total.Load()
	}
	e.wg.Go(func() {
		defer cancel()
		info, err := e.read(ctx)
		var r *reading
		if err == nil {
			r, err = newReading(info)
		}
		applied, err := e.finishReading(start, r, err)
		if err != nil {
			slog.Debug("datacap reading failed", "error", err)
		} else if applied {
			events.Emit(InfoEvent{})
		}
	})
}

func (e *Estimator) finishReading(start time.Time, r *reading, err error) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancel = nil
	now := wallNow()
	// Concurrent additions must observe the correction or wait for it.
	e.next.Store(0)
	total := e.total.Load()
	defer e.armLocked(now, total)

	if e.closed {
		return false, nil
	}
	if e.superseded {
		e.superseded = false
		e.startLocked(now)
		return false, nil
	}
	if e.rolloverLocked(now) {
		return true, nil
	}
	if err == nil && r.ended(now) {
		err = errors.New("expired datacap reading")
	}
	if err != nil {
		e.failures++
		e.notBefore = now.Add(backoff(e.failures))
		e.due = true
		return false, err
	}
	e.installLocked(r, start, now, total)
	return true, nil
}

func backoff(n int) time.Duration {
	return min(time.Minute<<min(n-1, 5), maxBackoff)
}

func (e *Estimator) installLocked(r *reading, start, now time.Time, total int64) {
	prev := e.r
	same := prev != nil && sameAllotment(prev, r)
	if !same {
		e.clearConfirmationLocked()
	}
	if !same || prev.allotted != r.allotted {
		e.due = false
		if r.capped() {
			r.base = e.startTotal
			e.r = r
			e.step = r.totalAt(markAbove(r.used, r.allotted))
		}
	}
	if r.capped() {
		// Rebasing would erase crossings during the request.
		e.crossingsLocked(now, total)
	}
	if e.confirmUsed != 0 && (!start.Before(e.confirmAfter) || r.used >= e.confirmUsed || r.spent(now)) {
		e.clearConfirmationLocked()
	}
	e.failures, e.notBefore = 0, start.Add(minGap)
	r.base = total
	e.r = r
	if prev == nil || !prev.end.Equal(r.end) {
		e.scheduleExpiryLocked(r.end)
	}
	e.lastPublish = now
	if !r.capped() {
		e.notBefore = start.Add(uncappedRetry)
	} else {
		e.lastPct = percent(r.used, r.allotted)
		e.step = r.totalAt(markAbove(r.used, r.allotted))
		if r.spent(now) {
			e.due = false
		}
	}
}

func sameAllotment(prev, next *reading) bool {
	if !prev.capped() || !next.capped() {
		return false
	}
	if prev.end.IsZero() {
		return true
	}
	if next.end.IsZero() {
		return false
	}
	// The server can roll over before the device clock reaches the end.
	return next.start.IsZero() || next.start.Before(prev.end)
}

func newReading(info *Info) (*reading, error) {
	if info == nil {
		return nil, errors.New("no datacap reading")
	}
	r := &reading{info: *info}
	u := info.Usage
	if !info.Enabled {
		return r, nil
	}
	if u == nil {
		return nil, errors.New("datacap reading has no usage")
	}
	used, err1 := strconv.ParseInt(u.BytesUsed, 10, 64)
	allotted, err2 := strconv.ParseInt(u.BytesAllotted, 10, 64)
	if err1 != nil || err2 != nil || used < 0 || allotted <= 0 {
		return nil, fmt.Errorf("unusable datacap figures: used %q, allotted %q", u.BytesUsed, u.BytesAllotted)
	}
	r.used, r.allotted = used, allotted
	r.start, _ = time.Parse(time.RFC3339, u.AllotmentStartTime)
	r.end, _ = time.Parse(time.RFC3339, u.AllotmentEndTime)
	return r, nil
}

func (r *reading) capped() bool { return r.allotted > 0 }

func (r *reading) ended(now time.Time) bool { return !r.end.IsZero() && !now.Before(r.end) }

func (r *reading) active(now time.Time) bool {
	return r != nil && r.capped() && (r.end.IsZero() || (now.Before(r.end) && r.used < r.allotted))
}

func (r *reading) spent(now time.Time) bool {
	return r.capped() && !r.end.IsZero() && !r.ended(now) && r.used >= r.allotted
}

func (r *reading) estimate(total int64) int64 { return r.used + total - r.base }

func (r *reading) totalAt(usage int64) int64 { return usage - r.used + r.base }

// markAbove returns the next byte threshold, including thresholds above 100%.
func markAbove(used, allotted int64) int64 {
	p := percent(used, allotted)
	if p < nearPct {
		return levelBytes(allotted, (p/stepPct+1)*stepPct)
	}
	return levelBytes(allotted, nearPct+((p-nearPct)/nearStepPct+1)*nearStepPct)
}

// percent rounds down and requires a positive denominator.
func percent(n, of int64) int64 {
	return n/of*100 + n%of*100/of
}

// levelBytes returns the least byte count that is pct percent of the allotment.
func levelBytes(of, pct int64) int64 {
	return of/100*pct + (of%100*pct+99)/100
}

// Info returns the cached estimate or ErrUnavailable until a reading succeeds.
// If the expiry timer is late, Info resets usage and starts verification asynchronously.
func (e *Estimator) Info() (*Info, error) {
	e.mu.Lock()
	info, used, err := e.snapshotLocked()
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if info.Usage != nil {
		u := *info.Usage
		if info.Enabled {
			u.BytesUsed = strconv.FormatInt(used, 10)
		}
		info.Usage = &u
	}
	return &info, nil
}

func (e *Estimator) snapshotLocked() (Info, int64, error) {
	if e.closed {
		return Info{}, 0, errClosed
	}
	if e.r == nil {
		return Info{}, 0, ErrUnavailable
	}
	now := wallNow()
	if e.rolloverLocked(now) {
		e.wg.Go(func() { events.Emit(InfoEvent{}) })
	}
	r := e.r
	info := r.info
	info.Exhausted = r.spent(now)
	return info, r.estimate(e.total.Load()), nil
}
