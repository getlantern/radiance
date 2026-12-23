package datacap

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/events"
)

const (
	allotment = 1_000_000
	pct       = allotment / 100
)

type fakeServer struct {
	mu    sync.Mutex
	info  Info
	err   error
	reads int
	total func() int64
}

func (f *fakeServer) read(context.Context) (*Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	info := f.info
	if f.total != nil {
		u := *info.Usage
		u.BytesUsed = strconv.FormatInt(f.total(), 10)
		info.Usage = &u
	}

	return &info, nil
}

func (f *fakeServer) setCapped(used int64, end time.Time) {
	f.setCappedOf(used, allotment, end)
}

func (f *fakeServer) setCappedOf(used, allotted int64, end time.Time) {
	f.set(Info{Enabled: true, Usage: &Usage{
		BytesAllotted:      strconv.FormatInt(allotted, 10),
		BytesUsed:          strconv.FormatInt(used, 10),
		AllotmentStartTime: end.Add(-24 * time.Hour).Format(time.RFC3339),
		AllotmentEndTime:   end.Format(time.RFC3339),
	}})
}

func (f *fakeServer) setUnmetered() {
	f.set(Info{Enabled: true, Usage: &Usage{BytesAllotted: strconv.Itoa(allotment), BytesUsed: "0"}})
}

func (f *fakeServer) set(info Info) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = nil
	f.info = info
}

func (f *fakeServer) fail() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = errors.New("unreachable")
}

func (f *fakeServer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func newEstimator(t *testing.T, read ReadFunc) *Estimator {
	e := New(read)
	t.Cleanup(e.Close)
	return e
}

// start returns a connected estimator that has taken its first reading, once
// the minimum gap after it has passed.
func start(t *testing.T, srv *fakeServer) *Estimator {
	e := newEstimator(t, srv.read)
	connect(e)
	add(e, 1)
	time.Sleep(minGap)
	return e
}

func capped(t *testing.T, used int64) (*Estimator, *fakeServer, time.Time) {
	srv := &fakeServer{}
	end := time.Now().Add(24 * time.Hour)
	srv.setCapped(used, end)
	return start(t, srv), srv, end
}

func trackingEstimator(t *testing.T) (*Estimator, *fakeServer) {
	srv := &fakeServer{}
	srv.setCapped(0, time.Now().Add(24*time.Hour))
	e := newEstimator(t, srv.read)
	srv.total = e.total.Load
	connect(e)
	e.Start()
	synctest.Wait()
	time.Sleep(minGap)
	return e, srv
}

func connect(e *Estimator) {
	e.SetConnected(true)
	synctest.Wait()
}

func disconnect(e *Estimator) {
	e.SetConnected(false)
	synctest.Wait()
}

func reconnect(e *Estimator) {
	disconnect(e)
	connect(e)
}

// add counts n bytes and waits for any reading it starts.
func add(e *Estimator, n int64) {
	e.Sample()
	e.Add(n)
	synctest.Wait()
}

func info(t *testing.T, e *Estimator) *Info {
	t.Helper()
	info, err := e.Info()
	require.NoError(t, err)
	return info
}

func countEvents(t *testing.T) *atomic.Int32 {
	var n atomic.Int32
	sub := events.Subscribe(func(InfoEvent) { n.Add(1) })
	t.Cleanup(sub.Unsubscribe)
	return &n
}

func TestStartupReadingSurvivesConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(60*pct, time.Now().Add(time.Hour))
		release := make(chan struct{})
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			<-release
			return srv.read(ctx)
		})
		e.Start()
		connect(e)
		add(e, 1)
		e.Start()
		_, err := e.Info()
		require.ErrorIs(t, err, ErrUnavailable)
		close(release)
		synctest.Wait()
		require.Equal(t, "600000", info(t, e).Usage.BytesUsed)
		e.Start()
		time.Sleep(59 * time.Minute)
		synctest.Wait()
		require.Equal(t, 1, srv.count())
	})
}

func TestFailedBaselineRetriesOnlyOnTraffic(t *testing.T) {
	for _, trigger := range []string{"startup", "traffic"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := &fakeServer{}
				srv.fail()
				e := newEstimator(t, srv.read)
				if trigger == "startup" {
					e.Start()
					synctest.Wait()
				}
				connect(e)
				if trigger == "traffic" {
					add(e, 1)
				}
				_, err := e.Info()
				require.ErrorIs(t, err, ErrUnavailable)
				add(e, 1)
				require.Equal(t, 1, srv.count())
				time.Sleep(48 * time.Hour)
				synctest.Wait()
				require.Equal(t, 1, srv.count())
				srv.setCapped(0, time.Now().Add(time.Hour))
				add(e, 1)
				require.Equal(t, 2, srv.count())
				assert.True(t, info(t, e).Enabled)
			})
		})
	}
}

func TestIdleDeviceMakesNoRequestsBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(time.Hour))
		e := newEstimator(t, srv.read)
		add(e, allotment)
		connect(e)
		reconnect(e)
		e.AddIdle(1)
		synctest.Wait()
		_, err := e.Info()
		require.ErrorIs(t, err, ErrUnavailable)
		require.Zero(t, srv.count())
		add(e, 1)
		time.Sleep(59 * time.Minute)
		reconnect(e)
		assert.Equal(t, 1, srv.count())
	})
}

func TestOnlyServerConfirmsExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, 0)
		srv.fail()
		add(e, allotment)
		require.Equal(t, 2, srv.count())
		got := info(t, e)
		assert.False(t, got.Exhausted)
		assert.Equal(t, strconv.Itoa(allotment), got.Usage.BytesUsed)
		add(e, 2*pct)
		assert.Equal(t, strconv.Itoa(102*pct), info(t, e).Usage.BytesUsed)
		assert.Equal(t, 2, srv.count(), "no request during backoff")
		srv.setCapped(allotment, end)
		time.Sleep(backoff(1))
		add(e, 1)
		require.Equal(t, 3, srv.count())
		assert.True(t, info(t, e).Exhausted)
		assert.True(t, info(t, e).Exhausted)
	})
}

func TestStepReadings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv := trackingEstimator(t)

		var readings []int
		for i := 1; i <= 100; i++ {
			time.Sleep(confirmDelay)
			before := srv.count()
			add(e, pct)
			if srv.count() != before {
				readings = append(readings, i)
			}
		}
		assert.Equal(t, []int{5, 10, 15, 20, 25, 30, 35, 40, 45, 50, 55, 60, 65, 70, 75, 80, 85, 90, 92, 94, 96, 98, 100}, readings)

		add(e, 10*pct)
		assert.Equal(t, 1+len(readings), srv.count(), "none once the server shows the allotment spent")
	})
}

func TestStepsCrossedTogetherTakeOneReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv := trackingEstimator(t)

		add(e, 30*pct)
		assert.Equal(t, 2, srv.count())
		time.Sleep(minGap)
		add(e, 4*pct)
		assert.Equal(t, 2, srv.count(), "the steps up to 30% were all taken")
		add(e, pct)
		assert.Equal(t, 3, srv.count(), "35%")
	})
}

func TestStepWithinGapWaitsForTrafficAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv := trackingEstimator(t)

		add(e, 5*pct)
		require.Equal(t, 2, srv.count())
		time.Sleep(minGap - time.Second)
		add(e, 5*pct)
		require.Equal(t, 2, srv.count(), "10% within a minute of the 5% reading")
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Equal(t, 2, srv.count(), "no request without traffic")
		add(e, 1)
		assert.Equal(t, 3, srv.count(), "the first traffic after the gap")
	})
}

func TestRepeatedCrossingsAfterCorrection(t *testing.T) {
	for _, tc := range []struct{ from, to int64 }{
		{4, 5}, {43, 45}, {49, 50}, {79, 80}, {89, 90}, {91, 92}, {97, 98}, {99, 100},
	} {
		t.Run(strconv.FormatInt(tc.to, 10), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := tc.from * pct
				e, srv, _ := capped(t, base)
				for i := range 2 {
					time.Sleep(minGap)
					add(e, tc.to*pct-base-1)
					require.Equal(t, 1+i, srv.count())
					add(e, 1)
					require.Equal(t, 2+i, srv.count())
					require.Equal(t, strconv.FormatInt(base, 10), info(t, e).Usage.BytesUsed)
				}
			})
		})
	}
}

func TestDelayedReadingsAcrossConsecutiveSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, 96*pct)
		add(e, 2*pct)
		time.Sleep(minGap)
		srv.setCapped(98*pct, end)
		add(e, 2*pct)
		srv.setCapped(allotment, end)
		time.Sleep(confirmDelay)
		e.Sample()
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		e.Add(1)
		synctest.Wait()
		require.True(t, info(t, e).Exhausted)
	})
}

func TestUncappedRecheckedOnlyOnTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		e := start(t, srv)
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		add(e, allotment)
		time.Sleep(uncappedRetry)
		e.Sample()
		e.AddIdle(1)
		synctest.Wait()
		require.Equal(t, 1, srv.count())
		add(e, 1)
		require.True(t, info(t, e).Enabled)
	})
}

func TestHigherCrossingReplacesPendingConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, 49*pct)
		add(e, pct)
		time.Sleep(minGap)
		srv.setCapped(51*pct, end)
		add(e, 31*pct)
		require.Equal(t, "510000", info(t, e).Usage.BytesUsed)
		time.Sleep(minGap)
		add(e, 1)
		require.Equal(t, 3, srv.count(), "past the 50% deadline, before the 80% one")
		time.Sleep(confirmDelay - minGap)
		srv.setCapped(81*pct, end)
		add(e, 1)
		require.Equal(t, 4, srv.count())
	})
}

func TestNextStepBeyondFull(t *testing.T) {
	for _, tc := range []struct{ used, want int64 }{
		{allotment, 102 * pct},
		{102*pct - 1, 102 * pct},
		{102 * pct, 104 * pct},
	} {
		assert.Equal(t, tc.want, markAbove(tc.used, allotment), "used %d bytes", tc.used)
	}
}

func TestConfirmationDoesNotCarryAcrossAllotments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, 48*pct)

		add(e, 2*pct)
		require.Equal(t, 2, srv.count(), "the 50% step comes back low")

		// The server rolls over before the device clock reaches end.
		srv.setCapped(0, end.Add(24*time.Hour))
		time.Sleep(confirmDelay)
		add(e, 1)
		require.Equal(t, 3, srv.count(), "the confirmation finds the next allotment")

		// The server lags, counting none of the traffic below.
		srv.setCapped(48*pct, end.Add(24*time.Hour))
		time.Sleep(minGap)
		add(e, 50*pct)
		require.Equal(t, 4, srv.count(), "a step past 50% of the new allotment comes back low")
		time.Sleep(confirmDelay)
		add(e, 1)
		assert.Equal(t, 5, srv.count(), "the new allotment's 50% gets its own confirmation")
	})
}

func TestFailedConfirmationStaysDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, 48*pct)

		add(e, 2*pct)
		require.Equal(t, 2, srv.count(), "the 50% step comes back low")

		srv.fail()
		time.Sleep(confirmDelay)
		add(e, 1)
		require.Equal(t, 3, srv.count(), "the confirmation fails")

		srv.setCapped(50*pct, end)
		time.Sleep(time.Minute)
		add(e, 1)
		assert.Equal(t, 4, srv.count(), "it is taken again after the backoff")
	})
}

func TestBackoff(t *testing.T) {
	for n, want := range map[int]time.Duration{
		1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 4: 8 * time.Minute,
		5: 16 * time.Minute, 6: 30 * time.Minute, 7: 30 * time.Minute, 100: 30 * time.Minute,
	} {
		assert.Equal(t, want, backoff(n), "after %d failures", n)
	}
}

func TestFailedReadingBacksOffOnTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, _ := capped(t, 0)

		srv.fail()
		add(e, 5*pct)
		require.Equal(t, 2, srv.count(), "the 5% step fails")
		for n := 1; n <= 7; n++ {
			time.Sleep(backoff(n) - time.Second)
			add(e, 20*pct)
			require.Equal(t, 1+n, srv.count(), "within the backoff after %d failures, whatever the traffic", n)
			time.Sleep(time.Second)
			add(e, 1)
			require.Equal(t, 2+n, srv.count(), "the first traffic after it")
		}

		srv.setCapped(0, time.Now().Add(48*time.Hour))
		time.Sleep(maxBackoff)
		add(e, 1)
		require.Equal(t, 10, srv.count())
		srv.fail()
		time.Sleep(minGap)
		add(e, 5*pct)
		require.Equal(t, 11, srv.count())
		time.Sleep(time.Minute)
		add(e, 1)
		assert.Equal(t, 12, srv.count(), "a success resets the backoff")
	})
}

func TestInvalidBaselineRetriesOnTraffic(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeServer)
	}{
		{"malformed", func(s *fakeServer) { s.set(Info{Enabled: true, Usage: &Usage{BytesAllotted: "lots", BytesUsed: "0"}}) }},
		{"no usage", func(s *fakeServer) { s.set(Info{Enabled: true}) }},
		{"expired", func(s *fakeServer) { s.setCapped(allotment, time.Now().Add(-time.Minute)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := &fakeServer{}
				tc.setup(srv)
				e := start(t, srv)
				_, err := e.Info()
				require.ErrorIs(t, err, ErrUnavailable)
				time.Sleep(backoff(1))
				srv.setCapped(0, time.Now().Add(time.Hour))
				add(e, 1)
				assert.Equal(t, "0", info(t, e).Usage.BytesUsed)
			})
		})
	}
}

func TestAllotmentResetsAndVerifiesWhileIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, 95*pct)

		srv.setUnmetered()
		time.Sleep(time.Until(end))
		synctest.Wait()
		require.Equal(t, 2, srv.count())
		got := info(t, e)
		assert.Equal(t, "0", got.Usage.BytesUsed)
		assert.Empty(t, got.Usage.AllotmentEndTime)

		next := end.Add(24 * time.Hour)
		srv.setCapped(5*pct, next)
		time.Sleep(minGap)
		add(e, 5*pct-1)
		assert.Equal(t, 2, srv.count(), "no step carried over from the last allotment")
		add(e, 1)
		assert.Equal(t, 3, srv.count(), "the new allotment's first step")
		assert.Equal(t, next.Format(time.RFC3339), info(t, e).Usage.AllotmentEndTime)
	})
}

func TestSpentAllotmentMakesNoRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, allotment)
		pushes := countEvents(t)

		for range 30 {
			time.Sleep(time.Minute)
			add(e, 2*pct)
		}
		assert.Zero(t, pushes.Load(), "no progress while spent")
		assert.True(t, info(t, e).Exhausted)
		assert.Equal(t, 1, srv.count(), "no reading after the allotment is spent")

		reconnect(e)
		assert.Equal(t, 1, srv.count(), "no connect reading while spent")

		srv.setCapped(5*pct, end.Add(24*time.Hour))
		time.Sleep(time.Until(end))
		synctest.Wait()
		assert.Equal(t, 2, srv.count())
		assert.Equal(t, "50000", info(t, e).Usage.BytesUsed)
	})
}

func TestTrafficReadingWaitsForTheGapAfterABaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		e := newEstimator(t, srv.read)
		connect(e)
		e.Start()
		synctest.Wait()
		add(e, 5*pct)
		require.Equal(t, 1, srv.count(), "within a minute of the baseline")
		time.Sleep(minGap)
		add(e, 1)
		assert.Equal(t, 2, srv.count())
	})
}

func TestTrafficDuringBaselineCountsTowardSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(0, end)
		release := make(chan struct{})
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			if srv.count() == 0 {
				<-release
			}
			return srv.read(ctx)
		})
		connect(e)
		e.Start()
		synctest.Wait()
		add(e, 80*pct)
		close(release)
		synctest.Wait()
		require.Equal(t, 1, srv.count())
		srv.setCapped(80*pct, end)
		time.Sleep(minGap)
		add(e, 1)
		assert.Equal(t, 2, srv.count(), "the steps crossed during the baseline")
	})
}

func TestFailedRolloverRetriesOnlyOnTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, allotment)
		pushes := countEvents(t)
		srv.fail()
		time.Sleep(time.Until(end))
		synctest.Wait()
		require.Equal(t, 2, srv.count())
		assert.Equal(t, int32(1), pushes.Load(), "the cleared exhaustion despite the failed reading")
		got := info(t, e)
		assert.False(t, got.Exhausted)
		require.Equal(t, &Usage{BytesAllotted: "1000000", BytesUsed: "0"}, got.Usage)
		add(e, 123)
		require.Equal(t, "123", info(t, e).Usage.BytesUsed)
		time.Sleep(backoff(1))
		synctest.Wait()
		require.Equal(t, 2, srv.count())
		add(e, 1)
		require.Equal(t, 3, srv.count())
		assert.Equal(t, int32(1), pushes.Load(), "once per allotment")
	})
}

func TestAllotmentEndPublishedWithinTheGap(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  time.Duration
		fail bool
	}{
		{"recent reading", minGap / 2, false},
		{"failed reading", minGap + minGap/2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := &fakeServer{}
				end := time.Now().Add(tc.end)
				srv.setCapped(95*pct, end)
				e := newEstimator(t, srv.read)
				connect(e)
				add(e, 1)
				pushes := countEvents(t)
				if tc.fail {
					time.Sleep(minGap)
					srv.fail()
					add(e, 2*pct)
					require.Equal(t, 2, srv.count())
				}
				before := srv.count()
				time.Sleep(time.Until(end))
				synctest.Wait()
				require.Equal(t, before+1, srv.count())
				assert.Equal(t, int32(1), pushes.Load())
				require.Equal(t, "0", info(t, e).Usage.BytesUsed)
			})
		})
	}
}

func TestRolloverPublishesBeforeVerificationWhileDisconnected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		end := time.Now().Add(time.Hour)
		srv := &fakeServer{}
		srv.setCapped(allotment, end)
		release := make(chan struct{})
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			got, err := srv.read(ctx)
			if srv.count() == 2 {
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return got, err
		})
		connect(e)
		e.Start()
		synctest.Wait()
		disconnect(e)
		pushes := countEvents(t)
		next := end.Add(24 * time.Hour)
		srv.setCappedOf(10, 2*allotment, next)
		time.Sleep(time.Until(end))
		synctest.Wait()
		require.Equal(t, 2, srv.count())
		require.Equal(t, int32(1), pushes.Load())
		got := info(t, e)
		require.False(t, got.Exhausted)
		require.Equal(t, &Usage{BytesAllotted: "1000000", BytesUsed: "0"}, got.Usage)
		close(release)
		synctest.Wait()
		require.Equal(t, "2000000", info(t, e).Usage.BytesAllotted)
		require.Equal(t, "10", info(t, e).Usage.BytesUsed)
		require.Equal(t, int32(2), pushes.Load())
		srv.setUnmetered()
		time.Sleep(time.Until(next))
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		time.Sleep(48 * time.Hour)
		synctest.Wait()
		require.Equal(t, 3, srv.count())
	})
}

func TestRolloverSupersedesInFlightReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(minGap + time.Second)
		srv.setCapped(0, end)
		release := make(chan struct{})
		var canceled atomic.Bool
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			got, err := srv.read(ctx)
			if srv.count() == 2 {
				<-ctx.Done()
				canceled.Store(true)
				<-release
			}
			return got, err
		})
		connect(e)
		add(e, 1)
		time.Sleep(minGap)
		srv.setCapped(allotment, end.Add(time.Hour))
		add(e, 5*pct)
		time.Sleep(time.Until(end))
		synctest.Wait()
		require.True(t, canceled.Load())
		require.Equal(t, 2, srv.count())
		require.Equal(t, "0", info(t, e).Usage.BytesUsed)
		srv.setCapped(42, end.Add(24*time.Hour))
		close(release)
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		require.Equal(t, "42", info(t, e).Usage.BytesUsed)
	})
}

func TestInfoHandlesDelayedExpiryTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, allotment)
		e.mu.Lock()
		e.stopExpiryLocked()
		e.mu.Unlock()
		time.Sleep(time.Until(end))
		srv.fail()
		require.Equal(t, "0", info(t, e).Usage.BytesUsed)
		synctest.Wait()
		require.Equal(t, 2, srv.count())
		require.False(t, info(t, e).Exhausted)
		synctest.Wait()
		require.Equal(t, 2, srv.count())
	})
}

func TestCorrectionsKeepExpiryUntilDeadlineChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, 0)
		expiry := func() *time.Timer {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.expiry
		}
		timer := expiry()
		require.NotNil(t, timer)
		srv.setCapped(5*pct, end)
		add(e, 5*pct)
		require.Same(t, timer, expiry())

		time.Sleep(minGap)
		next := end.Add(time.Hour)
		srv.setCapped(10*pct, next)
		add(e, 5*pct)
		require.NotSame(t, timer, expiry())
		time.Sleep(time.Until(end))
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		srv.setUnmetered()
		time.Sleep(time.Until(next))
		synctest.Wait()
		require.Equal(t, 4, srv.count())
	})
}

func TestRefreshAndCloseCancelExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, allotment)
		srv.setCapped(123, end.Add(time.Hour))
		e.Refresh()
		synctest.Wait()
		time.Sleep(time.Until(end))
		synctest.Wait()
		require.Equal(t, 2, srv.count())
		require.Equal(t, "123", info(t, e).Usage.BytesUsed)
		e.Close()
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		require.Equal(t, 2, srv.count())
	})
}

func TestProgressPublishedOncePerMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pushes := countEvents(t)
		e, srv, _ := capped(t, 0)
		require.Equal(t, int32(1), pushes.Load(), "the baseline")

		add(e, pct)
		assert.Equal(t, int32(2), pushes.Load())
		add(e, pct)
		assert.Equal(t, int32(2), pushes.Load(), "within a minute of the last publication")
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, int32(2), pushes.Load(), "nothing after traffic stops")
		add(e, pct/2)
		assert.Equal(t, int32(2), pushes.Load(), "nothing before the next percent")
		add(e, pct/2)
		assert.Equal(t, int32(3), pushes.Load())
		assert.Equal(t, 1, srv.count(), "below the first step")
	})
}

func TestConcurrentTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv := trackingEstimator(t)

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 100 {
					e.Add(pct / 8)
					time.Sleep(time.Second)
				}
			})
		}
		time.Sleep(50 * time.Second)
		e.Refresh()
		wg.Wait()
		synctest.Wait()
		assert.Greater(t, srv.count(), 1)
		assert.Greater(t, e.next.Load(), e.total.Load(), "armed past the traffic counted")
	})
}

func TestRefreshReplacesOutstandingReadingWithoutTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(85*pct, time.Now().Add(time.Hour))
		release := make(chan struct{})
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			info, err := srv.read(ctx)
			if srv.count() == 1 {
				<-ctx.Done()
				<-release
			}
			return info, err
		})
		e.Start()
		synctest.Wait()
		e.Refresh()
		e.Refresh()
		synctest.Wait()
		require.Equal(t, 1, srv.count())
		srv.setCapped(0, time.Now().Add(time.Hour))
		close(release)
		synctest.Wait()
		require.Equal(t, 2, srv.count())
		require.Equal(t, "0", info(t, e).Usage.BytesUsed)
	})
}

func TestCrossingDuringReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(49*pct, end)
		release := make(chan struct{})
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			if srv.count() == 2 {
				<-release
			}
			return srv.read(ctx)
		})
		connect(e)
		add(e, 1)
		time.Sleep(minGap)
		add(e, pct)
		time.Sleep(confirmDelay)
		add(e, 1)
		time.Sleep(time.Second)
		add(e, 31*pct)
		require.Equal(t, 2, srv.count())
		srv.setCapped(51*pct, end)
		close(release)
		synctest.Wait()
		require.Equal(t, "510000", info(t, e).Usage.BytesUsed)
		time.Sleep(minGap)
		add(e, 1)
		require.Equal(t, 4, srv.count(), "the step during the request remains due")
		time.Sleep(confirmDelay)
		srv.setCapped(80*pct, end)
		add(e, 1)
		require.Equal(t, "800000", info(t, e).Usage.BytesUsed)
	})
}

func TestRefreshClearsConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, _ := capped(t, 49*pct)
		add(e, pct)
		e.Refresh()
		synctest.Wait()
		time.Sleep(confirmDelay)
		add(e, 1)
		require.Equal(t, 3, srv.count())
	})
}

func TestBytesReportedAfterDisconnectCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, _ := capped(t, 48*pct)
		disconnect(e)
		add(e, 2*pct)
		assert.Equal(t, strconv.Itoa(50*pct), info(t, e).Usage.BytesUsed)
		require.Equal(t, 1, srv.count(), "no reading while disconnected")
		connect(e)
		require.Equal(t, 1, srv.count(), "nor on connecting")
		add(e, 1)
		assert.Equal(t, 2, srv.count(), "the step crossed by the late bytes")
	})
}

func TestConfirmationSurvivesCapChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, end := capped(t, 79*pct)
		srv.setCappedOf(70*pct, 95*pct, end)
		add(e, pct)
		require.Equal(t, 2, srv.count(), "the 80% step comes back low under a new cap")
		srv.setCappedOf(80*pct, 95*pct, end)
		time.Sleep(confirmDelay)
		add(e, 1)
		require.Equal(t, 3, srv.count(), "the confirmation is still due")
	})
}

func TestIdleBytesWaitForTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, _ := capped(t, 48*pct)
		e.AddIdle(2 * pct)
		synctest.Wait()
		require.Equal(t, 1, srv.count())
		assert.Equal(t, strconv.Itoa(50*pct), info(t, e).Usage.BytesUsed)
		time.Sleep(confirmDelay - minGap/2)
		add(e, 1)
		require.Equal(t, 2, srv.count(), "the step the idle bytes crossed")
		time.Sleep(minGap)
		add(e, 1)
		assert.Equal(t, 3, srv.count(), "50% is confirmed on the clock its idle bytes started")
	})
}

func TestIdleBytesDueReadingStartsOnUnmeteredTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, srv, _ := capped(t, 48*pct)
		time.Sleep(minGap)
		e.AddIdle(2 * pct)
		synctest.Wait()
		require.Equal(t, 1, srv.count())
		add(e, 0)
		assert.Equal(t, 2, srv.count())
		time.Sleep(minGap)
		add(e, 0)
		assert.Equal(t, 2, srv.count(), "nothing is due")
	})
}

func TestCrossingDuringBaselineBackoffIsConfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.fail()
		e := newEstimator(t, srv.read)
		connect(e)
		e.Start()
		synctest.Wait()
		add(e, 80*pct)
		require.Equal(t, 1, srv.count())

		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(0, end)
		time.Sleep(minGap)
		add(e, 1)
		require.Equal(t, 2, srv.count())

		srv.setCapped(80*pct, end)
		time.Sleep(confirmDelay)
		add(e, 1)
		require.Equal(t, 3, srv.count())
	})
}

func TestBackoffAcrossAllotmentsDropsOldCrossings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(10*time.Minute))
		e := start(t, srv)
		time.Sleep(7 * time.Minute)
		srv.fail()
		add(e, 5*pct)
		require.Equal(t, 2, srv.count())
		add(e, 55*pct)

		srv.setCapped(0, time.Now().Add(24*time.Hour))
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		time.Sleep(confirmDelay)
		add(e, 1)
		assert.Equal(t, 3, srv.count(), "the old allotment's traffic crosses nothing")
	})
}

func TestCrossingInTheGapAfterAnAllotmentEndsIsConfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(minGap+10*time.Second))
		e := start(t, srv)
		add(e, 5*pct)
		require.Equal(t, 2, srv.count())
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		time.Sleep(20 * time.Second)
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		add(e, 1)
		add(e, 50*pct)
		require.Equal(t, 3, srv.count(), "still in the gap")

		time.Sleep(minGap)
		add(e, 1)
		require.Equal(t, 4, srv.count())
		srv.setCapped(50*pct, time.Now().Add(24*time.Hour))
		time.Sleep(confirmDelay)
		add(e, 1)
		require.Equal(t, 5, srv.count())
	})
}

func TestCloseCancelsTheReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			reads.Add(1)
			<-ctx.Done()
			return &Info{}, nil
		})
		connect(e)
		add(e, 1)
		e.Close()
		assert.Equal(t, int32(1), reads.Load())
		_, err := e.Info()
		assert.ErrorIs(t, err, errClosed)
	})
}

func TestReadingFinishesThroughADisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(85*pct, time.Now().Add(time.Hour))
		release := make(chan struct{})
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			<-release
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return srv.read(ctx)
		})
		connect(e)
		add(e, 1)
		disconnect(e)
		close(release)
		synctest.Wait()
		time.Sleep(minGap)
		add(e, 5*pct)
		require.Equal(t, 1, srv.count(), "disconnected traffic starts nothing")
		connect(e)
		add(e, 1)
		assert.Equal(t, 2, srv.count())
	})
}

func TestCloseAfterRefreshStartsNoReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		release := make(chan struct{})
		e := newEstimator(t, func(ctx context.Context) (*Info, error) {
			reads.Add(1)
			<-release
			return nil, ctx.Err()
		})
		e.Start()
		synctest.Wait()
		e.Refresh()
		go e.Close()
		synctest.Wait()
		close(release)
		synctest.Wait()
		assert.Equal(t, int32(1), reads.Load())
	})
}

// The real clock supplies a monotonic reading that synctest lacks.
func TestWaitsUseTheDeviceClock(t *testing.T) {
	srv := &fakeServer{}
	srv.setCapped(48*pct, time.Now().Add(24*time.Hour))
	e := newEstimator(t, srv.read)
	e.SetConnected(true)
	e.Start()
	require.Eventually(t, func() bool {
		_, err := e.Info()
		return err == nil
	}, 3*time.Second, time.Millisecond)
	e.AddIdle(2 * pct)

	e.mu.Lock()
	defer e.mu.Unlock()
	for name, at := range map[string]time.Time{
		"notBefore": e.notBefore, "confirmAfter": e.confirmAfter, "lastPublish": e.lastPublish,
	} {
		assert.False(t, at.IsZero(), name)
		// == also compares the monotonic reading.
		assert.True(t, at == at.Round(0), "%s has a monotonic reading", name)
	}
}

func BenchmarkMeteredTraffic(b *testing.B) {
	e := &Estimator{connected: true, r: &reading{allotted: 1 << 60, end: time.Now().Add(time.Hour)}, step: 1 << 55}
	e.armLocked(wallNow(), 0)
	for b.Loop() {
		e.Add(1500)
	}
}
