package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSummarizeUsesKernelPeakForSpikesBetweenSamples(t *testing.T) {
	csv := `ms,phase,footprint,peak,heap_objects,go_retained,goroutines
0,idle,40000000,41000000,1,1,10
50,idle,40000000,41000000,1,1,10
100,burst,42000000,41000000,2,2,60
150,burst,43000000,52000000,3,3,70
200,drain,41000000,52000000,1,1,20
250,drain,40000000,52000000,1,1,20
`
	samples, err := parseSamples(strings.NewReader(csv))
	require.NoError(t, err)
	got := summarize(samples)
	require.Len(t, got, 3)

	assert.Equal(t, "idle", got[0].Phase)
	assert.Equal(t, uint64(41000000), got[0].Peak, "the peak first seen in a phase belongs to it")
	assert.Equal(t, uint64(52000000), got[1].Peak, "a spike between samples shows in the kernel peak")
	assert.Equal(t, uint64(70), got[1].GoroutinesMax)
	assert.Equal(t, uint64(41000000), got[2].Peak, "an earlier phase's kernel peak is not this phase's")
	assert.Equal(t, uint64(41000000), got[2].Median)
}

func TestParseSamplesRejectsShortRows(t *testing.T) {
	_, err := parseSamples(strings.NewReader("ms,phase,footprint,peak,heap_objects,go_retained,goroutines\n0,idle,1\n"))
	assert.Error(t, err)
}

func TestDiffCIDetectsShiftAndIsDeterministic(t *testing.T) {
	base := []float64{50.1, 50.3, 49.9, 50.2, 50.0}
	head := []float64{52.2, 52.0, 52.4, 51.9, 52.1}
	d, lo, hi := diffCI(base, head)
	assert.InDelta(t, 2.02, d, 0.01)
	assert.Greater(t, lo, 1.5)
	assert.Less(t, hi, 2.5)

	d2, lo2, hi2 := diffCI(base, head)
	assert.Equal(t, []float64{d, lo, hi}, []float64{d2, lo2, hi2})
}

func TestDiffCISpansZeroWithoutShift(t *testing.T) {
	a := []float64{50.1, 50.3, 49.9, 50.2, 50.0}
	b := []float64{50.2, 49.9, 50.1, 50.3, 50.0}
	_, lo, hi := diffCI(a, b)
	assert.Less(t, lo, 0.0)
	assert.Greater(t, hi, 0.0)
}
