package proxylessprobe

import (
	"time"

	C "github.com/getlantern/common"
)

// AddResultForTest records result as if a probe received at received had
// produced it. Tests only.
func AddResultForTest(s *Store, result C.ProxylessProbeResult, received time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results = append(s.results, pendingResult{result: result, received: received})
}

// PendingForTest returns how many probes s holds waiting to run. Tests only.
func PendingForTest(s *Store) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}
