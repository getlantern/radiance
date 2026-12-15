package datacap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/events"
)

const allotment = 1_000_000

type fakeServer struct {
	mu    sync.Mutex
	info  Info
	err   error
	reads int
}

func (f *fakeServer) read(context.Context) (*Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	info := f.info
	if info.Usage != nil {
		u := *info.Usage
		info.Usage = &u
	}
	return &info, nil
}

func (f *fakeServer) setCapped(used int64, end time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = nil
	f.info = Info{Enabled: true, Usage: &Usage{
		BytesAllotted:      strconv.Itoa(allotment),
		BytesUsed:          strconv.FormatInt(used, 10),
		AllotmentStartTime: end.Add(-24 * time.Hour).Format(time.RFC3339),
		AllotmentEndTime:   end.Format(time.RFC3339),
	}}
}

// setUnmetered is a capped device the server has no usage record for yet.
func (f *fakeServer) setUnmetered() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = nil
	f.info = Info{Enabled: true, Usage: &Usage{
		BytesAllotted: strconv.Itoa(allotment),
		BytesUsed:     "0",
	}}
}

func (f *fakeServer) setUncapped() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = nil
	f.info = Info{Enabled: false}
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

func initSettings(t *testing.T) string {
	settings.Reset()
	dir := t.TempDir()
	require.NoError(t, settings.InitSettings(dir))
	t.Cleanup(settings.Reset)
	return dir
}

// newEstimator returns an estimator that is closed when the test ends.
func newEstimator(t *testing.T, m *Meter, read ReadFunc) *Estimator {
	e := New(m, read)
	t.Cleanup(e.Close)
	return e
}

// start connects an estimator against srv inside the current bubble and
// waits for its connect reading.
func start(t *testing.T, srv *fakeServer) (*Estimator, *Meter) {
	m := NewMeter()
	e := newEstimator(t, m, srv.read)
	connect(e)
	return e, m
}

// connect connects e and waits for its connect reading.
func connect(e *Estimator) {
	e.SetConnected(true)
	synctest.Wait()
}

func disconnect(e *Estimator) {
	e.SetConnected(false)
	synctest.Wait()
}

// traffic adds n bytes in chunks spread over d, letting the estimator react
// to each.
func traffic(m *Meter, n int64, d time.Duration) {
	const chunks = 10
	for range chunks {
		m.Add(n / chunks)
		time.Sleep(d / chunks)
		synctest.Wait()
	}
}

func pending(e *Estimator) int {
	info, ok := e.Info()
	if !ok {
		return 0
	}
	return info.PendingWarning
}

func TestIdleDeviceMakesNoRequests(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(48*time.Hour))
		start(t, srv)
		assert.Equal(t, 1, srv.count(), "one reading at connect")
		time.Sleep(36 * time.Hour)
		synctest.Wait()
		assert.Equal(t, 1, srv.count())
	})
}

func TestWarningsFromLocalBytes(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(0, end)
		e, m := start(t, srv)
		assert.Zero(t, pending(e))

		traffic(m, allotment/2, time.Minute)
		assert.Equal(t, LevelHalf, pending(e), "50% from local bytes alone")
		assert.Equal(t, 1, srv.count(), "no reading before stepGap")

		info, ok := e.Info()
		require.True(t, ok)
		assert.Equal(t, end.Format(time.RFC3339), info.Usage.AllotmentEndTime)
		assert.Equal(t, strconv.Itoa(allotment/2), info.Usage.BytesUsed)
		assert.False(t, info.Exhausted)
	})
}

func TestFullWarningAllowsForMissedTraffic(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		m := NewMeter()
		// Traffic the server hasn't counted yet when the reading is taken.
		time.Sleep(time.Minute)
		m.Add(allotment / 10)
		time.Sleep(time.Minute - 5*time.Second)
		srv.setCapped(allotment*92/100, end)

		e := newEstimator(t, m, srv.read)
		connect(e)

		assert.Equal(t, LevelFull, pending(e),
			"92% read plus 10% sent within fullLag reaches 100% early, rather than after the throttle")
		info, _ := e.Info()
		assert.Equal(t, strconv.Itoa(allotment*92/100), info.Usage.BytesUsed,
			"the displayed estimate allows only lowLag, which the earlier bytes are outside")
	})
}

func TestReadingAboveLevelWarnsAtOnce(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment*85/100, time.Now().Add(24*time.Hour))
		e, _ := start(t, srv)
		assert.Equal(t, LevelHigh, pending(e), "only the highest level crossed")
	})
}

func TestAckStopsRepeatAndSurvivesRestart(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		endStr := end.Format(time.RFC3339)
		srv.setCapped(allotment*60/100, end)
		e, _ := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		assert.ErrorIs(t, e.Ack(42, endStr), ErrInvalidLevel)
		require.NoError(t, e.Ack(LevelHalf, endStr))
		assert.Zero(t, pending(e))
		e.Close()

		// A new estimator, as after a process restart, reads the record.
		e2, m2 := start(t, srv)
		assert.Zero(t, pending(e2), "an acknowledged level isn't raised again")
		traffic(m2, allotment/4, time.Minute)
		assert.Equal(t, LevelHigh, pending(e2))

		require.NoError(t, e2.Ack(LevelHigh, end.Add(-24*time.Hour).Format(time.RFC3339)))
		assert.Equal(t, LevelHigh, pending(e2), "an ack for an earlier allotment is ignored")
	})
}

func TestAckHandsOverEarlierLevels(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment*85/100, end)
		m := NewMeter()
		e := newEstimator(t, m, srv.read)
		require.NoError(t, e.Ack(LevelHigh, end.Format(time.RFC3339)), "the app's saved level, before any run")

		connect(e)
		assert.Zero(t, pending(e))
	})
}

func TestAllotmentEndsLocally(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(allotment*95/100, end)
		e, m := start(t, srv)
		require.Equal(t, LevelHigh, pending(e))

		time.Sleep(time.Hour)
		synctest.Wait()
		info, _ := e.Info()
		assert.Equal(t, "0", info.Usage.BytesUsed, "usage restarts at the end time")
		assert.Empty(t, info.Usage.AllotmentEndTime)
		assert.Zero(t, pending(e), "the old allotment's warning has expired")
		assert.Equal(t, 1, srv.count(), "no request until traffic")

		next := end.Add(24 * time.Hour)
		srv.setCapped(0, next)
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "the next byte confirms the new allotment")
		info, _ = e.Info()
		assert.Equal(t, next.Format(time.RFC3339), info.Usage.AllotmentEndTime)
	})
}

func TestReadingSchedule(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(48 * time.Hour)
		srv.setCapped(0, end)
		_, m := start(t, srv)

		traffic(m, allotment/10, time.Minute)
		assert.Equal(t, 1, srv.count(), "5% moved, but not stepGap")
		time.Sleep(stepGap)
		synctest.Wait()
		assert.Equal(t, 1, srv.count(), "stepGap passed, but no traffic since")
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "the first byte after stepGap")

		// Near the cap, readings come every nearStepShare and nearGap.
		srv.setCapped(allotment*91/100, end)
		traffic(m, allotment*6/100, time.Minute)
		time.Sleep(stepGap)
		m.Add(1)
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		traffic(m, allotment*nearStepShare*2, 2*nearGap)
		assert.Equal(t, 4, srv.count())
	})
}

func TestUncappedReadsHourlyWithTraffic(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setUncapped()
		e, m := start(t, srv)
		info, ok := e.Info()
		require.True(t, ok)
		assert.False(t, info.Enabled)

		traffic(m, allotment, 30*time.Minute)
		assert.Equal(t, 1, srv.count())
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		assert.Equal(t, 1, srv.count(), "idle")

		srv.setCapped(0, time.Now().Add(24*time.Hour))
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "traffic after the hour")
		info, _ = e.Info()
		assert.True(t, info.Enabled, "a cap that appeared is picked up")
	})
}

func TestFailedReadingRetriesWithTraffic(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.fail()
		e, m := start(t, srv)
		_, ok := e.Info()
		assert.False(t, ok)

		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 1, srv.count(), "not before retryMin")
		time.Sleep(retryMin)
		synctest.Wait()
		assert.Equal(t, 1, srv.count(), "not without traffic")
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 2, srv.count())

		time.Sleep(retryMin)
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "the wait doubles")
		time.Sleep(retryMin)
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 3, srv.count())
	})
}

func TestReadOnRequest(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(100, time.Now().Add(24*time.Hour))
		e, _ := start(t, srv)

		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "100", info.Usage.BytesUsed)
		assert.Equal(t, 1, srv.count(), "the connect reading is recent enough")

		time.Sleep(requestedGap)
		srv.setCapped(200, time.Now().Add(24*time.Hour))
		info, err = e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "200", info.Usage.BytesUsed)
		assert.Equal(t, 2, srv.count())

		disconnect(e)
		info, err = e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "200", info.Usage.BytesUsed)
		assert.Equal(t, 2, srv.count(), "the last reading is recent enough without a run")

		time.Sleep(requestedGap)
		srv.setCapped(300, time.Now().Add(24*time.Hour))
		info, err = e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "300", info.Usage.BytesUsed)
		assert.Equal(t, 3, srv.count(), "without a run, Read takes the reading itself")
	})
}

func TestStaleAllotmentEndBacksOff(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(-time.Minute))
		_, m := start(t, srv)
		for range 5 {
			m.Add(1)
			synctest.Wait()
		}
		assert.Equal(t, 1, srv.count(), "an end already past doesn't trigger readings back to back")

		time.Sleep(retryMin)
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "it retries like a failure")

		srv.setCapped(0, time.Now().Add(24*time.Hour))
		time.Sleep(2 * retryMin)
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 3, srv.count())
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 3, srv.count(), "a current end ends the backoff")
	})
}

func TestAckRejectsUnusableEnd(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment*60/100, end)
		e, _ := start(t, srv)
		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))

		assert.ErrorIs(t, e.Ack(LevelHalf, ""), ErrInvalidAllotmentEnd)
		assert.ErrorIs(t, e.Ack(LevelHalf, "tomorrow"), ErrInvalidAllotmentEnd)
		e.Close()
		e2, _ := start(t, srv)
		assert.Zero(t, pending(e2), "the record for the real allotment is intact")
	})
}

func TestUncappedEstimateNotPushedForTraffic(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		var pushes atomic.Int32
		sub := events.Subscribe(func(InfoEvent) { pushes.Add(1) })
		defer sub.Unsubscribe()
		srv := &fakeServer{}
		srv.setUncapped()
		_, m := start(t, srv)
		require.Equal(t, int32(1), pushes.Load(), "the connect reading")

		traffic(m, 2*pushBytes, pushGap*2)
		assert.Equal(t, int32(1), pushes.Load(), "the server's figures don't change with traffic")
	})
}

func TestStaleReadingShowsNewAllotment(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment, time.Now().Add(-time.Minute))
		e := newEstimator(t, NewMeter(), srv.read)
		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "0", info.Usage.BytesUsed, "ended as soon as it is read, before any evaluate")
		assert.False(t, info.Exhausted)
	})
}

func TestSpentAllotmentMakesNoRequests(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(2 * time.Hour)
		srv.setCapped(allotment, end)
		e, m := start(t, srv)
		want := strconv.Itoa(allotment)
		var pushes atomic.Int32
		sub := events.Subscribe(func(InfoEvent) { pushes.Add(1) })
		defer sub.Unsubscribe()

		traffic(m, 4*pushBytes, 30*time.Minute)
		assert.Zero(t, pushes.Load(), "the estimate doesn't change while spent")
		time.Sleep(requestedGap)
		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, want, info.Usage.BytesUsed, "usage stays at the allotment")
		assert.True(t, info.Exhausted)
		assert.Equal(t, 1, srv.count(), "no reading after the allotment is spent")

		disconnect(e)
		info, err = e.Read(context.Background())
		require.NoError(t, err, "a spent reading is returned without a run")
		assert.Equal(t, want, info.Usage.BytesUsed)

		connect(e)
		assert.Equal(t, 1, srv.count(), "no connect reading while spent")

		time.Sleep(time.Until(end))
		synctest.Wait()
		info, _ = e.Info()
		assert.Equal(t, "0", info.Usage.BytesUsed, "usage restarts at the end time")
		srv.setCapped(0, end.Add(24*time.Hour))
		m.Add(1)
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "the next byte reads the new allotment")
	})
}

func TestSpentReadingExpiresWithoutRun(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(allotment, end)
		e, _ := start(t, srv)
		disconnect(e)

		time.Sleep(time.Hour)
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 2, srv.count(), "a spent reading doesn't outlive its allotment")
	})
}

func TestRefreshReplacesSpentReading(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment, end)
		e, _ := start(t, srv)

		srv.setUncapped()
		e.Refresh()
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "a refresh reads at once")
		info, _ := e.Info()
		assert.False(t, info.Enabled)

		srv.setCapped(allotment, end)
		e.Refresh()
		synctest.Wait()
		disconnect(e)
		require.Equal(t, 3, srv.count())

		srv.setCapped(10, end)
		e.Refresh()
		synctest.Wait()
		assert.Equal(t, 3, srv.count(), "a refresh with no run doesn't read")

		connect(e)
		assert.Equal(t, 4, srv.count(), "the next run takes its connect reading")
		info, _ = e.Info()
		assert.Equal(t, "10", info.Usage.BytesUsed)
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, 4, srv.count(), "the connect reading served the earlier refresh")
	})
}

func TestRefreshDiscardsReadingInFlight(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment, time.Now().Add(24*time.Hour))
		var e *Estimator
		var calls atomic.Int32
		read := func(ctx context.Context) (*Info, error) {
			info, err := srv.read(ctx)
			if calls.Add(1) == 2 {
				srv.setUncapped()
				e.Refresh()
			}
			return info, err
		}
		e = newEstimator(t, NewMeter(), read)
		connect(e)

		e.Refresh()
		synctest.Wait()
		assert.Equal(t, 3, srv.count(), "the reading taken across a refresh is replaced")
		info, _ := e.Info()
		assert.False(t, info.Enabled)
	})
}

func TestRefreshWithFailedReadingKeepsNoWarning(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment*6/10, time.Now().Add(24*time.Hour))
		e, m := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		srv.fail()
		e.Refresh()
		synctest.Wait()
		traffic(m, allotment/10, time.Minute)
		assert.Zero(t, pending(e), "the old account's reading raises nothing")
		_, ok := e.Info()
		assert.False(t, ok, "no estimate from the old account's reading")
	})
}

func TestWarningsDuringSlowReading(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		release := make(chan struct{})
		var calls atomic.Int32
		read := func(ctx context.Context) (*Info, error) {
			if calls.Add(1) == 2 {
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return srv.read(ctx)
		}
		m := NewMeter()
		e := newEstimator(t, m, read)
		connect(e)

		time.Sleep(requestedGap)
		go func() { _, _ = e.Read(context.Background()) }()
		synctest.Wait()
		require.Equal(t, int32(2), calls.Load(), "a reading is in flight")
		m.Add(allotment * 6 / 10)
		synctest.Wait()
		assert.Equal(t, LevelHalf, pending(e), "warned while the reading is in flight")
		close(release)
		synctest.Wait()
	})
}

func TestExhaustionPublishedForSmallTransfer(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		var pushes atomic.Int32
		sub := events.Subscribe(func(InfoEvent) { pushes.Add(1) })
		defer sub.Unsubscribe()
		srv := &fakeServer{}
		srv.setCapped(allotment-100, time.Now().Add(24*time.Hour))
		_, m := start(t, srv)
		before := pushes.Load()

		m.Add(200)
		synctest.Wait()
		assert.Equal(t, before+1, pushes.Load(), "exhaustion is published below pushBytes")
	})
}

func TestNoWarningWithoutAllotmentEnd(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setUnmetered()
		e, m := start(t, srv)

		time.Sleep(requestedGap)
		m.Add(allotment * 6 / 10)
		synctest.Wait()
		assert.Zero(t, pending(e), "no warning that can't be acknowledged")
		assert.Equal(t, 2, srv.count(), "crossing a level takes a reading")

		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment*6/10, end)
		time.Sleep(stepGap)
		m.Add(allotment * 5 / 100)
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		info, ok := e.Info()
		require.True(t, ok)
		assert.Equal(t, LevelHalf, info.PendingWarning)
		assert.Equal(t, end.Format(time.RFC3339), info.Usage.AllotmentEndTime)
	})
}

func TestUncappedReadingRetiresWarning(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment*6/10, time.Now().Add(24*time.Hour))
		e, _ := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		time.Sleep(requestedGap)
		srv.setUncapped()
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Zero(t, pending(e), "a routine uncapped reading retires it")
	})
}

func TestAckMatchesEndAsInstant(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour).UTC()
		srv.setCapped(allotment*6/10, end)
		e, _ := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		require.NoError(t, e.Ack(LevelHalf, end.Format("2006-01-02T15:04:05+00:00")))
		assert.Zero(t, pending(e))
	})
}

func TestAckReportsSaveFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs permissions that bind the test process")
	}
	dir := initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment*6/10, end)
		e, _ := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		assert.Error(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		assert.Equal(t, LevelHalf, pending(e), "a failed ack leaves the warning pending")

		require.NoError(t, os.Chmod(dir, 0o700))
		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		assert.Zero(t, pending(e))
		assert.Equal(t, LevelHalf, loadWarningRecord().Acked)
	})
}

func TestReadAfterClose(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		e, _ := start(t, srv)
		e.Close()
		_, err := e.Read(context.Background())
		assert.ErrorIs(t, err, errClosed)
	})
}

func TestEstimatePushedRepeatedly(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		var pushes atomic.Int32
		sub := events.Subscribe(func(InfoEvent) { pushes.Add(1) })
		defer sub.Unsubscribe()
		end := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
		read := func(context.Context) (*Info, error) {
			return &Info{Enabled: true, Usage: &Usage{
				BytesAllotted: strconv.FormatInt(1<<40, 10), BytesUsed: "0", AllotmentEndTime: end,
			}}, nil
		}
		m := NewMeter()
		e := newEstimator(t, m, read)
		connect(e)

		for i := range 3 {
			m.Add(pushBytes)
			time.Sleep(pushGap)
			synctest.Wait()
			assert.Equal(t, int32(i+2), pushes.Load(), "push %d", i+1)
		}
	})
}

func TestHandedOverAckMatchesEndAsInstant(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour).UTC()
		require.NoError(t, newEstimator(t, NewMeter(), srv.read).Ack(LevelHalf, end.Format("2006-01-02T15:04:05+00:00")))

		srv.setCapped(allotment*85/100, end.In(time.FixedZone("", 3600)))
		e, _ := start(t, srv)
		assert.Equal(t, LevelHigh, pending(e), "the handed-over level doesn't hide later ones")
	})
}

func TestRefreshWithdrawsPendingWarning(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment*6/10, time.Now().Add(24*time.Hour))
		e, _ := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))
		disconnect(e)

		e.Refresh()
		assert.Zero(t, pending(e), "withdrawn before the next reading")

		connect(e)
		assert.Equal(t, LevelHalf, pending(e), "a capped reading raises it again")
	})
}

func TestRefreshSkipsBackoff(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.fail()
		e, _ := start(t, srv)
		require.Equal(t, 1, srv.count())

		srv.setUncapped()
		e.Refresh()
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "an account change reads without waiting out the backoff")
		_, ok := e.Info()
		assert.True(t, ok)
	})
}

func TestRestartRaisesWarningsFromReadingOnly(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment*6/10, time.Now().Add(24*time.Hour))
		e, _ := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))
		e.Close()

		assert.Zero(t, pending(newEstimator(t, NewMeter(), srv.read)), "nothing pending before a reading")
		srv.setUncapped()
		e2, _ := start(t, srv)
		assert.Zero(t, pending(e2), "an uncapped reading raises nothing")
	})
}

func TestRaisingLeavesSavedAcksAlone(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment*6/10, end)
		e, m := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		// Another backend, as on mobile, saves an acknowledgement this one
		// hasn't loaded.
		saved := warningRecord{AllotmentEnd: endKey(end.Format(time.RFC3339)), Acked: LevelHigh}
		require.NoError(t, settings.Set(settings.DataCapWarningsKey, saved))
		traffic(m, allotment/4, time.Minute)
		require.Equal(t, LevelHigh, pending(e))
		assert.Equal(t, saved, loadWarningRecord(), "raising a warning saves nothing")
	})
}

func TestIdleReadingRecordsSpent(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment, time.Now().Add(24*time.Hour))
		e := newEstimator(t, NewMeter(), srv.read)

		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.True(t, info.Exhausted)
		time.Sleep(requestedGap)
		_, err = e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, srv.count(), "a spent reading taken without a run stops requests")

		connect(e)
		assert.Equal(t, 1, srv.count(), "including the connect reading")
	})
}

func TestReadAfterRefreshReads(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(100, time.Now().Add(24*time.Hour))
		e := newEstimator(t, NewMeter(), srv.read)
		_, err := e.Read(context.Background())
		require.NoError(t, err)

		srv.setUncapped()
		e.Refresh()
		info, err := e.Read(context.Background())
		require.NoError(t, err, "a refresh doesn't wait out requestedGap")
		assert.False(t, info.Enabled)
		assert.Equal(t, 2, srv.count())
	})
}

func TestConnectDuringReadSharesIt(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(100, time.Now().Add(24*time.Hour))
		release := make(chan struct{})
		read := func(ctx context.Context) (*Info, error) {
			<-release
			return srv.read(ctx)
		}
		e := newEstimator(t, NewMeter(), read)
		go func() { _, _ = e.Read(context.Background()) }()
		synctest.Wait()

		connect(e)
		close(release)
		synctest.Wait()
		assert.Equal(t, 1, srv.count(), "the reading in flight serves the connect")
		info, ok := e.Info()
		require.True(t, ok)
		assert.Equal(t, "100", info.Usage.BytesUsed)
	})
}

func TestReconnectTakesReading(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		e, _ := start(t, srv)
		e.SetConnected(false)
		e.SetConnected(true)
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "a reconnect the loop didn't see as a disconnect")
		e.SetConnected(true)
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "connected again without a disconnect")
	})
}

func TestRefreshCancelsReadingInFlight(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		var calls atomic.Int32
		read := func(ctx context.Context) (*Info, error) {
			if calls.Add(1) == 2 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return srv.read(ctx)
		}
		e := newEstimator(t, NewMeter(), read)
		connect(e)
		disconnect(e)
		connect(e)
		require.Equal(t, int32(2), calls.Load(), "the reconnect reading hangs")

		e.Refresh()
		synctest.Wait()
		assert.Equal(t, int32(3), calls.Load(), "a refresh doesn't wait out readTimeout")
		_, ok := e.Info()
		assert.True(t, ok)
	})
}

func TestAllotmentEndsWhileDisconnected(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(allotment, end)
		e, _ := start(t, srv)
		disconnect(e)

		time.Sleep(time.Until(end))
		synctest.Wait()
		srv.fail()
		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "0", info.Usage.BytesUsed, "the spent allotment ended without a connection")
		assert.False(t, info.Exhausted)
	})
}

func TestConnectReadsDespiteDisconnectedFailures(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.fail()
		e := newEstimator(t, NewMeter(), srv.read)
		for range 3 {
			_, err := e.Read(context.Background())
			require.Error(t, err)
			time.Sleep(requestedGap)
		}

		srv.setCapped(0, time.Now().Add(24*time.Hour))
		connect(e)
		assert.Equal(t, 4, srv.count(), "a connect reads despite the backoff")
		_, ok := e.Info()
		assert.True(t, ok)
	})
}

func TestInfoCarriesPendingWarningUntilAcked(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment*85/100, end)
		e, _ := start(t, srv)
		info, _ := e.Info()
		assert.Equal(t, LevelHigh, info.PendingWarning)

		require.NoError(t, e.Ack(LevelHigh, end.Format(time.RFC3339)))
		info, _ = e.Info()
		assert.Zero(t, info.PendingWarning)
	})
}

func TestInfoDropsPendingWarningAtAllotmentEnd(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment*85/100, time.Now().Add(time.Hour))
		e, _ := start(t, srv)
		info, _ := e.Info()
		require.Equal(t, LevelHigh, info.PendingWarning)

		time.Sleep(time.Hour)
		synctest.Wait()
		info, _ = e.Info()
		assert.Zero(t, info.PendingWarning)
	})
}

func TestReadingForAnotherAllotmentRetiresWarning(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(allotment*85/100, end)
		e, _ := start(t, srv)
		require.Equal(t, LevelHigh, pending(e))

		// The server has rolled over before the device clock reaches end.
		time.Sleep(requestedGap)
		srv.setCapped(0, end.Add(24*time.Hour))
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Zero(t, pending(e))
		info, _ := e.Info()
		assert.Zero(t, info.PendingWarning, "no warning paired with the new allotment")
	})
}

func TestRaisedWarningIsPublished(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		var pushes atomic.Int32
		sub := events.Subscribe(func(InfoEvent) { pushes.Add(1) })
		defer sub.Unsubscribe()
		srv := &fakeServer{}
		srv.setCapped(allotment*45/100, time.Now().Add(24*time.Hour))
		e, m := start(t, srv)
		before := pushes.Load()

		// Well below pushBytes, so only the warning publishes it.
		m.Add(allotment * 6 / 100)
		synctest.Wait()
		require.Equal(t, LevelHalf, pending(e))
		assert.Equal(t, before+1, pushes.Load())
	})
}

func TestReadingIgnoresBytesBeforeAllotmentStart(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		m := NewMeter()
		// The previous allotment's traffic, within lowLag of the reading.
		m.Add(allotment * 9 / 10)
		time.Sleep(20 * time.Second)
		srv := &fakeServer{}
		// The new allotment started 10s ago, and the server has counted nothing in it.
		srv.setCapped(0, time.Now().Add(-10*time.Second).Add(24*time.Hour))

		e := newEstimator(t, m, srv.read)
		connect(e)

		assert.Zero(t, pending(e), "bytes from before the allotment started don't count toward it")
		info, _ := e.Info()
		assert.Equal(t, "0", info.Usage.BytesUsed)
	})
}

// saveFromOtherProcess persists rec to the settings file in dir, as the
// backend in the other process does.
func saveFromOtherProcess(t *testing.T, dir string, rec warningRecord) {
	data, err := json.Marshal(map[string]any{string(settings.DataCapWarningsKey): rec})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.json"), data, 0o600))
}

func TestAckMergesWithAnotherBackendsRecord(t *testing.T) {
	t.Run("a lower level keeps the saved higher one", func(t *testing.T) {
		dir := initSettings(t)
		synctest.Test(t, func(t *testing.T) {
			srv := &fakeServer{}
			end := time.Now().Add(24 * time.Hour)
			srv.setCapped(allotment*60/100, end)
			e, _ := start(t, srv)
			require.Equal(t, LevelHalf, pending(e))
			saveFromOtherProcess(t, dir, warningRecord{AllotmentEnd: endKey(end.Format(time.RFC3339)), Acked: LevelHigh})

			require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
			assert.Equal(t, LevelHigh, loadWarningRecord().Acked)
			assert.Zero(t, pending(e))
		})
	})

	t.Run("an earlier allotment keeps the saved later one", func(t *testing.T) {
		dir := initSettings(t)
		synctest.Test(t, func(t *testing.T) {
			srv := &fakeServer{}
			end := time.Now().Add(24 * time.Hour)
			srv.setCapped(allotment*60/100, end)
			e, _ := start(t, srv)
			later := warningRecord{AllotmentEnd: endKey(end.Add(24 * time.Hour).Format(time.RFC3339)), Acked: LevelHalf}
			saveFromOtherProcess(t, dir, later)

			require.NoError(t, e.Ack(LevelHigh, end.Format(time.RFC3339)))
			assert.Equal(t, later, loadWarningRecord())
		})
	})
}

func TestAckPublishesClearedWarning(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		var pushes atomic.Int32
		sub := events.Subscribe(func(InfoEvent) { pushes.Add(1) })
		defer sub.Unsubscribe()
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment*60/100, end)
		e, _ := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))
		before := pushes.Load()

		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		synctest.Wait()
		assert.Equal(t, before+1, pushes.Load(), "subscribers learn the warning was withdrawn")

		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		synctest.Wait()
		assert.Equal(t, before+1, pushes.Load(), "an ack that changes nothing publishes nothing")
	})
}

func TestReadingWhileDisconnectedRaisesWarnings(t *testing.T) {
	initSettings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment*85/100, time.Now().Add(24*time.Hour))
		e := newEstimator(t, NewMeter(), srv.read)

		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, LevelHigh, info.PendingWarning, "the reading alone crosses 80%")
	})
}
