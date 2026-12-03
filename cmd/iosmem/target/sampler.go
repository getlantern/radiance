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

// sampler writes one CSV row per interval: milliseconds since start, phase,
// phys_footprint, its lifetime peak, live heap objects, Go-mapped memory not
// yet released to the OS, and goroutines. The peak column comes from the
// kernel's ledger, so a spike shorter than the interval still shows in it.
type sampler struct {
	mu    sync.Mutex
	phase string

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
	write := func() {
		footprint, peak, _ := readFootprint()
		metrics.Read(ms)
		s.mu.Lock()
		phase := s.phase
		s.mu.Unlock()
		fmt.Fprintf(w, "%d,%s,%d,%d,%d,%d,%d\n", time.Since(start).Milliseconds(), phase,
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
				write()
			case <-s.done:
				write()
				return
			}
		}
	}()
	return s, nil
}

// mark labels the rows written from now on with phase.
func (s *sampler) mark(phase string) {
	s.mu.Lock()
	s.phase = phase
	s.mu.Unlock()
}

func (s *sampler) stop() {
	close(s.done)
	<-s.stopped
}
