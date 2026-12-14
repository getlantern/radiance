package datacap

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func woke(m *Meter) bool {
	select {
	case <-m.Wake():
		return true
	default:
		return false
	}
}

func TestMeterTotalAt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMeter()
		start := time.Now()
		m.Add(100)
		time.Sleep(10 * time.Second)
		m.Add(50) // first byte of a new interval: marks 100 at start+10s
		m.Add(25)
		time.Sleep(10 * time.Second)
		m.Add(5) // marks 175 at start+20s

		assert.Equal(t, int64(180), m.Total())
		assert.Equal(t, int64(0), m.TotalAt(start.Add(time.Second)), "bytes in an interval count as after its mark")
		assert.Equal(t, int64(100), m.TotalAt(start.Add(7*time.Second)), "exact outside an interval with traffic")
		assert.Equal(t, int64(100), m.TotalAt(start.Add(12*time.Second)))
		assert.Equal(t, int64(175), m.TotalAt(start.Add(15*time.Second)))
		assert.Equal(t, int64(180), m.TotalAt(start.Add(time.Hour)))
		assert.Equal(t, int64(0), m.TotalAt(start.Add(-time.Hour)), "before the first mark")
	})
}

func TestMeterTotalAtKeepsOnlyRecentMarks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMeter()
		start := time.Now()
		for range marksKept + 10 {
			time.Sleep(markEvery)
			m.Add(1)
		}
		oldest := m.TotalAt(start)
		assert.Equal(t, int64(10), oldest, "older marks are dropped, so it answers with the oldest kept")
		assert.Greater(t, time.Duration(marksKept-2)*markEvery, fullLag, "history must reach past fullLag")
	})
}

func TestMeterArm(t *testing.T) {
	m := NewMeter()
	m.Arm(100)
	m.Add(99)
	assert.False(t, woke(m))
	m.Add(1)
	assert.True(t, woke(m))
	m.Add(1)
	assert.False(t, woke(m), "it signals once per Arm")

	m.Arm(50)
	assert.True(t, woke(m), "arming at a total already reached signals at once")

	m.Arm(1000)
	m.Disarm()
	m.Add(1000)
	assert.False(t, woke(m))
}

func TestMeterMarksStayInOrder(t *testing.T) {
	m := NewMeter()
	later := time.Now().Add(2 * markEvery)
	slot := later.UnixNano() / int64(markEvery)
	m.markSlot(slot, later)
	m.markSlot(slot-1, later.Add(-markEvery))
	newest := m.marks[(m.next-1+marksKept)%marksKept]
	assert.Equal(t, later, newest.at, "a late Add doesn't append an older mark")
}
