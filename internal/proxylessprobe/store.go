// Package proxylessprobe runs the synthetic proxyless probes a config response
// carries and holds their results until a config request delivers them.
package proxylessprobe

import (
	"net"
	"sync"
	"time"

	C "github.com/getlantern/common"
)

const (
	// MaxPending bounds the probes waiting to run.
	MaxPending = 16
	// MaxResults bounds the results one config request carries, the most
	// the server accepts.
	MaxResults = 16
	// MaxAge is how long after its probe arrived a result may be delivered.
	// The server rejects a result whose token is over 24 hours old; the client
	// doesn't know when a token was issued, only when it arrived.
	MaxAge = 23 * time.Hour
	// MaxWait is how long a probe may wait to run. The server sealed the
	// network the probe was issued on into its token, and the longer it waits
	// the likelier the device has moved to another.
	MaxWait = time.Hour
	// maxTries is how many times a probe may start, the first included, since
	// each start repeats its fetches.
	maxTries = 3
)

type pendingProbe struct {
	probe    C.ProxylessProbe
	received time.Time
	tries    int
	// network is the one the probe arrived on, or if that wasn't known, the
	// first one seen after.
	network string
}

type pendingResult struct {
	result   C.ProxylessProbeResult
	received time.Time
}

// Store holds the probes waiting to run and the results waiting to be sent.
// It is safe for concurrent use.
type Store struct {
	mu      sync.Mutex
	pending []pendingProbe
	// running is the token of the probe being run, if any.
	running string
	results []pendingResult
	wake    chan struct{}
	// network returns the network the device is on, "" while unknown, or false
	// while there is no tunnel to tell. nil until a Runner sets it.
	network func() (string, bool)
	// localNetwork is network's stand-in when there is no tunnel. nil leaves
	// the network unknown.
	localNetwork func() string
}

// NewStore returns an empty Store.
func NewStore() *Store {
	return &Store{wake: make(chan struct{}, 1)}
}

// Default is the process's store, shared by the config fetcher and the prober.
var Default = func() *Store {
	s := NewStore()
	s.localNetwork = sourceAddress
	return s
}()

// Add queues probes received at now. A probe whose token is already queued,
// running or awaiting delivery is ignored, and the oldest probes are dropped
// past MaxPending.
func (s *Store) Add(probes []C.ProxylessProbe, now time.Time) {
	if len(probes) == 0 {
		return
	}
	network := s.currentNetwork()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked(now)
	added := false
	for _, p := range probes {
		if p.Token == "" || s.knownLocked(p.Token) {
			continue
		}
		s.pending = append(s.pending, pendingProbe{probe: p, received: now, network: network})
		added = true
	}
	if over := len(s.pending) - MaxPending; over > 0 {
		s.pending = append(s.pending[:0:0], s.pending[over:]...)
	}
	if added {
		s.signalLocked()
	}
}

func (s *Store) setNetwork(network func() (string, bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.network = network
}

func (s *Store) currentNetwork() string {
	s.mu.Lock()
	network := s.network
	s.mu.Unlock()
	if network != nil {
		if id, ok := network(); ok {
			return id
		}
	}
	if s.localNetwork == nil {
		return ""
	}
	return s.localNetwork()
}

// sourceAddress returns the IPv4 address the device sends from, which is what
// Path.Network returns on the same network, or "" when it has none. Connecting
// a UDP socket picks the address without sending anything.
func sourceAddress() string {
	conn, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return ""
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return ""
	}
	return addr.AddrPort().Addr().Unmap().String()
}

func (s *Store) knownLocked(token string) bool {
	if token == s.running {
		return true
	}
	for _, p := range s.pending {
		if p.probe.Token == token {
			return true
		}
	}
	for _, r := range s.results {
		if r.result.Token == token {
			return true
		}
	}
	return false
}

func (s *Store) expireLocked(now time.Time) {
	pending := s.pending[:0]
	for _, p := range s.pending {
		if now.Sub(p.received) <= MaxWait {
			pending = append(pending, p)
		}
	}
	s.pending = pending
	results := s.results[:0]
	for _, r := range s.results {
		if now.Sub(r.received) <= MaxAge {
			results = append(results, r)
		}
	}
	s.results = results
}

// take removes and returns the oldest fresh probe, marking it running until
// finish or requeue is called with it. It returns false while another probe
// is running, and when runnableOn(network) would.
func (s *Store) take(now time.Time, network string) (pendingProbe, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked(now)
	if s.running != "" || !s.runnableOnLocked(network) {
		return pendingProbe{}, false
	}
	p := s.pending[0]
	s.pending = s.pending[1:]
	s.running = p.probe.Token
	p.tries++
	return p, true
}

// finish records the running probe's result, which ages from when its probe
// was received, or drops the probe when result is nil.
func (s *Store) finish(p pendingProbe, result *C.ProxylessProbeResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearRunningLocked(p)
	if result != nil {
		s.results = append(s.results, pendingResult{result: *result, received: p.received})
	}
}

// requeue puts the running probe back at the front of the queue, dropping
// the oldest waiting probe when the queue is full. A probe already taken
// maxTries times is dropped instead.
func (s *Store) requeue(p pendingProbe) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearRunningLocked(p)
	if p.tries >= maxTries {
		return
	}
	s.pending = append([]pendingProbe{p}, s.pending...)
	if len(s.pending) > MaxPending {
		s.pending = append(s.pending[:1], s.pending[2:]...)
	}
	s.signalLocked()
}

// runnableOn tells the store the device is on network, "" when that isn't
// known, and reports whether the oldest waiting probe may run there. The server
// attributes a probe to the network it was issued on, so probes that arrived on
// another network are dropped. While network is unknown none are dropped, and a
// probe may run only if its own network is unknown too.
func (s *Store) runnableOn(network string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runnableOnLocked(network)
}

func (s *Store) runnableOnLocked(network string) bool {
	if network == "" {
		return len(s.pending) > 0 && s.pending[0].network == ""
	}
	kept := s.pending[:0]
	for _, p := range s.pending {
		if p.network == "" {
			p.network = network
		}
		if p.network == network {
			kept = append(kept, p)
		}
	}
	s.pending = kept
	return len(kept) > 0
}

// signalLocked wakes a runner waiting for a probe.
func (s *Store) signalLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// clearRunningLocked clears the running marker if p holds it, so only the
// runner that took p can clear it.
func (s *Store) clearRunningLocked(p pendingProbe) {
	if s.running == p.probe.Token {
		s.running = ""
	}
}

// Results returns up to MaxResults results awaiting delivery at now, oldest
// first. They stay in the store until passed to Delivered.
func (s *Store) Results(now time.Time) []C.ProxylessProbeResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked(now)
	n := min(len(s.results), MaxResults)
	if n == 0 {
		return nil
	}
	out := make([]C.ProxylessProbeResult, n)
	for i := range n {
		out[i] = s.results[i].result
	}
	return out
}

// Delivered removes results once a config request has delivered them.
func (s *Store) Delivered(results []C.ProxylessProbeResult) {
	if len(results) == 0 {
		return
	}
	sent := make(map[string]struct{}, len(results))
	for _, r := range results {
		sent[r.Token] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.results[:0]
	for _, r := range s.results {
		if _, ok := sent[r.result.Token]; !ok {
			kept = append(kept, r)
		}
	}
	s.results = kept
}
