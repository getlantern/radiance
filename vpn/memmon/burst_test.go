package memmon

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// burstReclaimer records the pressure at each CloseAllConnections. Its methods
// run on the monitor goroutine while the test goroutine reads them.
type burstReclaimer struct {
	sampler      *fakeSampler
	closeAllN    atomic.Int32
	closeAllAtP  atomic.Uint64 // math.Float64bits of the pressure at the first close-all
	freeOSMemory atomic.Int32
}

func (r *burstReclaimer) OldestConnections(int) ([]ConnectionRef, int) { return nil, 0 }
func (r *burstReclaimer) CloseConn(uuid.UUID)                          {}
func (r *burstReclaimer) OpenConnectionCount() int                     { return 0 }
func (r *burstReclaimer) TotalDialedConnections() int                  { return 0 }
func (r *burstReclaimer) FreeOSMemory()                                { r.freeOSMemory.Add(1) }

func (r *burstReclaimer) CloseAllConnections() {
	if r.closeAllN.Add(1) == 1 {
		r.sampler.mu.Lock()
		r.closeAllAtP.Store(math.Float64bits(r.sampler.pressure))
		r.sampler.mu.Unlock()
	}
}

func (f *fakeSampler) setPressure(p float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pressure = p
}

// TestBurstReclaimsBeforeCap replays a jetsam seen on iOS: 52 dials arrive over
// 130ms while the footprint climbs to the cap, all between two Normal-level
// ticks. The burst must trigger a full reclaim before pressure reaches the
// case's bound rather than wait for the next scheduled tick.
func TestBurstReclaimsBeforeCap(t *testing.T) {
	tests := []struct {
		name          string
		startPressure float64
		reclaimBelow  float64
	}{
		// The observed jetsam started just below WakePressure, so the climb is
		// first caught by the read after SampleCacheTTL.
		{name: "from below wake pressure", startPressure: 0.85, reclaimBelow: 1.0},
		// Starting at WakePressure, reads repeat every ElevatedSampleCacheTTL.
		{name: "from wake pressure", startPressure: 0.89, reclaimBelow: 0.94},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const (
					dials   = 52
					dialGap = 2500 * time.Microsecond
				)
				climb := time.Duration(dials) * dialGap

				fs := &fakeSampler{pressure: tt.startPressure}
				rec := &burstReclaimer{sampler: fs}
				mon := New(Config{}, fs, nil)
				gate := NewAdmissionGate(AdmissionConfig{}, fs, func(bool) {}, mon.Wake)
				mon.SetExecutor(newExecutor(rec, "", "", "", gate, reactionConfig{}))

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go mon.Run(ctx)
				synctest.Wait()

				start := time.Now()
				for range dials {
					elapsed := time.Since(start)
					fs.setPressure(tt.startPressure + (1-tt.startPressure)*float64(elapsed)/float64(climb))
					gate.RecordDial(time.Now())
					time.Sleep(dialGap)
				}
				synctest.Wait()

				require.Positive(t, rec.closeAllN.Load(), "the burst triggers a full reclaim before the next scheduled tick")
				assert.Less(t, math.Float64frombits(rec.closeAllAtP.Load()), tt.reclaimBelow, "the reclaim lands early in the climb")
				assert.Positive(t, rec.freeOSMemory.Load(), "the reclaim returns memory to the OS")
				assert.Less(t, time.Since(start), defaultBaseInterval, "the burst finished before the next scheduled tick")
			})
		})
	}
}
