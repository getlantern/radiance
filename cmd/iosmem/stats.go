package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strconv"
)

type sample struct {
	ms         int64
	phase      string
	footprint  uint64
	peak       uint64
	heapObj    uint64
	goRetained uint64
	goroutines uint64
}

// parseSamples reads the CSV cmd/iosmem/target writes.
func parseSamples(r io.Reader) ([]sample, error) {
	rows, err := csv.NewReader(r).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 {
		return nil, fmt.Errorf("no samples")
	}
	out := make([]sample, 0, len(rows)-1)
	for i, row := range rows[1:] {
		if len(row) != 7 {
			return nil, fmt.Errorf("row %d: %d fields", i+2, len(row))
		}
		var s sample
		s.phase = row[1]
		var err error
		if s.ms, err = strconv.ParseInt(row[0], 10, 64); err != nil {
			return nil, fmt.Errorf("row %d: %w", i+2, err)
		}
		for j, p := range []*uint64{&s.footprint, &s.peak, &s.heapObj, &s.goRetained, &s.goroutines} {
			if *p, err = strconv.ParseUint(row[j+2], 10, 64); err != nil {
				return nil, fmt.Errorf("row %d: %w", i+2, err)
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// phaseStats summarizes one phase of a run, in bytes.
type phaseStats struct {
	Phase string `json:"phase"`
	// Peak is the highest footprint during the phase. When the kernel's
	// lifetime peak rose during the phase it is that peak, exact however
	// brief the spike; otherwise it is the highest sample.
	Peak          uint64 `json:"peak"`
	Median        uint64 `json:"median"`
	HeapObjMax    uint64 `json:"heap_obj_max"`
	GoroutinesMax uint64 `json:"goroutines_max"`
	Samples       int    `json:"samples"`
}

// summarize splits samples into consecutive phases, in order. A phase that
// recurs later in the run is reported once per stretch.
func summarize(samples []sample) []phaseStats {
	var out []phaseStats
	peakBefore := uint64(0)
	for i := 0; i < len(samples); {
		j := i
		for j < len(samples) && samples[j].phase == samples[i].phase {
			j++
		}
		stretch := samples[i:j]
		ps := phaseStats{Phase: stretch[0].phase, Samples: len(stretch)}
		fps := make([]uint64, len(stretch))
		for k, s := range stretch {
			fps[k] = s.footprint
			ps.Peak = max(ps.Peak, s.footprint)
			ps.HeapObjMax = max(ps.HeapObjMax, s.heapObj)
			ps.GoroutinesMax = max(ps.GoroutinesMax, s.goroutines)
		}
		if end := stretch[len(stretch)-1].peak; end > peakBefore {
			ps.Peak = max(ps.Peak, end)
		}
		slices.Sort(fps)
		ps.Median = fps[len(fps)/2]
		peakBefore = stretch[len(stretch)-1].peak
		out = append(out, ps)
		i = j
	}
	return out
}

// diffCI returns the difference of means b-a and its 95% bootstrap
// confidence interval. The resampling uses a fixed seed, so the same inputs
// always give the same interval.
func diffCI(a, b []float64) (diff, lo, hi float64) {
	diff = mean(b) - mean(a)
	if len(a) < 2 || len(b) < 2 {
		return diff, diff, diff
	}
	const iterations = 10000
	rng := rand.New(rand.NewPCG(1, 2))
	diffs := make([]float64, iterations)
	ra, rb := make([]float64, len(a)), make([]float64, len(b))
	for i := range diffs {
		for k := range ra {
			ra[k] = a[rng.IntN(len(a))]
		}
		for k := range rb {
			rb[k] = b[rng.IntN(len(b))]
		}
		diffs[i] = mean(rb) - mean(ra)
	}
	slices.Sort(diffs)
	return diff, diffs[iterations*25/1000], diffs[iterations*975/1000-1]
}

func mean(xs []float64) float64 {
	var s float64
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}
