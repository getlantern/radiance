package memmon

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type noopExecutor struct{}

func (noopExecutor) Apply(Decision, time.Time) {}

type countingExecutor struct {
	n atomic.Int32
}

func (c *countingExecutor) Apply(Decision, time.Time) {
	c.n.Add(1)
}

func (c *countingExecutor) count() int {
	return int(c.n.Load())
}

func TestStepNilExecutorSafe(t *testing.T) {
	fs := &fakeSampler{pressure: 0.1}
	mon := New(Config{BaseInterval: time.Millisecond}, fs, nil)
	require.NotPanics(t, func() { mon.Step(gateBase) })

	mon.SetExecutor(nil)
	require.NotPanics(t, func() { mon.Step(gateBase) })
}

func TestSetExecutorAppliesOnLaterTicks(t *testing.T) {
	fs := &fakeSampler{pressure: 0.1}
	mon := New(Config{BaseInterval: time.Millisecond}, fs, nil)

	exec := &countingExecutor{}
	mon.Step(gateBase)
	require.Equal(t, 0, exec.count(), "nil executor must not be applied")

	mon.SetExecutor(exec)
	mon.Step(gateBase.Add(time.Millisecond))
	require.Equal(t, 1, exec.count(), "installed executor is applied on the next tick")
}

func TestRunTicksThenStopsOnCancel(t *testing.T) {
	fs := &fakeSampler{pressure: 0.1} // Normal level → reschedule at BaseInterval
	mon := New(Config{BaseInterval: time.Millisecond}, fs, noopExecutor{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		mon.Run(ctx)
		close(done)
	}()

	require.Eventually(t, func() bool { return fs.sampleCount() >= 3 }, time.Second, time.Millisecond,
		"Run samples on each timer tick and reschedules")

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after context cancel")
	}
}

func TestRunTicksOnWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := &fakeSampler{pressure: 0.1}
		mon := New(Config{BaseInterval: time.Hour}, fs, noopExecutor{})
		// Wakes pending before Run takes one coalesce.
		mon.Wake()
		mon.Wake()
		mon.Wake()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go mon.Run(ctx)
		synctest.Wait()
		require.Equal(t, 2, fs.sampleCount(), "the start tick plus one tick for the coalesced wakes")

		mon.Wake()
		synctest.Wait()
		require.Equal(t, 3, fs.sampleCount(), "a wake ticks immediately, not at BaseInterval")
	})
}

func TestWakeKeepsScheduledTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := &fakeSampler{pressure: 0.1}
		mon := New(Config{BaseInterval: time.Second}, fs, noopExecutor{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		go mon.Run(ctx)
		synctest.Wait()

		for range 10 {
			time.Sleep(90 * time.Millisecond)
			mon.Wake()
			synctest.Wait()
		}
		time.Sleep(time.Second - 900*time.Millisecond)
		synctest.Wait()

		require.Contains(t, fs.sampleTimes(), start.Add(time.Second), "wakes at Normal leave the scheduled tick in place")
	})
}

func TestWakeIntoSoftBringsTickForward(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := &fakeSampler{pressure: 0.1}
		mon := New(Config{BaseInterval: time.Second}, fs, noopExecutor{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		go mon.Run(ctx)
		synctest.Wait()

		time.Sleep(100 * time.Millisecond)
		fs.setPressure(0.90)
		mon.Wake()
		synctest.Wait()

		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		require.Contains(t, fs.sampleTimes(), start.Add(600*time.Millisecond),
			"a wake into Soft schedules the next tick at Soft's interval")
	})
}
