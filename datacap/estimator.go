// Package datacap estimates a free device's datacap usage from its traffic
// through Lantern's servers and raises usage warnings from the server's
// readings.
package datacap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getlantern/radiance/events"
)

const (
	// A reading is due each time the estimate crosses another stepPct of the
	// allotment, and from nearPct on, another nearStepPct.
	stepPct     = 5
	nearPct     = 90
	nearStepPct = 2
	lastStep    = nearPct/stepPct + (100-nearPct)/nearStepPct

	// minGap is the least time between readings, other than the one Refresh
	// takes.
	minGap = time.Minute
	// publishGap is the least time between publications of the estimate's
	// progress.
	publishGap  = time.Minute
	readTimeout = 30 * time.Second

	disarmed = math.MaxInt64
)

// InfoEvent is emitted when a reading is applied, the pending warning changes
// other than by Refresh, the allotment's end is noticed, or, at most once a
// minute, the estimate reaches a new whole percent of the allotment. It
// carries no payload; the state is in [Estimator.Info].
type InfoEvent struct{ events.Event }

// ReadFunc fetches the server's datacap figures for this device.
type ReadFunc func(context.Context) (*Info, error)

// Estimator estimates datacap usage as the server's last reading plus the
// bytes counted with Add since, and reports the warning that reading supports
// in [Info.PendingWarning]. While the VPN is connected it takes a reading at
// each connect and as traffic moves the estimate through the allotment, at
// most once per minute; it never wakes on a timer, so an idle device makes no
// requests other than those Read and Refresh ask for. Once a reading shows the
// allotment spent, it takes none until the allotment ends or Refresh is
// called.
type Estimator struct {
	read ReadFunc

	total atomic.Int64
	// next is the total at which Add checks the estimate, or disarmed.
	next atomic.Int64

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup // the reading in flight

	warnings warningFile

	mu        sync.Mutex
	closed    bool
	connected bool
	r         *reading
	// gen counts Refresh calls and dropped readings; a reading taken across
	// one is discarded.
	gen uint64
	// rec is every acknowledgement this estimator has seen merged, so that an
	// older read of the file never undoes a newer one.
	rec warningRecord
	// inflight cancels the reading in flight, or is nil if there is none.
	inflight context.CancelFunc
	// waiters are Read calls waiting for the reading in flight.
	waiters  []chan error
	lastRead time.Time
	// stepped is the highest step a reading was taken at, and retaken the
	// highest level already given a second reading after a reading left it
	// unconfirmed. retake is set while that second reading is due, at the
	// next percent of traffic, and any reading clears it. All restart with a
	// new allotment (see rollLocked and continuesSteps) and on Refresh.
	stepped     int
	retaken     int
	retake      bool
	lastPct     int64
	lastPublish time.Time
}

// reading is the server's figures and the total the estimate counts from.
type reading struct {
	info     Info
	used     int64
	allotted int64
	start    time.Time // zero if unknown
	end      time.Time // zero if unknown
	endKey   string    // end in endKey form
	// base is the total when the reading was applied, or when its allotment
	// ended.
	base int64
	// ended is set once end has passed: usage restarts from zero until a
	// reading of the next allotment.
	ended bool
}

// New returns an estimator that takes readings with read and keeps
// acknowledged warnings in the file at warningsPath, as if the VPN were
// disconnected until SetConnected says otherwise.
func New(read ReadFunc, warningsPath string) *Estimator {
	ctx, stop := context.WithCancel(context.Background())
	e := &Estimator{read: read, ctx: ctx, stop: stop, warnings: warningFile(warningsPath)}
	e.rec, _ = e.warnings.load()
	e.next.Store(disarmed)
	return e
}

// Close stops the estimator and waits for a reading in flight to return.
func (e *Estimator) Close() {
	e.mu.Lock()
	e.closed, e.connected = true, false
	e.next.Store(disarmed)
	waiters := e.waiters
	e.waiters = nil
	e.mu.Unlock()
	e.stop()
	for _, w := range waiters {
		w <- errClosed
	}
	e.wg.Wait()
}

// Add counts n bytes sent to or received from Lantern's servers. It runs on
// the data path and is safe for concurrent use.
func (e *Estimator) Add(n int64) {
	t := e.total.Add(n)
	// Again if bytes counted during the check reached the next value it set.
	for at := e.next.Load(); t >= at && e.next.CompareAndSwap(at, disarmed); at = e.next.Load() {
		e.update(e.evaluateLocked)
		t = e.total.Load()
	}
}

// SetConnected tells the estimator whether the VPN is connected. Only while
// it is does the estimator follow its traffic and take readings of its own.
func (e *Estimator) SetConnected(connected bool) {
	e.update(func(now time.Time) bool {
		connect := connected && !e.connected
		e.connected = connected
		e.dropUnwantedLocked()
		emit := e.evaluateLocked(now)
		if connect && e.inflight == nil && now.Sub(e.lastRead) >= minGap && (e.r == nil || !e.r.spent()) {
			e.startLocked(now)
		}
		return emit
	})
}

// update runs f under mu and emits an InfoEvent if it reports true.
func (e *Estimator) update(f func(now time.Time) bool) {
	e.mu.Lock()
	emit := f(time.Now())
	e.mu.Unlock()
	if emit {
		events.Emit(InfoEvent{})
	}
}

var (
	errNoReading = errors.New("no datacap reading")
	errClosed    = errors.New("datacap estimator closed")
)

// Read returns the estimate after waiting for the reading in flight, or for a
// new one unless one was started within a minute; if the reading fails, the
// estimate is the last one. While the last reading shows the allotment spent,
// it returns at once.
func (e *Estimator) Read(ctx context.Context) (*Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, errClosed
	}
	now := time.Now()
	rolled := e.rollLocked(now)
	var answer chan error
	if spent := e.r != nil && e.r.spent(); !spent && (e.inflight != nil || now.Sub(e.lastRead) >= minGap) {
		answer = make(chan error, 1)
		e.waiters = append(e.waiters, answer)
		if e.inflight == nil {
			e.startLocked(now)
		}
	}
	e.mu.Unlock()
	if rolled {
		events.Emit(InfoEvent{})
	}
	var err error
	if answer != nil {
		select {
		case err = <-answer:
		case <-ctx.Done():
			e.mu.Lock()
			e.waiters = slices.DeleteFunc(e.waiters, func(w chan error) bool { return w == answer })
			e.dropUnwantedLocked()
			e.mu.Unlock()
			return nil, ctx.Err()
		}
		if errors.Is(err, errClosed) {
			return nil, err
		}
	}
	if info, ok := e.Info(); ok {
		return info, nil
	}
	if err == nil {
		err = errNoReading
	}
	return nil, err
}

// Refresh discards the last reading, cancels any reading in flight, and
// withdraws the pending warning until a reading supports it again. While the
// VPN is connected a reading follows at once; otherwise the next Read takes
// it.
func (e *Estimator) Refresh() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.r = nil
	e.gen++
	e.lastRead = time.Time{}
	e.resetStepsLocked()
	e.next.Store(disarmed)
	if e.inflight != nil {
		e.inflight()
	} else if e.connected {
		e.startLocked(time.Now())
	}
}

// evaluateLocked ends r's allotment if its end has passed, takes a reading if
// one is due, and sets next. It reports whether the estimate is to be
// published. Caller holds mu.
func (e *Estimator) evaluateLocked(now time.Time) bool {
	total := e.total.Load()
	emit := e.rollLocked(now)
	r := e.r
	switch {
	case !e.connected || r == nil || !r.capped():
		e.next.Store(disarmed)
		return emit
	case r.spent():
		// So traffic notices when the allotment ends.
		e.next.Store(total + levelBytes(r.allotted, 1))
		return emit
	}
	pct := percent(r.estimate(total), r.allotted)
	s := step(pct)
	due := e.retake || s > max(e.stepped, step(percent(r.used, r.allotted)))
	if due && e.inflight == nil && now.Sub(e.lastRead) >= minGap {
		e.stepped = max(e.stepped, s)
		// The reading publishes the estimate when it is applied.
		e.startLocked(now)
	} else if pct > e.lastPct && now.Sub(e.lastPublish) >= publishGap {
		e.lastPct, e.lastPublish = pct, now
		emit = true
	}
	e.next.Store(levelBytes(r.allotted, pct+1) - r.used + r.base)
	return emit
}

// rollLocked ends r's allotment if its end has passed by now, restarting usage
// from the current total, and reports whether it did. Caller holds mu.
func (e *Estimator) rollLocked(now time.Time) bool {
	r := e.r
	if r == nil || !r.capped() || r.ended || r.end.IsZero() || now.Before(r.end) {
		return false
	}
	r.ended, r.used, r.base = true, 0, e.total.Load()
	e.resetStepsLocked()
	return true
}

// resetStepsLocked restarts the step readings, as for a new allotment. Caller
// holds mu.
func (e *Estimator) resetStepsLocked() {
	e.stepped, e.retaken, e.retake, e.lastPct = 0, 0, false, 0
}

// retakeLocked makes one more reading due if the last reading leaves a level
// the steps reached unconfirmed and no level that high was given one yet.
// Caller holds mu.
func (e *Estimator) retakeLocked() {
	r := e.r
	if r == nil || !r.capped() || r.ended {
		return
	}
	reached := stepPercent(e.stepped)
	for _, level := range levels {
		if level > e.retaken && level <= reached && r.used < levelBytes(r.allotted, int64(level)) {
			e.retake = true
			for _, l := range levels {
				if l <= reached {
					e.retaken = l
				}
			}
			return
		}
	}
}

// dropUnwantedLocked cancels the reading in flight if the VPN is disconnected
// and no Read waits for it. A dropped reading doesn't count toward minGap.
// Caller holds mu.
func (e *Estimator) dropUnwantedLocked() {
	if e.inflight != nil && !e.connected && len(e.waiters) == 0 {
		e.gen++
		e.lastRead = time.Time{}
		e.inflight()
	}
}

// startLocked starts a reading bounded by readTimeout, unless the estimator is
// closed. Caller holds mu, and no reading is in flight.
func (e *Estimator) startLocked(now time.Time) {
	if e.closed {
		return
	}
	e.lastRead, e.retake = now, false
	ctx, cancel := context.WithTimeout(e.ctx, readTimeout)
	e.inflight = cancel
	gen := e.gen
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		info, err := e.read(ctx)
		cancel()
		e.apply(gen, info, err)
	}()
}

// apply records the result of a reading started at generation gen and
// answers the Read calls waiting for it. A reading that Refresh or a drop
// superseded is discarded, and another starts if the VPN is connected or a
// Read waits.
func (e *Estimator) apply(gen uint64, info *Info, err error) {
	if err == nil && info == nil {
		err = errNoReading
	}
	e.mu.Lock()
	e.inflight = nil
	if gen != e.gen {
		if e.connected || len(e.waiters) > 0 {
			e.startLocked(time.Now())
		}
		e.mu.Unlock()
		return
	}
	waiters := e.waiters
	e.waiters = nil
	var r *reading
	if err == nil {
		r, err = newReading(*info, e.total.Load())
	}
	now := time.Now()
	logReading := func() { slog.Debug("datacap reading failed", "error", err) }
	if err != nil {
		e.retakeLocked()
	} else {
		logReading = e.installLocked(r, now)
	}
	emit := e.evaluateLocked(now) || err == nil
	e.mu.Unlock()
	logReading()
	for _, w := range waiters {
		w <- err
	}
	if emit {
		events.Emit(InfoEvent{})
	}
}

// installLocked makes r the last reading, unless it's of an allotment already
// ended here, and returns a function that logs it, to be called without mu,
// which Add takes on the data path. Caller holds mu.
func (e *Estimator) installLocked(r *reading, now time.Time) func() {
	e.rollLocked(now)
	prev, before := e.r, e.pendingLocked(now)
	// The server hasn't rolled over yet: installing r would drop the traffic
	// counted since prev ended.
	if prev != nil && prev.ended && r.capped() && !r.end.IsZero() && !now.Before(r.end) {
		return func() { slog.Debug("datacap reading of an ended allotment ignored") }
	}
	attrs := []any{"enabled", r.info.Enabled, "used", r.used, "allotted", r.allotted}
	if prev != nil && prev.capped() && !prev.ended && r.capped() && prev.endKey == r.endKey {
		attrs = []any{"used", r.used, "allotted", r.allotted, "drift", r.used - prev.estimate(r.base)}
	}
	if prev != nil && !continuesSteps(prev, r) {
		e.resetStepsLocked()
	}
	e.r = r
	// The server hasn't rolled over yet, or the device clock runs ahead.
	e.rollLocked(now)
	after := e.pendingLocked(now)
	e.retakeLocked()
	e.lastPct, e.lastPublish = 0, now
	if r.capped() {
		e.lastPct = percent(r.used, r.allotted)
	}
	used, allotted := r.used, r.allotted
	return func() {
		slog.Info("datacap reading", attrs...)
		if after != before {
			slog.Info("datacap warning", "level", after, "used", used, "allotted", allotted)
		}
	}
}

// continuesSteps reports whether next continues the steps taken since prev:
// both capped with the same allotment size, and next a later reading of
// prev's allotment or, once prev has ended, any later reading. An unknown end
// becoming known doesn't start a new allotment.
func continuesSteps(prev, next *reading) bool {
	if !prev.capped() || !next.capped() || prev.allotted != next.allotted {
		return false
	}
	if prev.ended {
		return true
	}
	// A server rollover before the device clock reaches prev's end shows as
	// next.start at or after it.
	return prev.end.IsZero() || next.start.IsZero() || next.start.Before(prev.end)
}

// newReading returns the reading of info applied when the total was total.
// It returns an error if info is enabled and its Usage figures don't parse,
// show negative use, or allot nothing.
func newReading(info Info, total int64) (*reading, error) {
	r := &reading{info: info, base: total}
	u := info.Usage
	if !info.Enabled || u == nil {
		return r, nil
	}
	used, err1 := strconv.ParseInt(u.BytesUsed, 10, 64)
	allotted, err2 := strconv.ParseInt(u.BytesAllotted, 10, 64)
	if err1 != nil || err2 != nil || used < 0 || allotted <= 0 {
		return nil, fmt.Errorf("unusable datacap figures: used %q, allotted %q", u.BytesUsed, u.BytesAllotted)
	}
	r.used, r.allotted = used, allotted
	r.start, _ = time.Parse(time.RFC3339, u.AllotmentStartTime)
	if end, err := time.Parse(time.RFC3339, u.AllotmentEndTime); err == nil {
		r.end, r.endKey = end, endKey(u.AllotmentEndTime)
	}
	return r, nil
}

func (r *reading) capped() bool { return r.allotted > 0 }

// spent reports whether the reading shows its allotment used up, with an end
// that hasn't passed.
func (r *reading) spent() bool {
	return r.capped() && !r.ended && !r.end.IsZero() && r.used >= r.allotted
}

// estimate returns usage at total.
func (r *reading) estimate(total int64) int64 { return r.used + total - r.base }

// percent returns n as a whole percent of of, rounded down. of is positive.
func percent(n, of int64) int64 {
	return n/of*100 + n%of*100/of
}

// levelBytes returns the least byte count that is pct percent of of.
func levelBytes(of, pct int64) int64 {
	return of/100*pct + (of%100*pct+99)/100
}

// step returns the last step at or below pct percent.
func step(pct int64) int {
	switch {
	case pct < nearPct:
		return int(pct / stepPct)
	case pct >= 100:
		return lastStep
	default:
		return nearPct/stepPct + int(pct-nearPct)/nearStepPct
	}
}

// stepPercent returns the percent at which step s starts.
func stepPercent(s int) int {
	if s <= nearPct/stepPct {
		return s * stepPct
	}
	return nearPct + (s-nearPct/stepPct)*nearStepPct
}

// pendingLocked returns the highest level the last reading's figures reach
// that is above the level acknowledged in its allotment, or 0. Only a reading
// whose allotment end is known and still to come supports a warning. Caller
// holds mu.
func (e *Estimator) pendingLocked(now time.Time) int {
	r := e.r
	if r == nil || !r.capped() || r.ended || r.end.IsZero() || !now.Before(r.end) {
		return 0
	}
	acked := e.ackedFor(r.endKey)
	for _, level := range slices.Backward(levels[:]) {
		if level <= acked {
			return 0
		}
		if r.used >= levelBytes(r.allotted, int64(level)) {
			return level
		}
	}
	return 0
}

// ackedFor returns the highest level acknowledged in the allotment ending at
// end. Caller holds mu.
func (e *Estimator) ackedFor(end string) int {
	switch {
	case e.rec.AllotmentEnd == end:
		return e.rec.Acked
	case e.rec.supersedes(end):
		return 0
	default:
		// The record is for a later allotment than this reading.
		return LevelFull
	}
}

// Info returns the estimate in the server's form, or false until a reading
// succeeds after New or the last Refresh. While capped, BytesUsed is the
// estimate. After the allotment ends, AllotmentStartTime is its end and
// AllotmentEndTime is empty until a reading of the next allotment.
func (e *Estimator) Info() (*Info, bool) {
	e.observeAcks()
	var info *Info
	var ok bool
	e.update(func(now time.Time) bool {
		rolled := e.rollLocked(now)
		info, ok = e.infoLocked(now)
		return rolled
	})
	return info, ok
}

// observeAcks merges in the record another backend may have saved, when the
// last reading supports a warning that this estimator's record doesn't
// acknowledge, and publishes the warning's withdrawal. Caller doesn't hold mu.
func (e *Estimator) observeAcks() {
	if !sharedWarnings {
		return
	}
	e.mu.Lock()
	due := e.pendingLocked(time.Now()) > 0
	e.mu.Unlock()
	if !due {
		return
	}
	if saved, err := e.warnings.load(); err == nil {
		e.mergeAcks(saved)
	}
}

// mergeAcks merges rec into the estimator's record and publishes a change to
// the pending warning.
func (e *Estimator) mergeAcks(rec warningRecord) {
	e.update(func(now time.Time) bool {
		before := e.pendingLocked(now)
		e.rec = e.rec.merge(rec)
		return e.pendingLocked(now) != before
	})
}

// infoLocked is Info, for a reading whose allotment the caller has ended if
// its end has passed. Caller holds mu.
func (e *Estimator) infoLocked(now time.Time) (*Info, bool) {
	r := e.r
	if r == nil {
		return nil, false
	}
	info := r.info
	info.PendingWarning, info.Exhausted = 0, false
	if !r.capped() {
		return &info, true
	}
	info.PendingWarning = e.pendingLocked(now)
	info.Exhausted = r.spent()
	u := *info.Usage
	u.BytesUsed = strconv.FormatInt(r.estimate(e.total.Load()), 10)
	if r.ended {
		u.AllotmentStartTime, u.AllotmentEndTime = u.AllotmentEndTime, ""
	}
	info.Usage = &u
	return &info, true
}

// ErrInvalidLevel means an acknowledged level is not a warning level.
var ErrInvalidLevel = errors.New("invalid datacap warning level")

// ErrInvalidAllotmentEnd means an acknowledged allotment end time is not an
// RFC 3339 time.
var ErrInvalidAllotmentEnd = errors.New("invalid datacap allotment end time")

// Ack records that the app has shown the warnings up to level for the
// allotment ending at allotmentEnd, so they are not raised again. An
// acknowledgement for an earlier allotment than the saved record's, which
// another backend may have written, is ignored. It accepts levels not yet
// raised. If it returns an error, the warning stays pending.
func (e *Estimator) Ack(level int, allotmentEnd string) error {
	if !slices.Contains(levels[:], level) {
		return ErrInvalidLevel
	}
	if _, err := time.Parse(time.RFC3339, allotmentEnd); err != nil {
		return ErrInvalidAllotmentEnd
	}
	e.mu.Lock()
	rec := e.rec.merge(warningRecord{AllotmentEnd: endKey(allotmentEnd), Acked: level})
	e.mu.Unlock()
	saved, err := e.warnings.save(rec)
	if err != nil {
		return fmt.Errorf("saving datacap warnings: %w", err)
	}
	e.mergeAcks(saved)
	return nil
}
