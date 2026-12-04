package main

import (
	"bufio"
	"fmt"
	"os"
	"runtime/metrics"
	"sync"
	"time"
)

var sampledMetrics = []string{
	"/memory/classes/heap/objects:bytes",
	"/memory/classes/total:bytes",
	"/memory/classes/heap/released:bytes",
	"/sched/goroutines:goroutines",
}

// sampler writes a CSV row each interval and at each phase change:
// milliseconds since start, phase, phys_footprint, its lifetime peak, live
// heap objects, Go-mapped memory not yet released to the OS, and goroutines.
// The peak column comes from the kernel's ledger, so a spike shorter than the
// interval still shows in it.
type sampler struct {
	mu    sync.Mutex // serializes rows and guards phase
	phase string
	write func() // writes one row; mu must be held

	done    chan struct{}
	stopped chan struct{}
}

func startSampler(path string, every time.Duration) (*sampler, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	s := &sampler{phase: "start", done: make(chan struct{}), stopped: make(chan struct{})}
	w := bufio.NewWriter(f)
	fmt.Fprintln(w, "ms,phase,footprint,peak,heap_objects,go_retained,goroutines")
	ms := make([]metrics.Sample, len(sampledMetrics))
	for i, name := range sampledMetrics {
		ms[i].Name = name
	}
	start := time.Now()
	s.write = func() {
		footprint, peak, _ := readFootprint()
		metrics.Read(ms)
		fmt.Fprintf(w, "%d,%s,%d,%d,%d,%d,%d\n", time.Since(start).Milliseconds(), s.phase,
			footprint, peak, ms[0].Value.Uint64(), ms[1].Value.Uint64()-ms[2].Value.Uint64(), ms[3].Value.Uint64())
	}
	go func() {
		defer close(s.stopped)
		defer f.Close()
		defer w.Flush()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				s.writeRow()
			case <-s.done:
				s.writeRow()
				return
			}
		}
	}()
	return s, nil
}

func (s *sampler) writeRow() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write()
}

// mark labels the rows written from now on with phase. It first writes a row
// for the phase ending, so the kernel peak reached in it is credited to it.
func (s *sampler) mark(phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write()
	s.phase = phase
}

func (s *sampler) stop() {
	close(s.done)
	<-s.stopped
}
