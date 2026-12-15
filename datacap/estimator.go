package datacap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/events"
)

const (
	// A reading misses the traffic the server hasn't counted yet: up to
	// about 70 s of it, the proxies' report interval plus the sidecar's
	// upload interval. The 50% and 80% warnings assume lowLag of it, and the
	// 100% warning all of it, so that one never fires after the throttle.
	lowLag  = 40 * time.Second
	fullLag = 70 * time.Second

	// While capped, a reading is due once traffic has moved stepShare of
	// the allotment and stepGap has passed; from nearShare on, nearStepShare
	// and nearGap, to catch a 100% crossing the estimate is short of.
	stepShare     = 0.05
	stepGap       = 10 * time.Minute
	nearShare     = 0.90
	nearStepShare = 0.005
	nearGap       = time.Minute

	// uncappedGap spaces readings while there is no cap, which can appear
	// without the client doing anything.
	uncappedGap = time.Hour

	// The estimate is published to subscribers when it has moved pushBytes,
	// at most once per pushGap.
	pushBytes = 1 << 20
	pushGap   = 5 * time.Second

	readTimeout = 30 * time.Second
	// requestedGap is the least time between the last reading and one the
	// app asks for.
	requestedGap = time.Minute
	retryMin     = time.Minute
	retryMax     = 30 * time.Minute
)

// InfoEvent is emitted when the estimate or the server's figures change, or a
// warning is raised or acknowledged. It carries no payload; the state is in
// [Estimator.Info].
type InfoEvent struct{ events.Event }

// ReadFunc fetches the server's datacap figures for this device.
type ReadFunc func(context.Context) (*Info, error)

// Estimator estimates datacap usage as the server's last reading plus the
// bytes the meter has counted since, and raises a warning, reported in
// [Info.PendingWarning], when the estimate crosses a level. While the VPN is
// connected it takes a reading at each connect and then only when traffic is
// flowing, so an idle device makes no requests other than those Read and
// Refresh ask for. Once a reading shows the allotment spent, it takes none
// until the allotment ends or Refresh is called, including at a connect.
type Estimator struct {
	meter *Meter
	read  ReadFunc

	stop     context.CancelFunc
	done     chan struct{} // closed when the loop returns
	requests chan chan error
	poke     chan struct{}

	mu sync.Mutex
	// connected is the VPN's state as SetConnected last set it, and connects
	// counts its connects, so the loop sees a reconnect it was too slow to
	// see as a disconnect.
	connected bool
	connects  uint64
	r         *reading
	// gen counts Refresh calls; a reading taken across one is discarded.
	gen uint64
	rec warningRecord
	// pending is the level of the warning raised in r's allotment and not
	// yet acknowledged, or 0. It is not saved, so after a restart a reading
	// raises it again.
	pending     int
	lastAttempt time.Time
	failures    int
	retryAt     time.Time
	pushTotal   int64
	pushAt      time.Time
	// pushedExhausted is the Exhausted value last published.
	pushedExhausted bool
}

// reading is the server's figures and what the estimate builds on them.
type reading struct {
	info     Info
	at       time.Time
	total    int64 // the meter's total when it was taken
	used     int64
	allotted int64
	end      time.Time // zero if unknown
	endKey   string    // end in endKey form
	// The estimate counts the meter's bytes from these totals, which allow
	// for lowLag and fullLag of traffic the reading missed.
	lowBase, fullBase int64
	// ended is set once end has passed: usage restarts from zero until a
	// reading of the new allotment.
	ended bool
}

// New returns an estimator over meter's bytes that takes readings with read.
// It runs until Close is called, as if the VPN were disconnected until
// SetConnected says otherwise.
func New(meter *Meter, read ReadFunc) *Estimator {
	ctx, stop := context.WithCancel(context.Background())
	e := &Estimator{
		meter:    meter,
		read:     read,
		stop:     stop,
		done:     make(chan struct{}),
		requests: make(chan chan error),
		poke:     make(chan struct{}, 1),
		rec:      loadWarningRecord(),
	}
	go func() {
		defer close(e.done)
		e.loop(ctx)
	}()
	return e
}

// Close stops the estimator and waits for a reading in flight to return.
func (e *Estimator) Close() {
	e.stop()
	<-e.done
}

// SetConnected tells the estimator whether the VPN is connected. Only while
// it is does the estimator follow the meter and take readings of its own.
func (e *Estimator) SetConnected(connected bool) {
	e.mu.Lock()
	if connected && !e.connected {
		e.connects++
	}
	e.connected = connected
	e.mu.Unlock()
	e.wake()
}

func (e *Estimator) wake() {
	select {
	case e.poke <- struct{}{}:
	default:
	}
}

var (
	errNoReading = errors.New("no datacap reading")
	errClosed    = errors.New("datacap estimator closed")
)

// Read returns the estimate, first taking a reading unless one was attempted
// within requestedGap; if the reading fails, the estimate is the last one.
// While the last reading shows the allotment spent, it returns at once.
func (e *Estimator) Read(ctx context.Context) (*Info, error) {
	e.mu.Lock()
	if e.spentLocked(time.Now()) {
		info, _ := e.infoLocked()
		e.mu.Unlock()
		return info, nil
	}
	e.mu.Unlock()
	answer := make(chan error, 1)
	select {
	case e.requests <- answer:
	case <-e.done:
		return nil, errClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var err error
	select {
	case err = <-answer:
	case <-e.done:
		return nil, errClosed
	case <-ctx.Done():
		return nil, ctx.Err()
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
// withdraws the pending warning until a reading raises it again. While the VPN
// is connected a reading follows at once; otherwise the next Read takes it.
func (e *Estimator) Refresh() {
	e.mu.Lock()
	e.r = nil
	e.gen++
	e.failures, e.retryAt, e.lastAttempt = 0, time.Time{}, time.Time{}
	e.pending = 0
	e.mu.Unlock()
	e.wake()
}

// inflight is a reading in progress.
type inflight struct {
	at     time.Time
	total  int64
	gen    uint64
	cancel context.CancelFunc
	result chan readResult
}

type readResult struct {
	info *Info
	err  error
}

func (e *Estimator) loop(ctx context.Context) {
	defer e.meter.Disarm()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var (
		connects uint64
		rd       *inflight
		// waiters are Read calls waiting for a reading that Refresh hasn't
		// superseded, or for one within requestedGap.
		waiters []chan error
	)
	answer := func(err error) {
		for _, w := range waiters {
			w <- err
		}
		waiters = nil
	}
	for {
		e.mu.Lock()
		connected := e.connected
		connect := connected && e.connects != connects
		connects = e.connects
		superseded := rd != nil && rd.gen != e.gen
		now := time.Now()
		spent := e.spentLocked(now)
		e.mu.Unlock()
		if superseded {
			rd.cancel()
		}
		if connect && rd == nil && !spent {
			rd = e.startReading(ctx)
		}

		wakeTotal, wakeAt := int64(disarmed), time.Time{}
		if connected {
			var due bool
			due, wakeTotal, wakeAt = e.evaluate()
			if due && rd == nil {
				rd = e.startReading(ctx)
			}
		} else {
			e.mu.Lock()
			ended, endAt := e.endIfDueLocked(now, e.meter.Total())
			e.mu.Unlock()
			if ended {
				events.Emit(InfoEvent{})
			}
			wakeAt = endAt
		}
		if rd == nil && len(waiters) > 0 {
			if e.attemptedRecently() {
				answer(nil)
			} else {
				rd = e.startReading(ctx)
			}
		}

		var result <-chan readResult
		if rd != nil {
			result = rd.result
		}
		select {
		case <-ctx.Done():
			if rd != nil {
				<-rd.result
			}
			return
		case <-e.meter.Wake():
		case <-e.armWake(timer, wakeTotal, wakeAt):
		case <-e.poke:
		case w := <-e.requests:
			waiters = append(waiters, w)
		case res := <-result:
			rd.cancel()
			if e.applyReading(rd, res.info, res.err) {
				answer(res.err)
			}
			rd = nil
		}
	}
}

// armWake arms the meter at wakeTotal and timer at wakeAt, and returns the
// timer's channel, or nil if wakeAt is zero.
func (e *Estimator) armWake(timer *time.Timer, wakeTotal int64, wakeAt time.Time) <-chan time.Time {
	e.meter.Arm(wakeTotal)
	if wakeAt.IsZero() {
		timer.Stop()
		return nil
	}
	timer.Reset(time.Until(wakeAt))
	return timer.C
}

// attemptedRecently reports whether a reading was attempted within
// requestedGap.
func (e *Estimator) attemptedRecently() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Since(e.lastAttempt) < requestedGap
}

// startReading starts a reading bounded by readTimeout and ctx.
func (e *Estimator) startReading(ctx context.Context) *inflight {
	e.mu.Lock()
	rd := &inflight{at: time.Now(), total: e.meter.Total(), gen: e.gen, result: make(chan readResult, 1)}
	e.mu.Unlock()
	var rctx context.Context
	rctx, rd.cancel = context.WithTimeout(ctx, readTimeout)
	go func() {
		info, err := e.read(rctx)
		rd.result <- readResult{info, err}
	}()
	return rd
}

// applyReading records the result of rd and reports whether it did, which it
// doesn't if Refresh was called since rd started.
func (e *Estimator) applyReading(rd *inflight, info *Info, err error) bool {
	at, total := rd.at, rd.total
	e.mu.Lock()
	if rd.gen != e.gen {
		e.mu.Unlock()
		return false
	}
	e.lastAttempt = at
	if err != nil || info == nil {
		wait := e.backOffLocked(at)
		e.mu.Unlock()
		slog.Debug("datacap reading failed", "error", err, "retryIn", wait)
		return true
	}
	r := newReading(*info, at, total, e.meter)
	stale := r.capped() && !r.end.IsZero() && !r.end.After(at)
	if prev := e.r; !stale && prev != nil && prev.capped() && r.capped() && !prev.ended && prev.end.Equal(r.end) {
		low, _ := prev.estimate(total)
		slog.Info("datacap reading", "used", r.used, "allotted", r.allotted, "drift", r.used-low)
	} else {
		slog.Info("datacap reading", "enabled", info.Enabled, "used", r.used, "allotted", r.allotted)
	}
	if stale {
		// The server hasn't rolled over yet, or the device clock runs ahead;
		// back off as after a failure.
		r.endAllotment(e.meter, total)
		wait := e.backOffLocked(at)
		slog.Debug("datacap reading has already ended", "retryIn", wait)
	} else {
		e.failures = 0
		e.retryAt = time.Time{}
	}
	if prev := e.r; prev == nil || !r.capped() || prev.endKey != r.endKey {
		e.pending = 0
	}
	e.r = r
	// evaluate runs only while connected; a reading taken while disconnected
	// still raises the warnings it shows.
	if r.capped() && !r.ended && !r.end.IsZero() {
		e.raiseWarnings(r, e.meter.Total())
	}
	e.pushTotal, e.pushAt = total, time.Now()
	e.pushedExhausted = r.exhausted(total)
	e.mu.Unlock()
	events.Emit(InfoEvent{})
	return true
}

// backOffLocked schedules the next reading after an unusable one at at, and
// returns the wait. Caller holds mu.
func (e *Estimator) backOffLocked(at time.Time) time.Duration {
	e.failures++
	wait := min(retryMin<<min(e.failures-1, 10), retryMax)
	e.retryAt = at.Add(wait)
	return wait
}

func newReading(info Info, at time.Time, total int64, meter *Meter) *reading {
	r := &reading{info: info, at: at, total: total}
	lowFrom, fullFrom := at.Add(-lowLag), at.Add(-fullLag)
	if u := info.Usage; info.Enabled && u != nil {
		r.used, _ = strconv.ParseInt(u.BytesUsed, 10, 64)
		r.allotted, _ = strconv.ParseInt(u.BytesAllotted, 10, 64)
		r.end, _ = time.Parse(time.RFC3339, u.AllotmentEndTime)
		r.endKey = endKey(u.AllotmentEndTime)
		// Bytes from before the allotment started count toward the previous one.
		if start, err := time.Parse(time.RFC3339, u.AllotmentStartTime); err == nil {
			if start.After(lowFrom) {
				lowFrom = start
			}
			if start.After(fullFrom) {
				fullFrom = start
			}
		}
	}
	r.lowBase = min(meter.TotalAt(lowFrom), total)
	r.fullBase = min(meter.TotalAt(fullFrom), total)
	return r
}

func (r *reading) capped() bool { return r.allotted > 0 }

// spent reports whether the reading shows the allotment used up and its end
// is known: usage is the allotment until end.
func (r *reading) spent() bool {
	return r.capped() && r.used >= r.allotted && !r.end.IsZero()
}

// spentLocked reports whether the last reading shows the allotment spent and
// its end is after now. Caller holds mu.
func (e *Estimator) spentLocked(now time.Time) bool {
	return e.r != nil && e.r.spent() && now.Before(e.r.end)
}

// endAllotment restarts usage from zero at r's end, counting the meter's bytes
// since then.
func (r *reading) endAllotment(m *Meter, total int64) {
	r.ended = true
	r.used = 0
	r.lowBase = min(m.TotalAt(r.end), total)
	r.fullBase = r.lowBase
}

// estimate returns usage at the meter's total, allowing for lowLag and
// fullLag of missed traffic.
func (r *reading) estimate(total int64) (low, full int64) {
	return r.used + total - r.lowBase, r.used + total - r.fullBase
}

// exhausted reports whether r is capped and its low estimate at total has
// reached the allotment.
func (r *reading) exhausted(total int64) bool {
	low, _ := r.estimate(total)
	return r.capped() && low >= r.allotted
}

// gate is a condition for acting: the meter's total has reached minTotal and
// notBefore has passed. With fresh, a byte must also have been counted at or
// after notBefore, so a request goes out only while traffic keeps the radio
// up. A byte counted earlier in the mark interval containing notBefore also
// counts.
type gate struct {
	minTotal  int64
	notBefore time.Time
	fresh     bool
}

// due reports whether g holds, and otherwise the total or time to wait for.
func (g gate) due(m *Meter, now time.Time, total int64) (bool, int64, time.Time) {
	if total < g.minTotal {
		return false, g.minTotal, time.Time{}
	}
	if now.Before(g.notBefore) {
		return false, disarmed, g.notBefore
	}
	if g.fresh {
		if base := m.TotalAt(g.notBefore); total <= base {
			return false, base + 1, time.Time{}
		}
	}
	return true, 0, time.Time{}
}

// evaluate applies the estimate at the meter's current total: it ends the
// allotment at its end time, raises warnings and publishes the estimate. It
// reports whether a reading is due, and the total and time at which to
// evaluate again, leaving out the reading when it is due; a zero time means
// none.
func (e *Estimator) evaluate() (due bool, wakeTotal int64, wakeAt time.Time) {
	now := time.Now()
	total := e.meter.Total()
	wakeTotal = disarmed
	wait := func(t int64, at time.Time) {
		wakeTotal = min(wakeTotal, t)
		if !at.IsZero() && (wakeAt.IsZero() || at.Before(wakeAt)) {
			wakeAt = at
		}
	}
	var emitInfo bool
	defer func() {
		if emitInfo {
			events.Emit(InfoEvent{})
		}
	}()

	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.r

	ended, endAt := e.endIfDueLocked(now, total)
	emitInfo = ended
	wait(disarmed, endAt)

	switch {
	case r == nil || !r.capped() || r.ended:
	case r.end.IsZero():
		if at := r.nextCrossing(); at > total {
			wait(at, time.Time{})
		}
	default:
		t, raised := e.raiseWarnings(r, total)
		emitInfo = emitInfo || raised
		wait(t, time.Time{})
	}

	if r != nil && r.capped() && !r.spent() {
		exhausted := r.exhausted(total)
		ok, t, at := gate{minTotal: e.pushTotal + pushBytes, notBefore: e.pushAt.Add(pushGap)}.due(e.meter, now, total)
		if !exhausted && !e.pushedExhausted {
			wait(r.allotted-r.used+r.lowBase, time.Time{})
		}
		if ok || exhausted != e.pushedExhausted {
			e.pushedExhausted = exhausted
			e.pushTotal, e.pushAt = total, now
			emitInfo = true
			wait(total+pushBytes, time.Time{})
		} else {
			wait(t, at)
		}
	}

	ok, t, at := e.readGate(r, total).due(e.meter, now, total)
	if ok {
		return true, wakeTotal, wakeAt
	}
	wait(t, at)
	return false, wakeTotal, wakeAt
}

// endIfDueLocked ends the allotment of the last reading if its end has
// passed, and reports whether it did; otherwise it returns the end still to
// come, or a zero time if there is none. Caller holds mu.
func (e *Estimator) endIfDueLocked(now time.Time, total int64) (bool, time.Time) {
	r := e.r
	if r == nil || !r.capped() || r.ended || r.end.IsZero() {
		return false, time.Time{}
	}
	if now.Before(r.end) {
		return false, r.end
	}
	r.endAllotment(e.meter, total)
	return true, time.Time{}
}

// readGate is when the next reading is due. Caller holds mu.
func (e *Estimator) readGate(r *reading, total int64) gate {
	switch {
	case !e.retryAt.IsZero():
		return gate{notBefore: e.retryAt, fresh: true}
	case r == nil:
		return gate{}
	case r.ended, r.spent():
		return gate{notBefore: r.end, fresh: true}
	case !r.capped():
		return gate{notBefore: r.at.Add(uncappedGap), fresh: true}
	}
	share, gap := stepShare, stepGap
	if _, full := r.estimate(total); float64(full) >= nearShare*float64(r.allotted) {
		share, gap = nearStepShare, nearGap
	}
	// A warning without an end time can't be acknowledged, so a level crossed
	// before the server reports one takes a reading instead.
	if at := r.nextCrossing(); r.end.IsZero() && total >= at {
		return gate{minTotal: at, notBefore: r.at.Add(requestedGap), fresh: true}
	}
	return gate{
		minTotal:  r.total + max(int64(share*float64(r.allotted)), 1),
		notBefore: r.at.Add(gap),
		fresh:     true,
	}
}

// nextCrossing returns the meter's total at which the estimate first crosses
// a level it was below at r, or disarmed if none.
func (r *reading) nextCrossing() int64 {
	next := int64(disarmed)
	for _, level := range levels {
		if at := r.crossAt(level); at > r.total {
			next = min(next, at)
		}
	}
	return next
}

// crossAt returns the meter's total at which the estimate reaches level: the
// low estimate for LevelHalf and LevelHigh, the full one for LevelFull.
func (r *reading) crossAt(level int) int64 {
	base := r.lowBase
	if level == LevelFull {
		base = r.fullBase
	}
	return (r.allotted*int64(level)+99)/100 - r.used + base
}

// raiseWarnings makes the highest level the estimate has crossed at the
// meter's total pending, if it is above every level already raised in r's
// allotment, and reports whether it did. It also returns the total at which
// the next level above those is crossed, or disarmed if none is left. Caller
// holds mu.
func (e *Estimator) raiseWarnings(r *reading, total int64) (int64, bool) {
	raised := max(e.ackedFor(r.endKey), e.pending)
	crossed := 0
	for _, level := range levels {
		if level > raised && total >= r.crossAt(level) {
			crossed = level
		}
	}
	next := int64(disarmed)
	for _, level := range levels {
		if level > max(raised, crossed) {
			next = min(next, r.crossAt(level))
		}
	}
	if crossed == 0 {
		return next, false
	}
	low, _ := r.estimate(total)
	e.pending = crossed
	slog.Info("datacap warning raised", "level", crossed, "used", low, "allotted", r.allotted)
	return next, true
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
		// The record is for a later allotment than this reading, or end is
		// unknown.
		return LevelFull
	}
}

// Info returns the estimate in the server's form, or false until a reading
// succeeds after New or the last Refresh. While capped, BytesUsed is the
// estimate, or the allotment while the last reading shows it spent, and
// Exhausted reports whether it has reached the allotment. After the allotment
// ends locally, AllotmentStartTime is its end and AllotmentEndTime is empty
// until the next reading.
func (e *Estimator) Info() (*Info, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.infoLocked()
}

// infoLocked is Info. Caller holds mu.
func (e *Estimator) infoLocked() (*Info, bool) {
	r := e.r
	if r == nil {
		return nil, false
	}
	info := r.info
	if !r.capped() {
		return &info, true
	}
	now := time.Now()
	info.PendingWarning = e.pendingLocked(now)
	low, _ := r.estimate(e.meter.Total())
	if e.spentLocked(now) {
		low = r.allotted
	}
	u := *info.Usage
	u.BytesUsed = strconv.FormatInt(low, 10)
	if r.ended {
		u.AllotmentStartTime, u.AllotmentEndTime = u.AllotmentEndTime, ""
	}
	info.Usage = &u
	info.Exhausted = low >= r.allotted
	return &info, true
}

// pendingLocked returns the pending level unless its allotment has ended by
// now. Caller holds mu.
func (e *Estimator) pendingLocked(now time.Time) int {
	if r := e.r; r == nil || (!r.end.IsZero() && !now.Before(r.end)) {
		return 0
	}
	return e.pending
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
// raised.
func (e *Estimator) Ack(level int, allotmentEnd string) error {
	if !slices.Contains(levels[:], level) {
		return ErrInvalidLevel
	}
	if _, err := time.Parse(time.RFC3339, allotmentEnd); err != nil {
		return ErrInvalidAllotmentEnd
	}
	allotmentEnd = endKey(allotmentEnd)
	e.mu.Lock()
	rec, err := settings.UpdateStruct(settings.DataCapWarningsKey, func(rec warningRecord) (warningRecord, bool) {
		if rec.AllotmentEnd != allotmentEnd {
			if !rec.supersedes(allotmentEnd) {
				return rec, false
			}
			rec = warningRecord{AllotmentEnd: allotmentEnd}
		}
		if level <= rec.Acked {
			return rec, false
		}
		rec.Acked = level
		return rec, true
	})
	if err != nil {
		e.mu.Unlock()
		return fmt.Errorf("saving datacap warnings: %w", err)
	}
	e.rec = rec
	cleared := e.pending != 0 && e.r != nil && e.r.endKey == rec.AllotmentEnd && e.pending <= rec.Acked
	if cleared {
		e.pending = 0
	}
	e.mu.Unlock()
	if cleared {
		events.Emit(InfoEvent{})
	}
	return nil
}
