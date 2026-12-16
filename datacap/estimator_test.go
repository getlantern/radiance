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
	// follow, if set, adds its result to the usage the server reports.
	follow func() int64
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
		if f.follow != nil {
			used, _ := strconv.ParseInt(u.BytesUsed, 10, 64)
			u.BytesUsed = strconv.FormatInt(used+f.follow(), 10)
		}
		info.Usage = &u
	}
	return &info, nil
}

func (f *fakeServer) setCapped(used int64, end time.Time) {
	f.setCappedOf(used, allotment, end)
}

func (f *fakeServer) setCappedOf(used, allotted int64, end time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = nil
	f.info = Info{Enabled: true, Usage: &Usage{
		BytesAllotted:      strconv.FormatInt(allotted, 10),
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

// testWarnings is the warnings file of the estimators the current test makes.
var testWarnings warningFile

// initWarnings gives the current test's estimators a warnings file in a new
// directory, which it returns.
func initWarnings(t *testing.T) string {
	dir := t.TempDir()
	testWarnings = warningFile(filepath.Join(dir, "datacap-warnings.json"))
	return dir
}

// shareWarnings has the test run as on a build where another backend can
// acknowledge warnings.
func shareWarnings(t *testing.T) {
	was := sharedWarnings
	sharedWarnings = true
	t.Cleanup(func() { sharedWarnings = was })
}

func savedRecord(t *testing.T) warningRecord {
	t.Helper()
	rec, err := testWarnings.load()
	require.NoError(t, err)
	return rec
}

// newEstimator returns an estimator that is closed when the test ends.
func newEstimator(t *testing.T, read ReadFunc) *Estimator {
	e := New(read, string(testWarnings))
	t.Cleanup(e.Close)
	return e
}

// start connects an estimator against srv inside the current bubble and
// waits for its connect reading.
func start(t *testing.T, srv *fakeServer) *Estimator {
	e := newEstimator(t, srv.read)
	connect(e)
	return e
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

// add counts n bytes and waits for any reading it starts.
func add(e *Estimator, n int64) {
	e.Add(n)
	synctest.Wait()
}

func pending(e *Estimator) int {
	info, ok := e.Info()
	if !ok {
		return 0
	}
	return info.PendingWarning
}

func used(t *testing.T, e *Estimator) string {
	t.Helper()
	info, ok := e.Info()
	require.True(t, ok)
	return info.Usage.BytesUsed
}

func countEvents(t *testing.T) *atomic.Int32 {
	var n atomic.Int32
	sub := events.Subscribe(func(InfoEvent) { n.Add(1) })
	t.Cleanup(sub.Unsubscribe)
	return &n
}

func TestIdleDeviceMakesNoRequests(t *testing.T) {
	initWarnings(t)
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

func TestLocalBytesRaiseNoWarning(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(0, end)
		e := start(t, srv)

		add(e, 60*pct)
		assert.Zero(t, pending(e), "the estimate alone raises nothing")
		assert.Equal(t, strconv.Itoa(60*pct), used(t, e), "but it is shown")
		assert.Equal(t, 1, srv.count(), "within a minute of the connect reading")

		srv.setCapped(61*pct, end)
		time.Sleep(minGap)
		add(e, pct)
		assert.Equal(t, 2, srv.count(), "the next percent after the minute")
		assert.Equal(t, LevelHalf, pending(e), "the server's figures raise it")
	})
}

func TestReadingAboveLevelWarnsAtOnce(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(85*pct, time.Now().Add(24*time.Hour))
		e := start(t, srv)
		assert.Equal(t, LevelHigh, pending(e), "only the highest level crossed")
	})
}

func TestStepReadings(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(48*time.Hour))
		e := newEstimator(t, srv.read)
		srv.follow = e.total.Load
		connect(e)

		warned := map[int]int{}
		for i := 1; i <= 100; i++ {
			time.Sleep(minGap)
			add(e, pct)
			if w := pending(e); w != 0 && warned[w] == 0 {
				warned[w] = i
			}
		}
		assert.Equal(t, 1+lastStep, srv.count(), "a reading at each 5% to 90%, then each 2%")
		assert.Equal(t, map[int]int{LevelHalf: 50, LevelHigh: 80, LevelFull: 100}, warned)

		time.Sleep(minGap)
		add(e, 10*pct)
		assert.Equal(t, 1+lastStep, srv.count(), "none once the server shows the allotment spent")
	})
}

func TestStepsCrossedTogetherTakeOneReading(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(48*time.Hour))
		e := newEstimator(t, srv.read)
		srv.follow = e.total.Load
		connect(e)

		time.Sleep(minGap)
		add(e, 30*pct)
		assert.Equal(t, 2, srv.count())
		time.Sleep(minGap)
		add(e, 4*pct)
		assert.Equal(t, 2, srv.count(), "the steps up to 30% were all taken")
		add(e, pct)
		assert.Equal(t, 3, srv.count(), "35%")
	})
}

func TestStepWaitsForTrafficAfterMinGap(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(48*time.Hour))
		e := start(t, srv)

		add(e, 5*pct)
		assert.Equal(t, 1, srv.count(), "within a minute of the last reading")
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, 1, srv.count(), "no traffic since")
		add(e, pct)
		assert.Equal(t, 2, srv.count())
	})
}

func TestLowReadingRetakesLevelOnce(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		// The server lags, counting none of the traffic below.
		srv.setCapped(48*pct, time.Now().Add(48*time.Hour))
		e := start(t, srv)

		time.Sleep(minGap)
		add(e, 2*pct)
		require.Equal(t, 2, srv.count(), "the 50% step")
		assert.Zero(t, pending(e))

		// The reading put the estimate back at 48%.
		add(e, pct/2)
		assert.Equal(t, 2, srv.count(), "within a minute of the last reading")
		time.Sleep(minGap)
		add(e, pct/2)
		assert.Equal(t, 3, srv.count(), "50% is read again at the next percent, short of 50%")

		time.Sleep(minGap)
		add(e, 3*pct)
		assert.Equal(t, 3, srv.count(), "but only once")
		add(e, 5*pct)
		assert.Equal(t, 4, srv.count(), "the 55% step")
	})
}

func TestAnyReadingCountsAsTheRetake(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(48 * time.Hour)
		srv.setCapped(48*pct, end)
		e := start(t, srv)

		time.Sleep(minGap)
		add(e, 2*pct)
		require.Equal(t, 2, srv.count(), "the 50% step comes back at 48%")

		srv.setCapped(50*pct, end)
		time.Sleep(minGap)
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		require.Equal(t, 3, srv.count(), "the app's reading confirms 50%")

		time.Sleep(minGap)
		add(e, pct)
		assert.Equal(t, 3, srv.count(), "no retake after it")
	})
}

func TestFailedFinalStepIsRetakenOnce(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(48 * time.Hour)
		srv.setCapped(96*pct, end)
		e := start(t, srv)

		srv.fail()
		time.Sleep(minGap)
		add(e, 4*pct)
		require.Equal(t, 2, srv.count(), "the 100% step fails")

		srv.setCapped(allotment, end)
		time.Sleep(minGap)
		add(e, pct)
		assert.Equal(t, 3, srv.count(), "100% is read again")
		info, _ := e.Info()
		assert.Equal(t, LevelFull, info.PendingWarning)
		assert.True(t, info.Exhausted)
	})
}

func TestFailedStepIsNotRetried(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(48*time.Hour))
		e := start(t, srv)

		srv.fail()
		time.Sleep(minGap)
		add(e, 5*pct)
		require.Equal(t, 2, srv.count())
		time.Sleep(minGap)
		add(e, 4*pct)
		assert.Equal(t, 2, srv.count(), "the failed 5% step isn't retried")
		add(e, pct)
		assert.Equal(t, 3, srv.count(), "the 10% step")
		assert.Equal(t, strconv.Itoa(10*pct), used(t, e), "the estimate builds on the last reading")
	})
}

func TestFailedConnectReadingWaitsForReadOrConnect(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.fail()
		e := start(t, srv)
		_, ok := e.Info()
		require.False(t, ok)

		time.Sleep(minGap)
		add(e, allotment)
		assert.Equal(t, 1, srv.count(), "traffic takes no reading without an allotment")

		_, err := e.Read(context.Background())
		require.Error(t, err)
		assert.Equal(t, 2, srv.count())

		disconnect(e)
		time.Sleep(minGap)
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		connect(e)
		assert.Equal(t, 3, srv.count())
		_, ok = e.Info()
		assert.True(t, ok)
	})
}

func TestUncappedReadsOnlyAtConnect(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setUncapped()
		e := start(t, srv)
		info, ok := e.Info()
		require.True(t, ok)
		assert.False(t, info.Enabled)

		for range 3 {
			time.Sleep(time.Hour)
			add(e, allotment)
		}
		assert.Equal(t, 1, srv.count())

		disconnect(e)
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		connect(e)
		assert.Equal(t, 2, srv.count())
		info, _ = e.Info()
		assert.True(t, info.Enabled, "a cap that appeared is picked up at the connect")
	})
}

func TestReconnectWithinMinGapTakesNoReading(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		e := start(t, srv)
		disconnect(e)
		connect(e)
		assert.Equal(t, 1, srv.count())

		disconnect(e)
		time.Sleep(minGap)
		connect(e)
		assert.Equal(t, 2, srv.count())
	})
}

func TestDisconnectedTrafficTakesNoReading(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		e := start(t, srv)
		disconnect(e)
		time.Sleep(minGap)
		add(e, 50*pct)
		assert.Equal(t, 1, srv.count())
	})
}

func TestReadOnRequest(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(100, time.Now().Add(24*time.Hour))
		e := start(t, srv)

		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "100", info.Usage.BytesUsed)
		assert.Equal(t, 1, srv.count(), "the connect reading is recent enough")

		time.Sleep(minGap)
		srv.setCapped(200, time.Now().Add(24*time.Hour))
		info, err = e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "200", info.Usage.BytesUsed)
		assert.Equal(t, 2, srv.count())

		disconnect(e)
		time.Sleep(minGap)
		srv.setCapped(300, time.Now().Add(24*time.Hour))
		info, err = e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "300", info.Usage.BytesUsed)
		assert.Equal(t, 3, srv.count(), "while disconnected too")
	})
}

func TestEstimateCountsFromAppliedReading(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(100, time.Now().Add(24*time.Hour))
		var e *Estimator
		read := func(ctx context.Context) (*Info, error) {
			// Traffic during the request, which the server already counts.
			e.Add(100)
			return srv.read(ctx)
		}
		e = newEstimator(t, read)
		connect(e)
		assert.Equal(t, "100", used(t, e))
	})
}

func TestUnusableReadingIsRejected(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.set(Info{Enabled: true, Usage: &Usage{BytesAllotted: "lots", BytesUsed: "0"}})
		e := newEstimator(t, srv.read)
		_, err := e.Read(context.Background())
		assert.Error(t, err)
		_, ok := e.Info()
		assert.False(t, ok)
	})
}

func TestUncappedInfoCarriesNoLocalFields(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.set(Info{Enabled: false, Exhausted: true, PendingWarning: LevelFull})
		e := start(t, srv)
		info, ok := e.Info()
		require.True(t, ok)
		assert.False(t, info.Exhausted)
		assert.Zero(t, info.PendingWarning)
	})
}

func TestCancelledReadStartsNoReading(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		read := func(ctx context.Context) (*Info, error) {
			calls.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		e := newEstimator(t, read)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := e.Read(ctx)
		assert.ErrorIs(t, err, context.Canceled)
		synctest.Wait()
		assert.Zero(t, calls.Load(), "a cancelled Read starts nothing")

		ctx, cancel = context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			_, err := e.Read(ctx)
			errc <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-errc, context.Canceled)
		e.Refresh()
		synctest.Wait()
		assert.Equal(t, int32(1), calls.Load(), "no replacement reading for a caller that gave up")
	})
}

func TestLastCancelledReadCancelsReading(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan struct{})
		read := func(ctx context.Context) (*Info, error) {
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		}
		e := newEstimator(t, read)

		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			_, err := e.Read(ctx)
			errc <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-errc, context.Canceled)
		synctest.Wait()
		select {
		case <-cancelled:
		default:
			t.Fatal("the reading kept running with no one waiting for it")
		}
	})
}

func TestDisconnectCancelsReading(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan struct{})
		read := func(ctx context.Context) (*Info, error) {
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		}
		e := newEstimator(t, read)
		connect(e)
		disconnect(e)
		select {
		case <-cancelled:
		default:
			t.Fatal("the connect reading kept running after the VPN disconnected")
		}
	})
}

func TestQuickRestartKeepsConnectReading(t *testing.T) {
	for _, settle := range []bool{true, false} {
		name := "after the dropped reading returns"
		if !settle {
			name = "before the dropped reading returns"
		}
		t.Run(name, func(t *testing.T) {
			initWarnings(t)
			synctest.Test(t, func(t *testing.T) {
				srv := &fakeServer{}
				srv.setCapped(10*pct, time.Now().Add(48*time.Hour))
				var calls atomic.Int32
				read := func(ctx context.Context) (*Info, error) {
					if calls.Add(1) == 1 {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return srv.read(ctx)
				}
				e := newEstimator(t, read)
				connect(e)
				e.SetConnected(false)
				if settle {
					synctest.Wait()
				}
				connect(e)
				assert.Equal(t, int32(2), calls.Load(), "the restarted tunnel takes its own reading")
				_, ok := e.Info()
				assert.True(t, ok)
			})
		})
	}
}

func TestStaleReadingShowsNewAllotment(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment, time.Now().Add(-time.Minute))
		e := newEstimator(t, srv.read)
		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "0", info.Usage.BytesUsed)
		assert.False(t, info.Exhausted)
		assert.Zero(t, info.PendingWarning)
	})
}

func TestAllotmentEndsLocally(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(95*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHigh, pending(e))

		time.Sleep(time.Hour)
		synctest.Wait()
		info, _ := e.Info()
		assert.Equal(t, "0", info.Usage.BytesUsed, "usage restarts at the end time")
		assert.Empty(t, info.Usage.AllotmentEndTime)
		assert.Zero(t, info.PendingWarning, "the old allotment's warning has expired")
		assert.Equal(t, 1, srv.count(), "no request at the end time")

		next := end.Add(24 * time.Hour)
		srv.setCapped(5*pct, next)
		add(e, 5*pct)
		assert.Equal(t, 2, srv.count(), "the new allotment's first step")
		info, _ = e.Info()
		assert.Equal(t, next.Format(time.RFC3339), info.Usage.AllotmentEndTime)
	})
}

func TestSpentAllotmentMakesNoRequests(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(2 * time.Hour)
		srv.setCapped(allotment, end)
		e := start(t, srv)
		pushes := countEvents(t)

		for range 30 {
			time.Sleep(time.Minute)
			add(e, 2*pct)
		}
		assert.Zero(t, pushes.Load(), "no progress while spent")
		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.True(t, info.Exhausted)
		assert.Equal(t, 1, srv.count(), "no reading after the allotment is spent")

		disconnect(e)
		time.Sleep(minGap)
		connect(e)
		assert.Equal(t, 1, srv.count(), "no connect reading while spent")

		time.Sleep(time.Until(end))
		srv.setCapped(5*pct, end.Add(24*time.Hour))
		add(e, pct)
		assert.Equal(t, 1, srv.count(), "the end is noticed")
		add(e, 5*pct)
		assert.Equal(t, 2, srv.count(), "the new allotment's first step")
	})
}

func TestSpentReadingExpiresWithoutConnection(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(allotment, end)
		e := start(t, srv)
		disconnect(e)

		time.Sleep(time.Hour)
		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 2, srv.count(), "a spent reading doesn't outlive its allotment")
		assert.False(t, info.Exhausted)
	})
}

func TestIdleReadingRecordsSpent(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment, time.Now().Add(24*time.Hour))
		e := newEstimator(t, srv.read)

		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.True(t, info.Exhausted)
		time.Sleep(minGap)
		_, err = e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, srv.count(), "a spent reading stops requests")

		connect(e)
		assert.Equal(t, 1, srv.count(), "including the connect reading")
	})
}

func TestProgressPublishedOncePerMinute(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		pushes := countEvents(t)
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		e := start(t, srv)
		synctest.Wait()
		require.Equal(t, int32(1), pushes.Load(), "the connect reading")

		add(e, pct)
		synctest.Wait()
		assert.Equal(t, int32(1), pushes.Load(), "within a minute of the last publication")
		time.Sleep(publishGap)
		add(e, pct)
		synctest.Wait()
		assert.Equal(t, int32(2), pushes.Load())
		add(e, pct)
		synctest.Wait()
		assert.Equal(t, int32(2), pushes.Load())
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, int32(2), pushes.Load(), "nothing after traffic stops")
		add(e, pct/2)
		synctest.Wait()
		assert.Equal(t, int32(2), pushes.Load(), "nothing before the next percent")
		add(e, pct/2)
		synctest.Wait()
		assert.Equal(t, int32(3), pushes.Load())
		assert.Equal(t, 1, srv.count(), "below the first step")
	})
}

func TestUncappedEstimateNotPushedForTraffic(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		pushes := countEvents(t)
		srv := &fakeServer{}
		srv.setUncapped()
		e := start(t, srv)
		synctest.Wait()
		require.Equal(t, int32(1), pushes.Load(), "the connect reading")

		time.Sleep(time.Hour)
		add(e, allotment)
		synctest.Wait()
		assert.Equal(t, int32(1), pushes.Load(), "the server's figures don't change with traffic")
	})
}

func TestNoWarningWithoutAllotmentEnd(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setUnmetered()
		e := start(t, srv)

		srv.set(Info{Enabled: true, Usage: &Usage{BytesAllotted: strconv.Itoa(allotment), BytesUsed: strconv.Itoa(60 * pct)}})
		time.Sleep(minGap)
		add(e, 60*pct)
		require.Equal(t, 2, srv.count())
		assert.Zero(t, pending(e), "no warning that can't be acknowledged")

		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(66*pct, end)
		time.Sleep(minGap)
		add(e, 5*pct)
		require.Equal(t, 3, srv.count(), "the steps carry on")
		assert.Equal(t, LevelHalf, pending(e))
	})
}

func TestUnknownEndKeepsSteps(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setUnmetered()
		e := start(t, srv)

		time.Sleep(minGap)
		add(e, 30*pct)
		require.Equal(t, 2, srv.count(), "the server still reports nothing used")

		// The server's first record has the end, and less usage than was
		// counted here.
		srv.setCapped(10*pct, time.Now().Add(24*time.Hour))
		time.Sleep(minGap)
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		require.Equal(t, 3, srv.count())

		time.Sleep(minGap)
		add(e, 20*pct)
		assert.Equal(t, 3, srv.count(), "learning the end doesn't make the steps up to 30% available again")
		add(e, 5*pct)
		assert.Equal(t, 4, srv.count(), "35%")
	})
}

func TestInfoPublishesAllotmentEnd(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(allotment, end)
		e := start(t, srv)
		disconnect(e)
		pushes := countEvents(t)

		time.Sleep(time.Until(end))
		info, ok := e.Info()
		require.True(t, ok)
		require.False(t, info.Exhausted)
		synctest.Wait()
		assert.Equal(t, int32(1), pushes.Load(), "subscribers learn the allotment ended")
	})
}

func TestEarlyServerRolloverRestartsSteps(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(0, end)
		e := start(t, srv)

		time.Sleep(minGap)
		add(e, 30*pct)
		require.Equal(t, 2, srv.count())

		// The next allotment, starting at end, before the device clock
		// reaches end.
		srv.setCapped(0, end.Add(24*time.Hour))
		time.Sleep(minGap)
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		require.Equal(t, 3, srv.count())

		time.Sleep(minGap)
		add(e, 30*pct)
		assert.Equal(t, 4, srv.count(), "the new allotment's steps start over")
	})
}

func TestCapChangeRestartsSteps(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(48 * time.Hour)
		srv.setCapped(85*pct, end)
		e := start(t, srv)

		time.Sleep(minGap)
		add(e, 5*pct)
		require.Equal(t, 2, srv.count(), "the 90% step")

		// The cap doubles: the estimate is 45% of the new allotment.
		srv.setCappedOf(90*pct, 2*allotment, end)
		time.Sleep(minGap)
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		require.Equal(t, 3, srv.count())

		time.Sleep(minGap)
		add(e, 2*pct)
		assert.Equal(t, 3, srv.count(), "the old allotment's 50% and 80% steps don't carry over")
		add(e, 8*pct)
		assert.Equal(t, 4, srv.count(), "the new allotment's 50% step")
	})
}

func TestLateReadingOfEndedAllotmentKeepsUsage(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(10*pct, end)
		e := start(t, srv)

		time.Sleep(time.Hour)
		_, ok := e.Info()
		require.True(t, ok)
		// The server hasn't rolled over yet.
		srv.setCapped(20*pct, end)
		add(e, 5*pct)
		require.Equal(t, 2, srv.count(), "the 5% step after the rollover")
		info, _ := e.Info()
		assert.Equal(t, strconv.Itoa(5*pct), info.Usage.BytesUsed, "traffic since the rollover is kept")

		time.Sleep(minGap)
		add(e, 4*pct)
		assert.Equal(t, 2, srv.count(), "the 5% step isn't read again")
	})
}

func TestCapChangeAfterRolloverRestartsSteps(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(10*pct, end)
		e := start(t, srv)

		time.Sleep(time.Hour)
		_, ok := e.Info()
		require.True(t, ok)
		// The next allotment's cap doubles.
		srv.setCappedOf(5*pct, 2*allotment, end.Add(24*time.Hour))
		add(e, 5*pct)
		require.Equal(t, 2, srv.count(), "the old cap's 5% step after the rollover")

		time.Sleep(minGap)
		add(e, 5*pct)
		assert.Equal(t, 3, srv.count(), "the new cap's 5% step")
	})
}

func TestSameCapAfterRolloverKeepsSteps(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(10*pct, end)
		e := start(t, srv)

		time.Sleep(time.Hour)
		_, ok := e.Info()
		require.True(t, ok)
		// The server's count of the next allotment lags the local one; a reset
		// would take the 5% step again.
		srv.setCapped(2*pct, end.Add(24*time.Hour))
		add(e, 5*pct)
		require.Equal(t, 2, srv.count(), "the 5% step after the rollover")

		time.Sleep(minGap)
		add(e, 3*pct)
		assert.Equal(t, 2, srv.count(), "the 5% step isn't read again")
	})
}

func TestUncappedPeriodRestartsSteps(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(85*pct, time.Now().Add(48*time.Hour))
		e := start(t, srv)

		time.Sleep(minGap)
		add(e, 5*pct)
		require.Equal(t, 2, srv.count(), "the 90% step")

		srv.setUncapped()
		time.Sleep(minGap)
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		srv.setCapped(45*pct, time.Now().Add(48*time.Hour))
		time.Sleep(minGap)
		_, err = e.Read(context.Background())
		require.NoError(t, err)
		require.Equal(t, 4, srv.count())

		time.Sleep(minGap)
		add(e, pct)
		assert.Equal(t, 4, srv.count(), "the old allotment's steps don't carry over")
		add(e, 4*pct)
		assert.Equal(t, 5, srv.count(), "the new allotment's 50% step")
	})
}

func TestConcurrentTraffic(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		e := newEstimator(t, srv.read)
		srv.follow = e.total.Load
		connect(e)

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
		assert.Equal(t, 2, srv.count(), "the connect and the refresh; no step within a minute of either")
		assert.Greater(t, e.next.Load(), e.total.Load(), "armed past the traffic counted")
	})
}

func TestCapIncreaseWithdrawsWarning(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(85*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHigh, pending(e))
		pushes := countEvents(t)

		srv.setCappedOf(85*pct, 2*allotment, end)
		time.Sleep(minGap)
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Zero(t, pending(e), "42.5% of the larger cap supports no warning")
		synctest.Wait()
		assert.Equal(t, int32(1), pushes.Load())
	})
}

func TestUncappedReadingRetiresWarning(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(60*pct, time.Now().Add(24*time.Hour))
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		time.Sleep(minGap)
		srv.setUncapped()
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Zero(t, pending(e))
	})
}

func TestReadingForAnotherAllotmentRetiresWarning(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(85*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHigh, pending(e))

		// The server has rolled over before the device clock reaches end.
		time.Sleep(minGap)
		srv.setCapped(0, end.Add(24*time.Hour))
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Zero(t, pending(e), "no warning paired with the new allotment")
	})
}

func TestInfoDropsPendingWarningAtAllotmentEnd(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(85*pct, time.Now().Add(time.Hour))
		e := start(t, srv)
		require.Equal(t, LevelHigh, pending(e))

		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Zero(t, pending(e))
	})
}

func TestAllotmentEndsWhileDisconnected(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(allotment, end)
		e := start(t, srv)
		disconnect(e)

		time.Sleep(time.Until(end))
		srv.fail()
		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "0", info.Usage.BytesUsed, "the spent allotment ended without a connection")
		assert.False(t, info.Exhausted)
	})
}

func TestReadingWhileDisconnectedRaisesWarnings(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(85*pct, time.Now().Add(24*time.Hour))
		e := newEstimator(t, srv.read)

		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Equal(t, LevelHigh, info.PendingWarning)
	})
}

func TestRestartRaisesWarningsFromReadingOnly(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(60*pct, time.Now().Add(24*time.Hour))
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))
		e.Close()

		assert.Zero(t, pending(newEstimator(t, srv.read)), "nothing pending before a reading")
		srv.setUncapped()
		assert.Zero(t, pending(start(t, srv)), "an uncapped reading raises nothing")
	})
}

func TestReadAfterClose(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		e := start(t, srv)
		e.Close()
		_, err := e.Read(context.Background())
		assert.ErrorIs(t, err, errClosed)
	})
}

func TestCloseAnswersWaitingRead(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		read := func(ctx context.Context) (*Info, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		e := newEstimator(t, read)
		errc := make(chan error, 1)
		go func() {
			_, err := e.Read(context.Background())
			errc <- err
		}()
		synctest.Wait()
		e.Close()
		assert.ErrorIs(t, <-errc, errClosed)
	})
}

func TestConnectDuringReadSharesIt(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(100, time.Now().Add(24*time.Hour))
		release := make(chan struct{})
		read := func(ctx context.Context) (*Info, error) {
			<-release
			return srv.read(ctx)
		}
		e := newEstimator(t, read)
		go func() { _, _ = e.Read(context.Background()) }()
		synctest.Wait()

		connect(e)
		close(release)
		synctest.Wait()
		assert.Equal(t, 1, srv.count(), "the reading in flight serves the connect")
		assert.Equal(t, "100", used(t, e))
	})
}

func TestRefreshReadsAtOnce(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(allotment, time.Now().Add(24*time.Hour))
		e := start(t, srv)

		srv.setUncapped()
		e.Refresh()
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "despite the spent reading and the minute")
		info, _ := e.Info()
		assert.False(t, info.Enabled)

		disconnect(e)
		srv.setCapped(10, time.Now().Add(24*time.Hour))
		e.Refresh()
		synctest.Wait()
		assert.Equal(t, 2, srv.count(), "while disconnected, not until asked")
		connect(e)
		assert.Equal(t, 3, srv.count())
		assert.Equal(t, "10", used(t, e))
	})
}

func TestRefreshRestartsSteps(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(48*time.Hour))
		e := start(t, srv)

		time.Sleep(minGap)
		add(e, 10*pct)
		require.Equal(t, 2, srv.count())
		time.Sleep(minGap)
		add(e, 10*pct)
		require.Equal(t, 2, srv.count(), "the server counted nothing; 10% was taken")

		e.Refresh()
		synctest.Wait()
		require.Equal(t, 3, srv.count())
		time.Sleep(minGap)
		add(e, 10*pct)
		assert.Equal(t, 4, srv.count(), "a new account's steps start over")
	})
}

func TestRefreshDiscardsReadingInFlight(t *testing.T) {
	initWarnings(t)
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
		e = newEstimator(t, read)
		connect(e)

		e.Refresh()
		synctest.Wait()
		assert.Equal(t, 3, srv.count(), "the reading taken across a refresh is replaced")
		info, _ := e.Info()
		assert.False(t, info.Enabled)
	})
}

func TestRefreshCancelsReadingInFlight(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(0, time.Now().Add(24*time.Hour))
		var calls atomic.Int32
		read := func(ctx context.Context) (*Info, error) {
			if calls.Add(1) == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return srv.read(ctx)
		}
		e := newEstimator(t, read)
		e.SetConnected(true)
		synctest.Wait()
		require.Equal(t, int32(1), calls.Load(), "the connect reading hangs")

		e.Refresh()
		synctest.Wait()
		assert.Equal(t, int32(2), calls.Load(), "a refresh doesn't wait out readTimeout")
		_, ok := e.Info()
		assert.True(t, ok)
	})
}

func TestRefreshWithdrawsPendingWarning(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(60*pct, time.Now().Add(24*time.Hour))
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))
		disconnect(e)

		e.Refresh()
		assert.Zero(t, pending(e), "withdrawn before the next reading")
		connect(e)
		assert.Equal(t, LevelHalf, pending(e), "a capped reading raises it again")
	})
}

func TestRefreshWithFailedReadingKeepsNoEstimate(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(60*pct, time.Now().Add(24*time.Hour))
		e := start(t, srv)

		srv.fail()
		e.Refresh()
		synctest.Wait()
		add(e, 10*pct)
		_, ok := e.Info()
		assert.False(t, ok, "no estimate from the old account's reading")
	})
}

func TestReadAfterRefreshReads(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		srv.setCapped(100, time.Now().Add(24*time.Hour))
		e := newEstimator(t, srv.read)
		_, err := e.Read(context.Background())
		require.NoError(t, err)

		srv.setUncapped()
		e.Refresh()
		info, err := e.Read(context.Background())
		require.NoError(t, err, "a refresh doesn't wait out the minute")
		assert.False(t, info.Enabled)
		assert.Equal(t, 2, srv.count())
	})
}

func TestAckStopsRepeatAndSurvivesRestart(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		endStr := end.Format(time.RFC3339)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		assert.ErrorIs(t, e.Ack(42, endStr), ErrInvalidLevel)
		require.NoError(t, e.Ack(LevelHalf, endStr))
		assert.Zero(t, pending(e))
		e.Close()

		// A new estimator, as after a process restart, reads the record.
		e2 := start(t, srv)
		assert.Zero(t, pending(e2), "an acknowledged level isn't raised again")
		srv.setCapped(85*pct, end)
		e2.Refresh()
		synctest.Wait()
		assert.Equal(t, LevelHigh, pending(e2))

		require.NoError(t, e2.Ack(LevelHigh, end.Add(-24*time.Hour).Format(time.RFC3339)))
		assert.Equal(t, LevelHigh, pending(e2), "an ack for an earlier allotment is ignored")
	})
}

func TestAckHandsOverEarlierLevels(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(85*pct, end)
		e := newEstimator(t, srv.read)
		require.NoError(t, e.Ack(LevelHigh, end.Format(time.RFC3339)), "the app's saved level, before any reading")

		connect(e)
		assert.Zero(t, pending(e))
	})
}

func TestAckForLaterAllotmentWithdrawsWarning(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		require.NoError(t, e.Ack(LevelHalf, end.Add(24*time.Hour).Format(time.RFC3339)))
		assert.Zero(t, pending(e), "the reading's allotment is over")
	})
}

func TestAckRejectsUnusableEnd(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))

		assert.ErrorIs(t, e.Ack(LevelHalf, ""), ErrInvalidAllotmentEnd)
		assert.ErrorIs(t, e.Ack(LevelHalf, "tomorrow"), ErrInvalidAllotmentEnd)
		e.Close()
		assert.Zero(t, pending(start(t, srv)), "the record for the real allotment is intact")
	})
}

func TestAckMatchesEndAsInstant(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour).UTC()
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		require.NoError(t, e.Ack(LevelHalf, end.Format("2006-01-02T15:04:05+00:00")))
		assert.Zero(t, pending(e))
	})
}

func TestHandedOverAckMatchesEndAsInstant(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour).UTC()
		require.NoError(t, newEstimator(t, srv.read).Ack(LevelHalf, end.Format("2006-01-02T15:04:05+00:00")))

		srv.setCapped(85*pct, end.In(time.FixedZone("", 3600)))
		assert.Equal(t, LevelHigh, pending(start(t, srv)), "the handed-over level doesn't hide later ones")
	})
}

func TestAckReportsSaveFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs permissions that bind the test process")
	}
	dir := initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		assert.Error(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		assert.Equal(t, LevelHalf, pending(e), "a failed ack leaves the warning pending")

		require.NoError(t, os.Chmod(dir, 0o700))
		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		assert.Zero(t, pending(e))
		assert.Equal(t, LevelHalf, savedRecord(t).Acked)
	})
}

func TestReadingSeesAnotherBackendsAck(t *testing.T) {
	dir := initWarnings(t)
	shareWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))

		saved := warningRecord{AllotmentEnd: endKey(end.Format(time.RFC3339)), Acked: LevelHigh}
		saveFromOtherProcess(t, dir, saved)
		srv.setCapped(85*pct, end)
		time.Sleep(minGap)
		_, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Zero(t, pending(e), "acknowledged by the other backend")
		assert.Equal(t, saved, savedRecord(t), "a reading saves nothing")
	})
}

func TestInfoCarriesPendingWarningUntilAcked(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(85*pct, end)
		e := start(t, srv)
		assert.Equal(t, LevelHigh, pending(e))

		require.NoError(t, e.Ack(LevelHigh, end.Format(time.RFC3339)))
		assert.Zero(t, pending(e))
	})
}

func TestAckPublishesClearedWarning(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		pushes := countEvents(t)
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))
		synctest.Wait()
		before := pushes.Load()

		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		synctest.Wait()
		assert.Equal(t, before+1, pushes.Load(), "subscribers learn the warning was withdrawn")

		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		synctest.Wait()
		assert.Equal(t, before+1, pushes.Load(), "an ack that changes nothing publishes nothing")
	})
}

// saveFromOtherProcess saves rec to the warnings file in dir, as the backend
// in the other process does.
func saveFromOtherProcess(t *testing.T, dir string, rec warningRecord) {
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "datacap-warnings.json"), data, 0o600))
}

func TestSpentReadSeesAnotherBackendsAck(t *testing.T) {
	dir := initWarnings(t)
	shareWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(allotment, end)
		e := start(t, srv)
		require.Equal(t, LevelFull, pending(e))

		saveFromOtherProcess(t, dir, warningRecord{AllotmentEnd: endKey(end.Format(time.RFC3339)), Acked: LevelFull})
		pushes := countEvents(t)
		info, err := e.Read(context.Background())
		require.NoError(t, err)
		assert.Zero(t, info.PendingWarning, "acknowledged by the other backend")
		assert.Equal(t, 1, srv.count(), "no reading while spent")
		synctest.Wait()
		assert.Equal(t, int32(1), pushes.Load(), "subscribers see the warning withdrawn")
	})
}

func TestInfoSeesAnotherBackendsAck(t *testing.T) {
	dir := initWarnings(t)
	shareWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.Equal(t, LevelHalf, pending(e))
		pushes := countEvents(t)

		saveFromOtherProcess(t, dir, warningRecord{AllotmentEnd: endKey(end.Format(time.RFC3339)), Acked: LevelHalf})
		assert.Zero(t, pending(e), "a stream snapshot doesn't replay the acknowledged warning")
		synctest.Wait()
		assert.Equal(t, int32(1), pushes.Load(), "subscribers see the warning withdrawn")
		pending(e)
		synctest.Wait()
		assert.Equal(t, int32(1), pushes.Load(), "once")
	})
}

func TestOlderObservationKeepsNewerAck(t *testing.T) {
	initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(85*pct, end)
		e := start(t, srv)

		// A file read that started before the ack is merged in after it.
		older := warningRecord{AllotmentEnd: endKey(end.Format(time.RFC3339)), Acked: LevelHalf}
		require.NoError(t, e.Ack(LevelHigh, end.Format(time.RFC3339)))
		e.mergeAcks(older)
		assert.Zero(t, pending(e))
		e.mergeAcks(warningRecord{})
		assert.Zero(t, pending(e), "nor does a missing file's empty record")
	})
}

func TestWarningFileLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "datacap-warnings.json")
	rec, err := warningFile(path).load()
	assert.NoError(t, err, "a missing file is the empty record")
	assert.Zero(t, rec)

	require.NoError(t, os.WriteFile(path, []byte(`{"allotment_end":"x","acked":50`), 0o600))
	_, err = warningFile(path).load()
	assert.ErrorIs(t, err, errCorruptWarnings, "a corrupt file is unreadable, not empty")
}

func TestAckKeepsAnUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs permissions that bind the test process")
	}
	dir := initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		later := warningRecord{AllotmentEnd: endKey(end.Add(24 * time.Hour).Format(time.RFC3339)), Acked: LevelFull}
		saveFromOtherProcess(t, dir, later)
		path := filepath.Join(dir, "datacap-warnings.json")
		require.NoError(t, os.Chmod(path, 0o200))
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		assert.Error(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		require.NoError(t, os.Chmod(path, 0o600))
		assert.Equal(t, later, savedRecord(t), "the other backend's record isn't overwritten")
	})
}

func TestAckReplacesACorruptFile(t *testing.T) {
	dir := initWarnings(t)
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "datacap-warnings.json"), []byte("{"), 0o600))

		require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
		assert.Equal(t, LevelHalf, savedRecord(t).Acked)
	})
}

func TestUnsharedBuildReadsNoSavedAcks(t *testing.T) {
	dir := initWarnings(t)
	was := sharedWarnings
	sharedWarnings = false
	t.Cleanup(func() { sharedWarnings = was })
	synctest.Test(t, func(t *testing.T) {
		srv := &fakeServer{}
		end := time.Now().Add(24 * time.Hour)
		srv.setCapped(60*pct, end)
		e := start(t, srv)

		saveFromOtherProcess(t, dir, warningRecord{AllotmentEnd: endKey(end.Format(time.RFC3339)), Acked: LevelHalf})
		assert.Equal(t, LevelHalf, pending(e), "only one backend writes the file")
	})
}

func TestWarningRecordMergeNeverLowers(t *testing.T) {
	end := endKey("2026-12-16T00:00:00Z")
	later := endKey("2026-12-17T00:00:00Z")
	half := warningRecord{AllotmentEnd: end, Acked: LevelHalf}
	high := warningRecord{AllotmentEnd: end, Acked: LevelHigh}
	next := warningRecord{AllotmentEnd: later, Acked: LevelHalf}
	for _, tc := range []struct{ a, b, want warningRecord }{
		{half, high, high},
		{high, half, high},
		{high, next, next},
		{next, high, next},
		{warningRecord{}, half, half},
		{half, warningRecord{}, half},
	} {
		assert.Equal(t, tc.want, tc.a.merge(tc.b), "%v merge %v", tc.a, tc.b)
	}
}

func TestAckMergesWithAnotherBackendsRecord(t *testing.T) {
	t.Run("a lower level keeps the saved higher one", func(t *testing.T) {
		dir := initWarnings(t)
		synctest.Test(t, func(t *testing.T) {
			srv := &fakeServer{}
			end := time.Now().Add(24 * time.Hour)
			srv.setCapped(60*pct, end)
			e := start(t, srv)
			require.Equal(t, LevelHalf, pending(e))
			saveFromOtherProcess(t, dir, warningRecord{AllotmentEnd: endKey(end.Format(time.RFC3339)), Acked: LevelHigh})

			require.NoError(t, e.Ack(LevelHalf, end.Format(time.RFC3339)))
			assert.Equal(t, LevelHigh, savedRecord(t).Acked)
			assert.Zero(t, pending(e))
		})
	})

	t.Run("an earlier allotment keeps the saved later one", func(t *testing.T) {
		dir := initWarnings(t)
		synctest.Test(t, func(t *testing.T) {
			srv := &fakeServer{}
			end := time.Now().Add(24 * time.Hour)
			srv.setCapped(60*pct, end)
			e := start(t, srv)
			later := warningRecord{AllotmentEnd: endKey(end.Add(24 * time.Hour).Format(time.RFC3339)), Acked: LevelHalf}
			saveFromOtherProcess(t, dir, later)

			require.NoError(t, e.Ack(LevelHigh, end.Format(time.RFC3339)))
			assert.Equal(t, later, savedRecord(t))
		})
	})
}
