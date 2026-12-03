package main

import (
	"fmt"
	"strconv"
)

// runResult is one run's outcome; sizes are bytes.
type runResult struct {
	Target     string       `json:"target"`
	ServersBin string       `json:"servers_bin"`
	Device     string       `json:"device"`
	Phases     []phaseStats `json:"phases"`
	// Peak is the kernel's lifetime phys_footprint peak at the end of the run.
	Peak       uint64 `json:"peak"`
	Limit      uint64 `json:"limit"`
	OverLimit  bool   `json:"over_limit"`
	IdleMedian uint64 `json:"idle_median"`
	BurstPeak  uint64 `json:"burst_peak"`
	// BurstRise is BurstPeak less IdleMedian: what the burst added.
	BurstRise int64     `json:"burst_rise"`
	Load      loadStats `json:"load"`
}

func (r runResult) line() string {
	mb := func(b uint64) string { return strconv.FormatFloat(float64(b)/(1<<20), 'f', 2, 64) }
	return fmt.Sprintf("idle %s MiB, burst peak %s MiB (+%s), run peak %s MiB of %s, over limit: %v, burst conns ok %d, failed %d, dropped %d",
		mb(r.IdleMedian), mb(r.BurstPeak), mb(uint64(max(r.BurstRise, 0))), mb(r.Peak), mb(r.Limit), r.OverLimit,
		r.Load.BurstOK, r.Load.BurstFailed, r.Load.BurstDropped)
}

type loadStats struct {
	WarmOK     int64 `json:"warm_ok"`
	WarmFailed int64 `json:"warm_failed"`
	BurstOK    int64 `json:"burst_ok"`
	// BurstFailed counts burst connections that failed before their payload
	// arrived.
	BurstFailed int64 `json:"burst_failed"`
	// BurstDropped counts burst connections closed during the hold.
	BurstDropped int64 `json:"burst_dropped"`
	// FirstError is the first load error seen, for diagnosis.
	FirstError string `json:"first_error,omitempty"`
}

// result summarizes one run's samples against a limit of limitMiB.
func result(target, serversBin, device string, limitMiB uint64, samples []sample, load loadStats) runResult {
	res := runResult{
		Target: target, ServersBin: serversBin, Device: device,
		Phases: summarize(samples), Limit: limitMiB << 20, Load: load,
	}
	res.Peak = samples[len(samples)-1].peak
	res.OverLimit = res.Peak >= res.Limit
	for _, p := range res.Phases {
		switch p.Phase {
		case "idle":
			res.IdleMedian = p.Median
		case "burst":
			res.BurstPeak = max(res.BurstPeak, p.Peak)
		}
	}
	res.BurstRise = int64(res.BurstPeak) - int64(res.IdleMedian)
	return res
}
