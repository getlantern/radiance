package proxylessprobe

import (
	"fmt"
	"net/netip"
	"testing"
	"time"

	C "github.com/getlantern/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testProbe(token string) C.ProxylessProbe {
	return C.ProxylessProbe{ID: token, URL: "https://example.com/a", Network: C.ProxylessProbeNetworkTCP, Bytes: 10, Token: token}
}

func pendingTokens(s *Store) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, p := range s.pending {
		out = append(out, p.probe.Token)
	}
	return out
}

func TestStoreDedupesByToken(t *testing.T) {
	s := NewStore()
	now := time.Now()
	s.Add([]C.ProxylessProbe{testProbe("a"), testProbe("a"), testProbe("b")}, now)
	s.Add([]C.ProxylessProbe{testProbe("b"), {Token: ""}}, now)
	assert.Equal(t, []string{"a", "b"}, pendingTokens(s))

	p, ok := s.take(now, "")
	require.True(t, ok)
	s.Add([]C.ProxylessProbe{testProbe("a")}, now)
	assert.Equal(t, []string{"b"}, pendingTokens(s), "a running probe isn't queued again")
	s.finish(p, &C.ProxylessProbeResult{Token: "a", ControlBefore: C.ProxylessProbeOutcomeCompleted})
	s.Add([]C.ProxylessProbe{testProbe("a")}, now)
	assert.Equal(t, []string{"b"}, pendingTokens(s), "nor is one whose result awaits delivery")
}

func TestStoreCapsPending(t *testing.T) {
	s := NewStore()
	now := time.Now()
	var probes []C.ProxylessProbe
	for i := range MaxPending + 3 {
		probes = append(probes, testProbe(fmt.Sprint(i)))
	}
	s.Add(probes, now)
	got := pendingTokens(s)
	require.Len(t, got, MaxPending)
	assert.Equal(t, "3", got[0], "the oldest are dropped")
	assert.Equal(t, fmt.Sprint(MaxPending+2), got[MaxPending-1])
}

func TestStoreExpiresProbesAndResults(t *testing.T) {
	s := NewStore()
	start := time.Now()
	s.Add([]C.ProxylessProbe{testProbe("old")}, start)
	s.Add([]C.ProxylessProbe{testProbe("new")}, start.Add(MaxWait/2))
	_, ok := s.take(start.Add(MaxWait+time.Minute), "")
	require.True(t, ok)
	assert.Empty(t, pendingTokens(s), "the old probe expired and the new one was taken")

	s = NewStore()
	s.Add([]C.ProxylessProbe{testProbe("a")}, start)
	p, ok := s.take(start, "")
	require.True(t, ok)
	s.finish(p, &C.ProxylessProbeResult{Token: "a", ControlBefore: C.ProxylessProbeOutcomeStalled})
	assert.Len(t, s.Results(start.Add(MaxAge-time.Minute)), 1)
	assert.Empty(t, s.Results(start.Add(MaxAge+time.Minute)), "a result ages from when its probe arrived")
}

func TestStoreResultsDeliveredOnce(t *testing.T) {
	s := NewStore()
	now := time.Now()
	for i := range MaxResults + 2 {
		token := fmt.Sprint(i)
		s.Add([]C.ProxylessProbe{testProbe(token)}, now)
		p, ok := s.take(now, "")
		require.True(t, ok)
		s.finish(p, &C.ProxylessProbeResult{Token: token, ControlBefore: C.ProxylessProbeOutcomeCompleted})
	}
	first := s.Results(now)
	require.Len(t, first, MaxResults)
	assert.Equal(t, first, s.Results(now), "results stay until delivered")
	s.Delivered(first)
	rest := s.Results(now)
	require.Len(t, rest, 2)
	assert.Equal(t, fmt.Sprint(MaxResults), rest[0].Token)
	s.Delivered(rest)
	assert.Empty(t, s.Results(now))
}

func TestStoreRequeue(t *testing.T) {
	s := NewStore()
	now := time.Now()
	s.Add([]C.ProxylessProbe{testProbe("a"), testProbe("b")}, now)
	p, ok := s.take(now, "")
	require.True(t, ok)
	s.requeue(p)
	assert.Equal(t, []string{"a", "b"}, pendingTokens(s))
	p, ok = s.take(now, "")
	require.True(t, ok)
	s.finish(p, nil)
	assert.Equal(t, []string{"b"}, pendingTokens(s), "a dropped probe is gone")
	assert.Empty(t, s.Results(now))
}

func TestStoreRunningMarkerBelongsToItsRunner(t *testing.T) {
	s := NewStore()
	now := time.Now()
	s.Add([]C.ProxylessProbe{testProbe("a"), testProbe("b")}, now)
	a, ok := s.take(now, "")
	require.True(t, ok)
	_, ok = s.take(now, "")
	assert.False(t, ok, "one probe runs at a time")
	s.finish(pendingProbe{probe: testProbe("b")}, nil)
	_, ok = s.take(now, "")
	assert.False(t, ok, "only the probe's own runner clears the marker")
	s.requeue(a)
	got, ok := s.take(now, "")
	require.True(t, ok)
	assert.Equal(t, "a", got.probe.Token)
}

func TestStoreRequeueIntoAFullQueue(t *testing.T) {
	s := NewStore()
	now := time.Now()
	s.Add([]C.ProxylessProbe{testProbe("running")}, now)
	p, ok := s.take(now, "")
	require.True(t, ok)
	var waiting []C.ProxylessProbe
	for i := range MaxPending {
		waiting = append(waiting, testProbe(fmt.Sprint(i)))
	}
	s.Add(waiting, now)
	require.Len(t, pendingTokens(s), MaxPending)

	s.requeue(p)
	got := pendingTokens(s)
	require.Len(t, got, MaxPending)
	assert.Equal(t, "running", got[0], "the interrupted probe is kept, at the front")
	assert.Equal(t, "1", got[1], "the oldest waiting probe makes room")
}

func TestStoreProbesBelongToTheNetworkTheyArrivedOn(t *testing.T) {
	s, now := NewStore(), time.Now()
	add := func(tokens ...string) {
		for _, tok := range tokens {
			s.Add([]C.ProxylessProbe{{Token: tok}}, now)
		}
	}
	add("a", "b")
	assert.True(t, s.runnableOn(""), "a network that can't be told doesn't stop probes")
	assert.True(t, s.runnableOn("wifi"))
	assert.False(t, s.runnableOn(""), "wifi's probes wait while the network is unknown")
	assert.Equal(t, []string{"a", "b"}, pendingTokens(s))

	p, ok := s.take(now, "wifi")
	require.True(t, ok)
	s.requeue(p)
	add("c")
	assert.True(t, s.runnableOn("cell"))
	assert.Equal(t, []string{"c"}, pendingTokens(s), "a requeued probe keeps its network, and a new one isn't held to the old")

	_, ok = s.take(now, "wifi")
	assert.False(t, ok)
	assert.Empty(t, pendingTokens(s))
}

func TestStoreTagsProbesWithNoTunnel(t *testing.T) {
	s, now := NewStore(), time.Now()
	s.localNetwork = func() string { return "192.168.1.5" }
	s.Add([]C.ProxylessProbe{{Token: "a"}}, now)
	s.setNetwork(func() (string, bool) { return "", false })
	s.Add([]C.ProxylessProbe{{Token: "b"}}, now)
	s.setNetwork(func() (string, bool) { return "10.1.1.1", true })
	s.Add([]C.ProxylessProbe{{Token: "c"}}, now)
	assert.True(t, s.runnableOn("10.1.1.1"))
	assert.Equal(t, []string{"c"}, pendingTokens(s), "probes that arrived before the tunnel came up elsewhere are dropped")
}

func TestSourceAddress(t *testing.T) {
	got := sourceAddress()
	if got == "" {
		t.Skip("no IPv4 route")
	}
	addr, err := netip.ParseAddr(got)
	require.NoError(t, err)
	assert.True(t, addr.Is4())
	assert.False(t, addr.IsUnspecified())
}
