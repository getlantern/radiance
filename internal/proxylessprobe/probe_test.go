package proxylessprobe

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	C "github.com/getlantern/common"
	"github.com/getlantern/lantern-box/protocol/outline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tcp = C.ProxylessProbeNetworkTCP

// directPath dials straight to the destination, standing in for the probe
// outbound.
type directPath struct {
	dialErr error
	// onDial, if set, runs before each dial and can fail it.
	onDial func(strategy string, destination netip.AddrPort) error
	// hosts resolves names; a name not in it fails.
	hosts     map[string]netip.Addr
	lookupErr error
	network   atomic.Value
	// proxied opens the socket of ListenPacketProxied; nil has no proxy.
	proxied func() (net.PacketConn, error)
	// wrapDirect, if set, wraps the sockets of ListenPacketStrategy.
	wrapDirect func(net.PacketConn) net.PacketConn

	mu      sync.Mutex
	dialed  []string
	lookups []string
}

func (d *directPath) open(strategy string, destination netip.AddrPort) error {
	d.mu.Lock()
	d.dialed = append(d.dialed, strategy)
	d.mu.Unlock()
	if d.onDial != nil {
		if err := d.onDial(strategy, destination); err != nil {
			return err
		}
	}
	return d.dialErr
}

func (d *directPath) dials() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.dialed...)
}

func (d *directPath) DialStrategy(ctx context.Context, strategy string, destination netip.AddrPort) (net.Conn, error) {
	if err := d.open(strategy, destination); err != nil {
		return nil, err
	}
	var nd net.Dialer
	return nd.DialContext(ctx, "tcp", destination.String())
}

func (d *directPath) ListenPacketStrategy(_ context.Context, strategy string, destination netip.AddrPort) (net.PacketConn, error) {
	if err := d.open(strategy, destination); err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil || d.wrapDirect == nil {
		return conn, err
	}
	return d.wrapDirect(conn), nil
}

func (d *directPath) ListenPacketProxied(context.Context, netip.AddrPort) (net.PacketConn, error) {
	if d.proxied == nil {
		return nil, outline.ErrUnsupportedStrategy
	}
	return d.proxied()
}

func (d *directPath) LookupIPv4(_ context.Context, host string, mayBeBlocked bool) ([]netip.Addr, error) {
	if d.lookupErr != nil {
		return nil, d.lookupErr
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lookups = append(d.lookups, fmt.Sprint(host, " ", mayBeBlocked))
	if addr, ok := d.hosts[host]; ok {
		return []netip.Addr{addr}, nil
	}
	return nil, errors.New("no such host")
}

func (d *directPath) Network() string {
	n, _ := d.network.Load().(string)
	return n
}

func poolOf(t *testing.T, cert *x509.Certificate) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

func newTLSServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	return srv, poolOf(t, srv.Certificate())
}

func hello(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) }

func probeFor(url, controlURL string, strategies ...string) C.ProxylessProbe {
	return C.ProxylessProbe{ID: "p", URL: url, ControlURL: controlURL, Network: tcp, Strategies: strategies, Bytes: 5, TimeoutMs: 5000, Token: "tok"}
}

func noWait(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

func never() bool { return false }

func newProber(pool *x509.CertPool) prober {
	return prober{rootCAs: pool, now: time.Now, wait: noWait, shuffle: func([]string) {}}
}

// fetchOnce fetches url plainly over network.
func fetchOnce(t *testing.T, pool *x509.CertPool, path Path, url, network string, bytes, timeoutMs int) C.ProxylessProbeAttempt {
	t.Helper()
	tgt, ok := parseTarget(url, C.ProxylessProbe{Network: network, Bytes: bytes, TimeoutMs: timeoutMs})
	require.True(t, ok)
	tgt.addr, _ = lookup(t.Context(), path, tgt.url, true)
	pr := newProber(pool)
	return pr.fetch(t.Context(), path, tgt, "")
}

func TestProbeRunsEveryStrategyBetweenControls(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	var order []string
	path := &directPath{hosts: map[string]netip.Addr{"example.com": netip.MustParseAddr("127.0.0.1")}}
	path.onDial = func(strategy string, _ netip.AddrPort) error {
		order = append(order, strategy)
		if strategy == "" && len(order) == 4 {
			return syscall.ECONNREFUSED
		}
		return nil
	}
	pr := newProber(pool)
	var gaps []time.Duration
	pr.wait = func(_ context.Context, gap time.Duration) bool { gaps = append(gaps, gap); return true }
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	p := probeFor("https://example.com:"+port+"/a", srv.URL+"/control", "", "split:1", "tlsfrag:1")
	p.GapMs = 1234

	result, ok := pr.run(t.Context(), path, p, never)
	require.True(t, ok)
	assert.Equal(t, "tok", result.Token)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.ControlBefore)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.ControlAfter)
	require.Len(t, result.Attempts, 3)
	assert.Equal(t, []string{"", "split:1", "tlsfrag:1", "", ""}, order, "control, evasions, plain last, control")
	assert.Equal(t, C.ProxylessProbeAttempt{Strategy: "split:1", Outcome: C.ProxylessProbeOutcomeCompleted, Bytes: 5,
		TTFBMs: result.Attempts[0].TTFBMs, DurationMs: result.Attempts[0].DurationMs}, result.Attempts[0])
	assert.Equal(t, "", result.Attempts[2].Strategy)
	assert.Equal(t, C.ProxylessProbeOutcomeConnectFailed, result.Attempts[2].Outcome)
	assert.Equal(t, []time.Duration{1234 * time.Millisecond, 1234 * time.Millisecond, 1234 * time.Millisecond, 1234 * time.Millisecond}, gaps, "one between every two fetches")
	assert.Equal(t, []string{"example.com true"}, path.lookups, "every strategy reaches the address of one lookup")
	assert.Equal(t, "127.0.0.1", result.SiteIP)
}

func TestProbeConnectsToTheAddressHost(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	path := &directPath{hosts: map[string]netip.Addr{"other.example": netip.MustParseAddr("127.0.0.1")}}
	pr := newProber(pool)
	// The server's certificate is for example.com, which doesn't resolve.
	p := probeFor("https://example.com:"+port+"/a", srv.URL+"/control", "")
	p.AddressHost = "other.example"

	result, ok := pr.run(t.Context(), path, p, never)
	require.True(t, ok)
	require.Len(t, result.Attempts, 1)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Attempts[0].Outcome)
	assert.Equal(t, "127.0.0.1", result.SiteIP)
	assert.Equal(t, []string{"other.example true"}, path.lookups, "only the address host is looked up, and it may be blocked")

	for _, host := range []string{"other.example:1", "other.example/a", "u@other.example"} {
		p.AddressHost = host
		_, ok = pr.run(t.Context(), path, p, never)
		assert.False(t, ok, host)
	}
}

func TestProbeStopsAtAFailedControl(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	path := &directPath{dialErr: errors.New("network is unreachable")}
	pr := newProber(pool)
	result, ok := pr.run(t.Context(), path, probeFor(srv.URL, srv.URL, "", "tlsfrag:1"), never)
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeResult{Token: "tok", ControlBefore: C.ProxylessProbeOutcomeConnectFailed}, result)
	assert.Len(t, path.dials(), 1)
}

func TestProbeReportsAConnectionLostMidway(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	path := &directPath{}
	path.onDial = func(string, netip.AddrPort) error {
		if len(path.dials()) > 1 {
			return errors.New("network is unreachable")
		}
		return nil
	}
	pr := newProber(pool)
	result, ok := pr.run(t.Context(), path, probeFor(srv.URL, srv.URL, "tlsfrag:1"), never)
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.ControlBefore)
	assert.Equal(t, C.ProxylessProbeOutcomeConnectFailed, result.ControlAfter)
}

func TestProbeDNSFailure(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	pr := newProber(pool)
	waits := 0
	pr.wait = func(context.Context, time.Duration) bool { waits++; return true }
	path := &directPath{}
	result, ok := pr.run(t.Context(), path, probeFor("https://blocked.example/a", srv.URL, "", "tlsfrag:1"), never)
	require.True(t, ok)
	require.Len(t, result.Attempts, 2)
	for _, a := range result.Attempts {
		assert.Equal(t, C.ProxylessProbeOutcomeDNSFailed, a.Outcome)
	}
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.ControlAfter)
	assert.Empty(t, result.SiteIP)
	assert.Len(t, path.dials(), 2, "only the controls dialed")
	assert.Equal(t, 1, waits, "between the controls")

	result, ok = pr.run(t.Context(), path, probeFor(srv.URL, "https://blocked.example/a", ""), never)
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeResult{Token: "tok", ControlBefore: C.ProxylessProbeOutcomeDNSFailed}, result)
	assert.Equal(t, []string{"blocked.example true", "blocked.example false"}, path.lookups, "any resolver will do for the control")
}

func TestProbeWithoutAResolverIsDropped(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	pr := newProber(pool)
	path := &directPath{lookupErr: outline.ErrNoEncryptedResolver}
	_, ok := pr.run(t.Context(), path, probeFor(srv.URL, "https://control.example/a", ""), never)
	assert.False(t, ok, "it says nothing about the control")
	_, ok = pr.run(t.Context(), path, probeFor("https://site.example/a", srv.URL, ""), never)
	assert.False(t, ok, "nor about the site")
}

func TestProbeUnsupportedStrategy(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	path := &directPath{onDial: func(strategy string, _ netip.AddrPort) error {
		if strategy == "future:1" {
			return fmt.Errorf("%w: %q", outline.ErrUnsupportedStrategy, strategy)
		}
		return nil
	}}
	pr := newProber(pool)
	result, ok := pr.run(t.Context(), path, probeFor(srv.URL, srv.URL, "future:1", ""), never)
	require.True(t, ok)
	require.Len(t, result.Attempts, 2)
	assert.Equal(t, C.ProxylessProbeOutcomeUnsupported, result.Attempts[0].Outcome)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Attempts[1].Outcome)
}

func TestProbeRejectsWhatItCannotRun(t *testing.T) {
	good := probeFor("https://127.0.0.1:1/a", "https://127.0.0.1:1/b", "")
	for name, change := range map[string]func(*C.ProxylessProbe){
		"no strategies":                   func(p *C.ProxylessProbe) { p.Strategies = nil },
		"too many strategies":             func(p *C.ProxylessProbe) { p.Strategies = make([]string, maxStrategies+1) },
		"no control":                      func(p *C.ProxylessProbe) { p.ControlURL = "" },
		"plain http":                      func(p *C.ProxylessProbe) { p.URL = "http://127.0.0.1:1/a" },
		"unknown network":                 func(p *C.ProxylessProbe) { p.Network = "sctp" },
		"unknown network, TCP control":    func(p *C.ProxylessProbe) { p.Network, p.ControlNetwork = "sctp", tcp },
		"unknown control network, no DNS": func(p *C.ProxylessProbe) { p.ControlNetwork, p.ControlURL = "sctp", "https://control.example/b" },
	} {
		t.Run(name, func(t *testing.T) {
			p := good
			change(&p)
			path := &directPath{}
			pr := newProber(nil)
			_, ok := pr.run(t.Context(), path, p, never)
			assert.False(t, ok)
			assert.Empty(t, path.dials())
			assert.Empty(t, path.lookups)
		})
	}
}

func TestProbeStopsWhenTold(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	path := &directPath{}
	pr := newProber(pool)
	_, ok := pr.run(t.Context(), path, probeFor(srv.URL, srv.URL, "a", "b", ""), func() bool { return len(path.dials()) >= 2 })
	assert.False(t, ok)
	assert.Len(t, path.dials(), 2, "the strategies left don't run")
}

func TestProbeStopsWhenToldDuringAGap(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	for gaps := 1; gaps <= 2; gaps++ {
		path := &directPath{}
		pr := newProber(pool)
		waits := 0
		pr.wait = func(context.Context, time.Duration) bool { waits++; return true }
		result, ok := pr.run(t.Context(), path, probeFor(srv.URL, srv.URL, ""), func() bool { return waits >= gaps })
		assert.False(t, ok)
		assert.Len(t, result.Attempts, gaps-1, "only strategies that started are listed")
		assert.Len(t, path.dials(), gaps, "nothing is sent after the gap")
	}
}

func TestOrderPutsPlainLast(t *testing.T) {
	pr := &prober{}
	in := []string{"", "a", "b", "c", "d"}
	firsts := map[string]bool{}
	for range 200 {
		got := pr.order(in)
		assert.ElementsMatch(t, in, got)
		require.Equal(t, "", got[4])
		firsts[got[0]] = true
	}
	assert.Len(t, firsts, 4, "every evasion gets to go first")
	assert.Equal(t, []string{"", "a", "b", "c", "d"}, in, "the probe's own list is untouched")
}

func TestGapBounds(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	for gapMs, want := range map[int]time.Duration{0: defaultGap, -1: defaultGap, 7000: 7 * time.Second, 1 << 30: maxGap} {
		pr := newProber(pool)
		pr.wait = func(_ context.Context, gap time.Duration) bool { assert.Equal(t, want, gap); return true }
		p := probeFor(srv.URL, srv.URL, "")
		p.GapMs = gapMs
		_, ok := pr.run(t.Context(), &directPath{}, p, never)
		assert.True(t, ok)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		require.True(t, (&prober{}).sleep(t.Context(), 10*time.Second))
		assert.GreaterOrEqual(t, time.Since(start), 10*time.Second)
		assert.LessOrEqual(t, time.Since(start), 15*time.Second)
	})
}

func TestTCPOutcomes(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(strings.Repeat("x", 200_000)))
	})
	// raw accepts TCP and hands each connection to serve.
	raw := func(serve func(*net.TCPConn)) string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go serve(c.(*net.TCPConn))
			}
		}()
		return "https://" + ln.Addr().String() + "/a"
	}
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closed.Close()
	readHello := func(c *net.TCPConn) { _, _ = c.Read(make([]byte, 4096)) }

	for name, tc := range map[string]struct {
		url  string
		pool *x509.CertPool
		want string
	}{
		"completed":           {srv.URL + "/a", pool, C.ProxylessProbeOutcomeCompleted},
		"wrong asset":         {srv.URL + "/missing", pool, C.ProxylessProbeOutcomeBadStatus},
		"refused":             {"https://" + closed.Addr().String() + "/a", pool, C.ProxylessProbeOutcomeConnectFailed},
		"ClientHello dropped": {raw(func(c *net.TCPConn) { <-t.Context().Done(); c.Close() }), pool, C.ProxylessProbeOutcomeHandshakeTimeout},
		"reset":               {raw(func(c *net.TCPConn) { readHello(c); _ = c.SetLinger(0); c.Close() }), pool, C.ProxylessProbeOutcomeHandshakeReset},
		"closed":              {raw(func(c *net.TCPConn) { readHello(c); c.Close() }), pool, C.ProxylessProbeOutcomeHandshakeReset},
		"forged certificate":  {srv.URL + "/a", x509.NewCertPool(), C.ProxylessProbeOutcomeHandshakeFailed},
		"not TLS": {raw(func(c *net.TCPConn) {
			readHello(c)
			_, _ = c.Write([]byte("HTTP/1.1 403 Forbidden\r\n\r\n"))
			c.Close()
		}), pool, C.ProxylessProbeOutcomeHandshakeFailed},
	} {
		t.Run(name, func(t *testing.T) {
			got := fetchOnce(t, tc.pool, &directPath{}, tc.url, tcp, 100_000, 1000)
			assert.Equal(t, tc.want, got.Outcome)
			if tc.want == C.ProxylessProbeOutcomeCompleted {
				assert.EqualValues(t, 100_000, got.Bytes)
			}
		})
	}
}

// hijacked serves raw as the whole response, then, if hold, keeps the
// connection open until the test ends.
func hijacked(t *testing.T, raw string, hold bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = rw.WriteString(raw)
		_ = rw.Flush()
		if hold {
			<-t.Context().Done()
		}
		_ = conn.Close()
	}
}

func TestTCPBodies(t *testing.T) {
	const completed, stalled = C.ProxylessProbeOutcomeCompleted, C.ProxylessProbeOutcomeStalled
	for name, tc := range map[string]struct {
		raw   string
		hold  bool
		want  string
		bytes int64
	}{
		"frozen before headers":       {"", true, stalled, 0},
		"frozen after headers":        {"HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n", true, stalled, 0},
		"frozen midway":               {"HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\nabc", true, stalled, 3},
		"cut short":                   {"HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\nabc", false, stalled, 3},
		"whole body under want":       {"HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nabc", true, completed, 3},
		"whole chunked under want":    {"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\n\r\n", true, completed, 3},
		"chunked cut short":           {"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n", false, stalled, 3},
		"unframed body closed early":  {"HTTP/1.1 200 OK\r\n\r\nabc", false, stalled, 3},
		"exactly want, then held":     {"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\na\r\n0123456789\r\n", true, completed, 10},
		"more than want, not drained": {"HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n0123456789abc", true, completed, 10},
		"informational first":         {"HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nabc", true, completed, 3},
	} {
		t.Run(name, func(t *testing.T) {
			srv, pool := newTLSServer(t, hijacked(t, tc.raw, tc.hold))
			start := time.Now()
			got := fetchOnce(t, pool, &directPath{}, srv.URL, tcp, 10, 500)
			assert.Equal(t, tc.want, got.Outcome)
			assert.Equal(t, tc.bytes, got.Bytes)
			assert.Less(t, time.Since(start), 3*time.Second)
		})
	}
}

type eofWithData struct{ data []byte }

func (e *eofWithData) Read(p []byte) (int, error) {
	n := copy(p, e.data)
	e.data = e.data[n:]
	return n, io.EOF
}

func TestReadCountsBytesReturnedWithEOF(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: io.NopCloser(&eofWithData{data: make([]byte, 100)})}
	dl := read(resp, 100)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, dl.outcome, "want bytes arriving with EOF complete the probe")
	assert.EqualValues(t, 100, dl.bytes)
}

func TestTTFBIsTheFirstResponseByte(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(100 * time.Millisecond)
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\n")
		_ = rw.Flush()
		time.Sleep(400 * time.Millisecond)
		_, _ = rw.WriteString("hello")
		_ = rw.Flush()
	})
	got := fetchOnce(t, pool, &directPath{}, srv.URL, tcp, 5, 5000)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, got.Outcome)
	assert.GreaterOrEqual(t, got.TTFBMs, 100)
	assert.Less(t, got.TTFBMs, 400, "a delayed body doesn't move the first byte")
	assert.GreaterOrEqual(t, got.DurationMs, 500)
}

// startRunner runs a Runner with no waits over path until the returned stop.
func startRunner(t *testing.T, store *Store, pool *x509.CertPool, path func() (Path, bool)) (stop func()) {
	t.Helper()
	r := &Runner{Store: store, Path: path, jitter: func() time.Duration { return 0 }, pathRetry: 10 * time.Millisecond, prober: newProber(pool)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func idle(s *Store) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending) == 0 && s.running == ""
}

func TestRunnerRunsQueuedProbes(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	store := NewStore()
	path := &directPath{}
	var available atomic.Bool
	startRunner(t, store, pool, func() (Path, bool) { return path, available.Load() })

	store.Add([]C.ProxylessProbe{probeFor(srv.URL, srv.URL, "")}, time.Now())
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, path.dials(), "no probe runs without the path")
	assert.Equal(t, []string{"tok"}, pendingTokens(store))

	available.Store(true)
	require.Eventually(t, func() bool { return len(store.Results(time.Now())) == 1 }, 5*time.Second, 10*time.Millisecond)
	got := store.Results(time.Now())[0]
	require.Len(t, got.Attempts, 1)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, got.Attempts[0].Outcome)
	assert.True(t, idle(store))
}

func TestRunnerRequeuesAProbeWhosePathWent(t *testing.T) {
	store := NewStore()
	var gone atomic.Bool
	path := &directPath{onDial: func(string, netip.AddrPort) error {
		gone.Store(true)
		return errors.New("outbound closed")
	}}
	startRunner(t, store, nil, func() (Path, bool) { return path, !gone.Load() })
	store.Add([]C.ProxylessProbe{probeFor("https://127.0.0.1:1/a", "https://127.0.0.1:1/b", "")}, time.Now())
	require.Eventually(t, func() bool { return len(path.dials()) == 1 && len(pendingTokens(store)) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Empty(t, store.Results(time.Now()), "a failure over a path that went away says nothing about it")
}

func TestRunnerRequeuesOnDisconnectAFewTimes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	store := NewStore()
	url := "https://" + ln.Addr().String() + "/a"
	store.Add([]C.ProxylessProbe{probeFor(url, url, "")}, time.Now())
	for try := 1; try <= maxTries; try++ {
		path := &directPath{}
		stop := startRunner(t, store, nil, func() (Path, bool) { return path, true })
		require.Eventually(t, func() bool { return len(path.dials()) == 1 }, 5*time.Second, 5*time.Millisecond)
		stop()
		assert.Empty(t, store.Results(time.Now()))
		if try < maxTries {
			assert.Equal(t, []string{"tok"}, pendingTokens(store), "an interrupted probe starts over on the next connect")
		}
	}
	assert.True(t, idle(store), "but not forever")
}

func TestRunnerDropsProbesOnANetworkChange(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	t.Run("while one runs", func(t *testing.T) {
		store := NewStore()
		path := &directPath{}
		path.network.Store("wifi")
		path.onDial = func(string, netip.AddrPort) error {
			if len(path.dials()) == 2 {
				path.network.Store("cell")
			}
			return nil
		}
		second := probeFor(srv.URL, srv.URL, "")
		second.Token = "tok2"
		store.Add([]C.ProxylessProbe{probeFor(srv.URL, srv.URL, "a", ""), second}, time.Now())
		startRunner(t, store, pool, func() (Path, bool) { return path, true })
		require.Eventually(t, func() bool { return idle(store) }, 5*time.Second, 5*time.Millisecond)
		assert.Empty(t, store.Results(time.Now()))
		assert.Len(t, path.dials(), 2, "neither the rest of the probe nor the next one runs")

		third := probeFor(srv.URL, srv.URL, "")
		third.Token = "tok3"
		store.Add([]C.ProxylessProbe{third}, time.Now())
		require.Eventually(t, func() bool { return len(store.Results(time.Now())) == 1 }, 5*time.Second, 5*time.Millisecond, "a probe issued on the new network runs")
	})
	t.Run("while one waits out a gap", func(t *testing.T) {
		store := NewStore()
		path := &directPath{}
		path.network.Store("wifi")
		pr := newProber(pool)
		pr.wait = func(context.Context, time.Duration) bool {
			second := probeFor(srv.URL, srv.URL, "")
			second.Token = "tok2"
			store.Add([]C.ProxylessProbe{second}, time.Now())
			path.network.Store("cell")
			return true
		}
		store.Add([]C.ProxylessProbe{probeFor(srv.URL, srv.URL, "")}, time.Now())
		r := &Runner{Store: store, Path: func() (Path, bool) { return path, true }, jitter: func() time.Duration { return 0 }, prober: pr}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
		require.Eventually(t, func() bool { return len(path.dials()) == 1 && idle(store) }, 5*time.Second, 5*time.Millisecond)
		time.Sleep(50 * time.Millisecond)
		assert.Len(t, path.dials(), 1, "a probe that arrived on the old network never runs on the new one")
		assert.Empty(t, store.Results(time.Now()))
	})
	t.Run("while idle", func(t *testing.T) {
		store := NewStore()
		path := &directPath{}
		path.network.Store("wifi")
		startRunner(t, store, pool, func() (Path, bool) { return path, true })
		for i, network := range []string{"wifi", "cell"} {
			path.network.Store(network)
			p := probeFor(srv.URL, srv.URL, "")
			p.Token = network
			store.Add([]C.ProxylessProbe{p}, time.Now())
			require.Eventually(t, func() bool { return len(store.Results(time.Now())) == i+1 }, 5*time.Second, 5*time.Millisecond, "a probe that arrived on %s runs there", network)
		}
	})
	t.Run("between runners", func(t *testing.T) {
		store := NewStore()
		wifi := &directPath{}
		wifi.network.Store("wifi")
		var gone atomic.Bool
		wifi.onDial = func(string, netip.AddrPort) error { gone.Store(true); return errors.New("down") }
		stop := startRunner(t, store, pool, func() (Path, bool) { return wifi, !gone.Load() })
		store.Add([]C.ProxylessProbe{probeFor(srv.URL, srv.URL, "")}, time.Now())
		require.Eventually(t, func() bool { return gone.Load() && len(pendingTokens(store)) == 1 }, 5*time.Second, 5*time.Millisecond)
		stop()

		cell := &directPath{}
		cell.network.Store("cell")
		startRunner(t, store, pool, func() (Path, bool) { return cell, true })
		require.Eventually(t, func() bool { return idle(store) }, 5*time.Second, 5*time.Millisecond)
		assert.Empty(t, cell.dials())
		assert.Empty(t, store.Results(time.Now()))
	})
}

func TestRunnerRequeuesAProbeOverABlip(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	for name, blip := range map[string]func(path *directPath, busy *atomic.Bool){
		"path busy for one check": func(_ *directPath, busy *atomic.Bool) { busy.Store(true) },
		"network briefly unknown": func(path *directPath, _ *atomic.Bool) { path.network.Store("") },
	} {
		t.Run(name, func(t *testing.T) {
			store := NewStore()
			path := &directPath{}
			path.network.Store("wifi")
			var busy atomic.Bool
			path.onDial = func(string, netip.AddrPort) error {
				if len(path.dials()) == 1 {
					blip(path, &busy)
					time.AfterFunc(100*time.Millisecond, func() { path.network.Store("wifi") })
				}
				return nil
			}
			startRunner(t, store, pool, func() (Path, bool) { return path, !busy.Swap(false) })
			store.Add([]C.ProxylessProbe{probeFor(srv.URL, srv.URL, "")}, time.Now())
			require.Eventually(t, func() bool { return len(store.Results(time.Now())) == 1 }, 5*time.Second, 5*time.Millisecond)
			assert.Len(t, path.dials(), 4, "one cut short, then a whole probe")
		})
	}
}

func TestRunnerDropsAProbeInterruptedAfterAStrategy(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	store := NewStore()
	path := &directPath{}
	var gone atomic.Bool
	path.onDial = func(string, netip.AddrPort) error {
		if len(path.dials()) == 2 {
			gone.Store(true)
		}
		return nil
	}
	startRunner(t, store, pool, func() (Path, bool) { return path, !gone.Swap(false) })
	store.Add([]C.ProxylessProbe{probeFor(srv.URL, srv.URL, "a", "")}, time.Now())
	require.Eventually(t, func() bool { return idle(store) }, 5*time.Second, 5*time.Millisecond)
	assert.Len(t, path.dials(), 2, "it doesn't start over")
	assert.Empty(t, store.Results(time.Now()))
}

func TestRunnerBindsARunningProbeToTheFirstKnownNetwork(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	for next, results := range map[string]int{"wifi": 1, "cell": 0} {
		t.Run(next, func(t *testing.T) {
			store := NewStore()
			first := &directPath{}
			first.network.Store("")
			first.onDial = func(string, netip.AddrPort) error {
				first.network.Store("wifi")
				return nil
			}
			stop := startRunner(t, store, pool, func() (Path, bool) { return first, len(first.dials()) == 0 })
			store.Add([]C.ProxylessProbe{probeFor(srv.URL, srv.URL, "")}, time.Now())
			require.Eventually(t, func() bool { return len(first.dials()) == 1 && len(pendingTokens(store)) == 1 }, 5*time.Second, 5*time.Millisecond)
			stop()

			second := &directPath{}
			second.network.Store(next)
			startRunner(t, store, pool, func() (Path, bool) { return second, true })
			require.Eventually(t, func() bool { return idle(store) }, 5*time.Second, 5*time.Millisecond)
			assert.Len(t, store.Results(time.Now()), results, "a probe that started on wifi runs again only there")
		})
	}
}

func TestRunnersDoNotOverlap(t *testing.T) {
	store := NewStore()
	release := make(chan struct{})
	slow := &directPath{onDial: func(string, netip.AddrPort) error { <-release; return errors.New("down") }}
	store.Add([]C.ProxylessProbe{probeFor("https://127.0.0.1:1/a", "https://127.0.0.1:1/b", "")}, time.Now())
	r := &Runner{Store: store, Path: func() (Path, bool) { return slow, true }, jitter: func() time.Duration { return 0 }, prober: newProber(nil)}
	ctxA, cancelA := context.WithCancel(t.Context())
	doneA := make(chan struct{})
	go func() { r.Run(ctxA); close(doneA) }()
	require.Eventually(t, func() bool { return len(slow.dials()) == 1 }, 5*time.Second, 10*time.Millisecond)
	cancelA()

	other := &directPath{}
	startRunner(t, store, nil, func() (Path, bool) { return other, true })
	time.Sleep(200 * time.Millisecond)
	assert.Empty(t, other.dials(), "B can't take a probe while A's is running")
	close(release)
	<-doneA
	require.Eventually(t, func() bool { return len(other.dials()) > 0 }, 5*time.Second, 10*time.Millisecond, "A put it back, and B runs it")
}

// capturedPath is a directPath whose tunnel reports self-capture.
type capturedPath struct {
	*directPath
	captured atomic.Bool
}

func (c *capturedPath) SelfCaptured() bool { return c.captured.Load() }

func TestRunnerDiscardsProbesOnASelfCapturedPath(t *testing.T) {
	srv, pool := newTLSServer(t, hello)
	for name, tc := range map[string]struct {
		captured bool
		fail     bool
		results  int
	}{
		"failed while captured":    {true, true, 0},
		"completed while captured": {true, false, 0},
		"failed on a clean path":   {false, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			path := &capturedPath{directPath: &directPath{}}
			path.captured.Store(tc.captured)
			path.onDial = func(strategy string, _ netip.AddrPort) error {
				if tc.fail && strategy == "a" {
					return errors.New("blocked")
				}
				return nil
			}
			store := NewStore()
			store.Add([]C.ProxylessProbe{probeFor(srv.URL, srv.URL, "a", "")}, time.Now())
			startRunner(t, store, pool, func() (Path, bool) { return path, true })
			require.Eventually(t, func() bool { return idle(store) }, 5*time.Second, 5*time.Millisecond)
			assert.Len(t, store.Results(time.Now()), tc.results)
		})
	}
}
