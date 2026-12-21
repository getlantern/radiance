package proxylessprobe

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	C "github.com/getlantern/common"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// directPath dials straight to the destination, standing in for the
// proxyless outbound.
type directPath struct {
	dialErr error
	dials   atomic.Int32
}

func (d *directPath) DialContext(ctx context.Context, network string, dest M.Socksaddr) (net.Conn, error) {
	d.dials.Add(1)
	if d.dialErr != nil {
		return nil, d.dialErr
	}
	var nd net.Dialer
	return nd.DialContext(ctx, network, dest.String())
}

func (d *directPath) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	if d.dialErr != nil {
		return nil, d.dialErr
	}
	return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
}

func (d *directPath) Lookup(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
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

func probeFor(url, network string, bytes, timeoutMs int) C.ProxylessProbe {
	return C.ProxylessProbe{ID: "p", URL: url, Network: network, Bytes: bytes, TimeoutMs: timeoutMs, Token: "tok"}
}

func TestTCPProbeCompleted(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 100_000)))
	})
	pr := &prober{rootCAs: pool, now: time.Now}

	result, ok := pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/asset.js", C.ProxylessProbeNetworkTCP, 50_000, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.EqualValues(t, 50_000, result.Bytes, "reads only up to bytes")
	assert.Equal(t, "tok", result.Token)
	assert.GreaterOrEqual(t, result.DurationMs, result.TTFBMs)

	result, ok = pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/asset.js", C.ProxylessProbeNetworkTCP, 1<<22, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome, "a body shorter than bytes completes at its end")
	assert.EqualValues(t, 100_000, result.Bytes)
}

func TestTCPProbeStalled(t *testing.T) {
	release := make(chan struct{})
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100000")
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
		w.(http.Flusher).Flush()
		<-release
	})
	// Registered after the server, so it runs before the server closes and the
	// handler returns.
	t.Cleanup(func() { close(release) })
	pr := &prober{rootCAs: pool, now: time.Now}

	result, ok := pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/asset.js", C.ProxylessProbeNetworkTCP, 100_000, 500))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeStalled, result.Outcome)
	assert.EqualValues(t, 1000, result.Bytes)
	assert.Positive(t, result.TTFBMs)
}

func TestTCPProbeHandshakeFailed(t *testing.T) {
	srv, _ := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {})
	// No root trusts the server's certificate.
	pr := &prober{rootCAs: x509.NewCertPool(), now: time.Now}

	result, ok := pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/asset.js", C.ProxylessProbeNetworkTCP, 10, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeFailed, result.Outcome, "an untrusted certificate fails the handshake")
}

func TestTCPProbeDialFailed(t *testing.T) {
	pr := &prober{now: time.Now}
	result, ok := pr.run(t.Context(), &directPath{dialErr: errors.New("no route")}, probeFor("https://example.com/a", C.ProxylessProbeNetworkTCP, 10, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeDialFailed, result.Outcome)

	// A server that accepts but never answers the ClientHello: the timeout
	// ends the probe before its handshake.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
		}
	}()
	result, ok = pr.run(t.Context(), &directPath{}, probeFor("https://"+ln.Addr().String()+"/a", C.ProxylessProbeNetworkTCP, 10, 300))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeDialFailed, result.Outcome)
}

func TestProbeEndedByContextHasNoResult(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	t.Cleanup(cancel)
	pr := &prober{now: time.Now}
	_, ok := pr.run(ctx, &directPath{}, probeFor("https://"+ln.Addr().String()+"/a", C.ProxylessProbeNetworkTCP, 10, 5000))
	assert.False(t, ok, "a disconnect says nothing about the path")

	_, ok = pr.run(t.Context(), &directPath{}, probeFor("https://example.com/a", "sctp", 10, 5000))
	assert.False(t, ok, "an unknown network isn't run")
}

func TestHandshakeOutcome(t *testing.T) {
	ctx := context.Background()
	timedOut := func(err error) bool { return err.Error() == "timeout" }
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeFailed, handshakeOutcome(ctx, errors.New("reset"), timedOut))
	assert.Equal(t, C.ProxylessProbeOutcomeDialFailed, handshakeOutcome(ctx, errors.New("timeout"), timedOut))
	assert.Equal(t, C.ProxylessProbeOutcomeDialFailed, handshakeOutcome(ctx, context.DeadlineExceeded, nil))
	done, cancel := context.WithCancel(ctx)
	cancel()
	assert.Equal(t, C.ProxylessProbeOutcomeDialFailed, handshakeOutcome(done, errors.New("reset"), nil))
}

func TestRunnerRunsQueuedProbes(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello"))
	})
	store := NewStore()
	path := &directPath{}
	var available atomic.Bool
	r := &Runner{
		Store:     store,
		Path:      func() (Path, bool) { return path, available.Load() },
		jitter:    func() time.Duration { return 0 },
		pathRetry: 20 * time.Millisecond,
		prober:    prober{rootCAs: pool, now: time.Now},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	store.Add([]C.ProxylessProbe{probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 5, 5000)}, time.Now())
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, path.dials.Load(), "no probe runs without the path")
	assert.Equal(t, []string{"tok"}, pendingTokens(store))

	available.Store(true)
	require.Eventually(t, func() bool { return len(store.Results(time.Now())) == 1 }, 5*time.Second, 10*time.Millisecond)
	got := store.Results(time.Now())[0]
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, got.Outcome)
	assert.EqualValues(t, 5, got.Bytes)
	assert.Empty(t, pendingTokens(store))
}

func TestRunnerRequeuesOnDisconnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	store := NewStore()
	path := &directPath{}
	r := &Runner{
		Store:  store,
		Path:   func() (Path, bool) { return path, true },
		jitter: func() time.Duration { return 0 },
		prober: prober{now: time.Now},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	store.Add([]C.ProxylessProbe{probeFor("https://"+ln.Addr().String()+"/a", C.ProxylessProbeNetworkTCP, 5, 10000)}, time.Now())
	require.Eventually(t, func() bool { return path.dials.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done
	assert.Equal(t, []string{"tok"}, pendingTokens(store), "the interrupted probe runs again on the next connect")
	assert.Empty(t, store.Results(time.Now()))
}
