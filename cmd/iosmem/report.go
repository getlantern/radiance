package main

import (
	"fmt"
	"strings"
)

type report struct {
	text      string
	regressed bool
}

// metric is a figure a regression is judged on, oriented so that higher is
// worse.
type metric struct {
	name string
	unit string
	get  func(runResult) float64
	// conns reports whether the metric counts connections rather than MiB.
	conns bool
}

func mib(b uint64) float64 { return float64(b) / (1 << 20) }

// gatedMetrics include failed and dropped burst connections because memmon
// defends the limit by refusing and closing connections: a build that uses
// more memory can show a lower burst peak and serve fewer connections.
var gatedMetrics = []metric{
	{name: "burst peak", unit: "MiB", get: func(r runResult) float64 { return mib(r.BurstPeak) }},
	{name: "burst rise", unit: "MiB", get: func(r runResult) float64 { return float64(r.BurstRise) / (1 << 20) }},
	{name: "idle footprint", unit: "MiB", get: func(r runResult) float64 { return mib(r.IdleMedian) }},
	{name: "run peak", unit: "MiB", get: func(r runResult) float64 { return mib(r.Peak) }},
	{name: "burst failed", unit: "conns", get: func(r runResult) float64 { return float64(r.Load.BurstFailed) }, conns: true},
	{name: "burst dropped", unit: "conns", get: func(r runResult) float64 { return float64(r.Load.BurstDropped) }, conns: true},
}

// compareResults reports each gated metric's B-A difference with its 95%
// interval. B regresses when a metric's whole interval is above its threshold
// (thresholdMiB, or thresholdConns for connection counts), or when B's runs
// cross the limit significantly more often than A's.
func compareResults(a, b []runResult, thresholdMiB, thresholdConns float64) report {
	var sb strings.Builder
	var rep report
	fmt.Fprintf(&sb, "%-15s %-5s %9s %9s %9s %21s\n", "metric", "unit", "A mean", "B mean", "B-A", "95% interval")
	for _, m := range gatedMetrics {
		av, bv := values(a, m.get), values(b, m.get)
		d, lo, hi := diffCI(av, bv)
		threshold := thresholdMiB
		if m.conns {
			threshold = thresholdConns
		}
		flag := ""
		if lo > threshold {
			flag = "  REGRESSION"
			rep.regressed = true
		}
		fmt.Fprintf(&sb, "%-15s %-5s %9.2f %9.2f %+9.2f [%+8.2f, %+8.2f]%s\n", m.name, m.unit, mean(av), mean(bv), d, lo, hi, flag)
	}
	aOver, bOver := countOver(a), countOver(b)
	p := fisherGreater(aOver, len(a), bOver, len(b))
	fmt.Fprintf(&sb, "runs over the %.0f MiB limit: A %d/%d, B %d/%d (p=%.3f)\n", limitMiB(a, b), aOver, len(a), bOver, len(b), p)
	if p < 0.05 {
		fmt.Fprintln(&sb, "REGRESSION: B crosses the jetsam limit more often than A")
		rep.regressed = true
	}
	rep.text = sb.String()
	return rep
}

func values(rs []runResult, get func(runResult) float64) []float64 {
	out := make([]float64, len(rs))
	for i, r := range rs {
		out[i] = get(r)
	}
	return out
}

func countOver(rs []runResult) int {
	n := 0
	for _, r := range rs {
		if r.OverLimit {
			n++
		}
	}
	return n
}

func limitMiB(a, b []runResult) float64 {
	for _, rs := range [][]runResult{a, b} {
		if len(rs) > 0 {
			return float64(rs[0].Limit) / (1 << 20)
		}
	}
	return 0
}

// fisherGreater is the one-sided Fisher exact p-value that B's rate of runs
// over the limit, bOver of bRuns, exceeds A's, aOver of aRuns.
func fisherGreater(aOver, aRuns, bOver, bRuns int) float64 {
	n, k := aRuns+bRuns, aOver+bOver
	p := 0.0
	for x := bOver; x <= min(k, bRuns); x++ {
		p += choose(k, x) * choose(n-k, bRuns-x) / choose(n, bRuns)
	}
	return p
}

func choose(n, k int) float64 {
	if k < 0 || k > n {
		return 0
	}
	c := 1.0
	for i := range k {
		c = c * float64(n-i) / float64(i+1)
	}
	return c
}
