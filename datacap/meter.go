// Package datacap estimates a free device's datacap usage from the bytes it
// sends through Lantern's servers and raises the usage warnings.
package datacap

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// markEvery is the granularity of the meter's history: Add records the
	// total at most once per interval.
	markEvery = 5 * time.Second
	// marksKept must span more than the longest look-back, fullLag. Marks
	// fall in distinct markEvery intervals, so the oldest kept is more than
	// (marksKept-2)*markEvery older than the newest.
	marksKept = 32

	disarmed = math.MaxInt64
)

// Meter counts the bytes the device sends to and receives from Lantern's
// servers, the traffic lantern-cloud meters against the cap. It keeps a
// short history of its total and wakes one waiter when the total reaches an
// armed value. The zero value is not usable; use NewMeter.
type Meter struct {
	total   atomic.Int64
	trigger atomic.Int64
	wake    chan struct{}

	// slot is the markEvery interval of the newest mark, so Add takes mu
	// only when a new interval starts.
	slot  atomic.Int64
	mu    sync.Mutex
	marks [marksKept]mark // ring, guarded by mu
	next  int             // guarded by mu
	count int             // guarded by mu
}

type mark struct {
	at    time.Time
	total int64
}

// NewMeter returns a meter at zero, disarmed.
func NewMeter() *Meter {
	m := &Meter{wake: make(chan struct{}, 1)}
	m.trigger.Store(disarmed)
	now := time.Now()
	m.slot.Store(now.UnixNano() / int64(markEvery))
	m.marks[0] = mark{at: now}
	m.next, m.count = 1, 1
	return m
}

// Add counts n bytes. It runs on the data path and is safe for concurrent
// use.
func (m *Meter) Add(n int64) {
	// Mark before counting: TotalAt takes bytes counted after the newest
	// mark as counted in its interval.
	now := time.Now()
	if s := now.UnixNano() / int64(markEvery); s != m.slot.Load() {
		m.markSlot(s, now)
	}
	t := m.total.Add(n)
	if at := m.trigger.Load(); t >= at && m.trigger.CompareAndSwap(at, disarmed) {
		m.signal()
	}
}

func (m *Meter) markSlot(s int64, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// An Add that read the clock before a concurrent one marked a later slot
	// must not append an older mark after it.
	if s <= m.slot.Load() {
		return
	}
	m.slot.Store(s)
	m.marks[m.next] = mark{at: at, total: m.total.Load()}
	m.next = (m.next + 1) % marksKept
	m.count = min(m.count+1, marksKept)
}

func (m *Meter) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Total returns the bytes counted so far.
func (m *Meter) Total() int64 { return m.total.Load() }

// TotalAt returns the total at t, or a lower bound when t falls in an
// interval with traffic: bytes counted in that interval are counted as after
// t, which makes an estimate built on it high rather than low. Before the
// oldest mark kept, it returns that mark's total.
func (m *Meter) TotalAt(t time.Time) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	oldest := (m.next - m.count + marksKept) % marksKept
	if t.Before(m.marks[oldest].at) {
		return m.marks[oldest].total
	}
	i := m.count - 1
	for m.marks[(oldest+i)%marksKept].at.After(t) {
		i--
	}
	// mk is the newest mark no later than t. Every byte counted after it fell
	// in its interval, since a byte in a later one makes a new mark; so past
	// the interval's end, the total is known.
	mk := m.marks[(oldest+i)%marksKept]
	if t.UnixNano() < (mk.at.UnixNano()/int64(markEvery)+1)*int64(markEvery) {
		return mk.total
	}
	if i+1 < m.count {
		return m.marks[(oldest+i+1)%marksKept].total
	}
	return m.total.Load()
}

// Arm makes the meter signal Wake once the total reaches at, replacing any
// earlier value. If it already has, it signals at once.
func (m *Meter) Arm(at int64) {
	m.trigger.Store(at)
	if m.total.Load() >= at && m.trigger.CompareAndSwap(at, disarmed) {
		m.signal()
	}
}

// Disarm cancels Arm.
func (m *Meter) Disarm() { m.trigger.Store(disarmed) }

// Wake receives once after the total reaches the armed value. A signal not
// yet received stays pending, so a receiver can see a stale one.
func (m *Meter) Wake() <-chan struct{} { return m.wake }
