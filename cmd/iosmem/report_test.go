package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func runAt(idleMiB, burstMiB float64, over bool) runResult {
	idle, burst := uint64(idleMiB*(1<<20)), uint64(burstMiB*(1<<20))
	return runResult{
		IdleMedian: idle, BurstPeak: burst, BurstRise: int64(burst) - int64(idle),
		Peak: burst, Limit: 50 << 20, OverLimit: over,
	}
}

func TestCompareResultsFlagsShiftAboveThreshold(t *testing.T) {
	a := []runResult{runAt(42.0, 47.1, false), runAt(42.2, 47.0, false), runAt(41.9, 46.8, false)}
	b := []runResult{runAt(44.1, 49.0, false), runAt(44.0, 49.2, false), runAt(44.2, 48.9, false)}
	rep := compareResults(a, b, 1, 5)
	assert.True(t, rep.regressed, rep.text)
	assert.Contains(t, rep.text, "REGRESSION")
}

func TestCompareResultsIgnoresShiftBelowThreshold(t *testing.T) {
	a := []runResult{runAt(42.0, 47.1, false), runAt(42.2, 47.0, false), runAt(41.9, 46.8, false)}
	b := []runResult{runAt(42.5, 47.5, false), runAt(42.6, 47.4, false), runAt(42.4, 47.3, false)}
	rep := compareResults(a, b, 1, 5)
	assert.False(t, rep.regressed, rep.text)
}

func runsOver(n, over int) []runResult {
	var rs []runResult
	for i := range n {
		peak := 49.8
		if i < over {
			peak = 50.1
		}
		rs = append(rs, runAt(42.0, peak, i < over))
	}
	return rs
}

func TestCompareResultsFlagsMoreFrequentLimitCrossing(t *testing.T) {
	rep := compareResults(runsOver(5, 0), runsOver(5, 4), 3, 30)
	assert.True(t, rep.regressed, rep.text)
	assert.Contains(t, rep.text, "jetsam limit more often")
}

func TestCompareResultsIgnoresOneChanceLimitCrossing(t *testing.T) {
	rep := compareResults(runsOver(5, 0), runsOver(5, 1), 3, 30)
	assert.False(t, rep.regressed, rep.text)
}

func TestFisherGreater(t *testing.T) {
	assert.InDelta(t, 6.0/252, fisherGreater(0, 5, 4, 5), 1e-9)
	assert.InDelta(t, 21.0/252, fisherGreater(0, 5, 3, 5), 1e-9)
	assert.InDelta(t, 1.0, fisherGreater(2, 5, 0, 5), 1e-9)
}

func TestCompareResultsFlagsRefusedBurst(t *testing.T) {
	a := []runResult{runAt(42.0, 53.1, true), runAt(42.1, 53.4, true), runAt(42.0, 53.0, true)}
	b := []runResult{runAt(42.0, 50.6, true), runAt(42.1, 50.5, true), runAt(42.0, 50.9, true)}
	for i := range a {
		a[i].Load.BurstFailed = 24
		b[i].Load.BurstFailed = 50
	}
	rep := compareResults(a, b, 1, 5)
	assert.True(t, rep.regressed, "a lower burst peak bought by refusing connections is a regression:\n%s", rep.text)
	assert.Contains(t, rep.text, "burst failed")
}

func TestCompareResultsFlagsDroppedBurst(t *testing.T) {
	a := []runResult{runAt(42.0, 50.1, true), runAt(42.1, 50.4, true), runAt(42.0, 50.0, true)}
	b := []runResult{runAt(42.0, 50.0, true), runAt(42.1, 50.2, true), runAt(42.0, 50.1, true)}
	for i := range a {
		a[i].Load.BurstDropped = 2
		b[i].Load.BurstDropped = 28
	}
	rep := compareResults(a, b, 1, 5)
	assert.True(t, rep.regressed, "closing served connections is a regression:\n%s", rep.text)
	assert.Contains(t, rep.text, "burst dropped")
}
