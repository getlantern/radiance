//go:build !ios

package proxylessprobe

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	C "github.com/getlantern/common"
	"github.com/sagernet/quic-go"
	"github.com/sagernet/quic-go/http3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tapConn records what crosses a socket. With drop set, what is sent on it is
// lost.
type tapConn struct {
	net.PacketConn
	drop bool

	mu       sync.Mutex
	sent     int
	long     int
	received int
	closed   bool
}

func (c *tapConn) WriteTo(p []byte, to net.Addr) (int, error) {
	c.mu.Lock()
	c.sent++
	if p[0]&longHeader != 0 {
		c.long++
	}
	c.mu.Unlock()
	if c.drop {
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, to)
}

func (c *tapConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, from, err := c.PacketConn.ReadFrom(p)
	c.mu.Lock()
	c.received += n
	c.mu.Unlock()
	return n, from, err
}

func (c *tapConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return c.PacketConn.Close()
}

type tapStats struct {
	sent, long, received int
	closed               bool
}

func (c *tapConn) stats() tapStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return tapStats{sent: c.sent, long: c.long, received: c.received, closed: c.closed}
}

func listenTap(t *testing.T, drop bool) *tapConn {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return &tapConn{PacketConn: conn, drop: drop}
}

// fetchStep fetches 100,000 bytes with the quicstep strategy, over proxied and
// a direct socket that loses what is sent on it if dropDirect.
func fetchStep(t *testing.T, proxied net.PacketConn, dropDirect bool, timeoutMs int) (C.ProxylessProbeAttempt, *tapConn) {
	t.Helper()
	return fetchStepWithAuth(t, proxied, dropDirect, timeoutMs, tls.NoClientCert)
}

func fetchStepWithAuth(t *testing.T, proxied net.PacketConn, dropDirect bool, timeoutMs int, auth tls.ClientAuthType) (C.ProxylessProbeAttempt, *tapConn) {
	t.Helper()
	port, certSrv := newH3ServerWithAuth(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 200_000)))
	}, auth)
	return fetchStepFrom(t, port, certSrv, proxied, dropDirect, timeoutMs)
}

func fetchStepFrom(t *testing.T, port int, certSrv *httptest.Server, proxied net.PacketConn, dropDirect bool, timeoutMs int) (C.ProxylessProbeAttempt, *tapConn) {
	t.Helper()
	var direct *tapConn
	path := &directPath{
		proxied: func() (net.PacketConn, error) { return proxied, nil },
		wrapDirect: func(conn net.PacketConn) net.PacketConn {
			direct = &tapConn{PacketConn: conn, drop: dropDirect}
			return direct
		},
	}
	attempt := fetchStepOver(t, port, certSrv, path, timeoutMs)
	require.NotNil(t, direct)
	return attempt, direct
}

func fetchStepOver(t *testing.T, port int, certSrv *httptest.Server, path *directPath, timeoutMs int) C.ProxylessProbeAttempt {
	t.Helper()
	tgt, ok := parseTarget("https://127.0.0.1:"+strconv.Itoa(port)+"/a",
		C.ProxylessProbe{Network: C.ProxylessProbeNetworkQUIC, Bytes: 100_000, TimeoutMs: timeoutMs})
	require.True(t, ok)
	tgt.addr, _ = lookup(t.Context(), path, tgt.url, true)
	pr := newProber(poolOf(t, certSrv.Certificate()))
	return pr.fetch(t.Context(), path, tgt, C.ProxylessProbeStrategyQUICStep)
}

func TestQUICStepMovesAfterTheHandshake(t *testing.T) {
	proxied := listenTap(t, false)
	attempt, directConn := fetchStep(t, proxied, false, 10_000)
	assert.GreaterOrEqual(t, attempt.TTFBMs, int(quicStepSettle.Milliseconds()), "it waits before the move")
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, attempt.Outcome)
	assert.EqualValues(t, 100_000, attempt.Bytes)

	proxy, direct := proxied.stats(), directConn.stats()
	assert.NotZero(t, proxy.long, "the handshake goes through the proxy")
	assert.Less(t, proxy.received, 50_000, "the download doesn't")
	assert.Eventually(t, func() bool { return proxied.stats().closed }, 2*time.Second, 5*time.Millisecond)
	assert.Zero(t, direct.long, "no handshake packet goes out directly")
	assert.GreaterOrEqual(t, direct.received, 100_000)
	assert.True(t, direct.closed)
}

func TestQUICStepBlockedAfterTheMove(t *testing.T) {
	attempt, direct := fetchStep(t, listenTap(t, false), true, 2000)
	assert.Equal(t, C.ProxylessProbeOutcomeStalled, attempt.Outcome)
	assert.Zero(t, attempt.Bytes)
	assert.NotZero(t, direct.stats().sent, "the request went out directly")
	assert.Zero(t, direct.stats().long, "resent handshake packets included")
}

func TestQUICStepProxyDoesNotAnswer(t *testing.T) {
	attempt, direct := fetchStep(t, listenTap(t, true), false, 700)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeTimeout, attempt.Outcome)
	assert.Zero(t, direct.stats().sent, "nothing goes out directly without a handshake")
}

// lossyConn loses what is sent on it for a while after the first reply, as the
// client's last handshake packet is.
type lossyConn struct {
	*tapConn
	loss    time.Duration
	replied atomic.Int64
}

func (c *lossyConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, from, err := c.tapConn.ReadFrom(p)
	c.replied.CompareAndSwap(0, time.Now().UnixNano())
	return n, from, err
}

func (c *lossyConn) WriteTo(p []byte, to net.Addr) (int, error) {
	if at := c.replied.Load(); at != 0 && time.Since(time.Unix(0, at)) < c.loss {
		return len(p), nil
	}
	return c.tapConn.WriteTo(p, to)
}

func TestQUICStepWaitsForTheHandshakeToBeConfirmed(t *testing.T) {
	proxied := &lossyConn{tapConn: listenTap(t, false), loss: 800 * time.Millisecond}
	attempt, _ := fetchStep(t, proxied, false, 10_000)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, attempt.Outcome)

	proxied = &lossyConn{tapConn: listenTap(t, false), loss: time.Hour}
	attempt, direct := fetchStep(t, proxied, false, 1500)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeTimeout, attempt.Outcome)
	assert.Zero(t, direct.stats().sent)
}

func TestQUICStepRejectedBeforeTheMove(t *testing.T) {
	// The client's side of the handshake is done before the server sees that it
	// sent no certificate.
	attempt, direct := fetchStepWithAuth(t, listenTap(t, false), false, 5000, tls.RequireAnyClientCert)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeReset, attempt.Outcome)
	assert.Zero(t, direct.stats().sent)
}

func TestQUICStepClosedWhileSettling(t *testing.T) {
	certSrv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certSrv.Close)
	ln, err := quic.ListenAddr("127.0.0.1:0", http3.ConfigureTLSConfig(&tls.Config{Certificates: certSrv.TLS.Certificates}), nil)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept(context.Background())
		if err != nil {
			return
		}
		<-conn.HandshakeComplete()
		time.Sleep(quicStepSettle / 2)
		_ = conn.CloseWithError(0, "")
	}()
	attempt, direct := fetchStepFrom(t, ln.Addr().(*net.UDPAddr).Port, certSrv, listenTap(t, false), false, 5000)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeFailed, attempt.Outcome, "it never got to the direct path")
	assert.Zero(t, direct.stats().sent)
}

func TestAwaitMoveNoticesAConnectionThatEndedAsItSettled(t *testing.T) {
	confirmed := make(chan struct{})
	close(confirmed)
	settle := func() <-chan time.Time {
		settled := make(chan time.Time, 1)
		settled <- time.Time{}
		return settled
	}
	assert.Empty(t, awaitMove(t.Context(), t.Context(), confirmed, settle))
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	// A select picks at random among what is ready.
	for range 100 {
		require.Equal(t, C.ProxylessProbeOutcomeHandshakeFailed, awaitMove(t.Context(), ended, confirmed, settle))
		require.Equal(t, C.ProxylessProbeOutcomeHandshakeTimeout, awaitMove(ended, t.Context(), confirmed, settle))
	}
}

// blockedConn blocks its writes until it is closed, as a socket whose buffer
// stays full does.
type blockedConn struct {
	net.PacketConn
	once   sync.Once
	closed chan struct{}
}

func (c *blockedConn) WriteTo([]byte, net.Addr) (int, error) {
	<-c.closed
	return 0, net.ErrClosed
}

func (c *blockedConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.PacketConn.Close()
}

func TestQUICStepStopsAtItsTimeoutDespiteABlockedDirectSocket(t *testing.T) {
	port, certSrv := newH3Server(t, hello)
	path := &directPath{
		proxied: func() (net.PacketConn, error) { return listenTap(t, false), nil },
		wrapDirect: func(conn net.PacketConn) net.PacketConn {
			blocked := &blockedConn{PacketConn: conn, closed: make(chan struct{})}
			// Ends the test if the fetch waits for the write instead.
			timer := time.AfterFunc(8*time.Second, func() { _ = blocked.Close() })
			t.Cleanup(func() { timer.Stop() })
			return blocked
		},
	}
	attempt := fetchStepOver(t, port, certSrv, path, 1500)
	assert.Equal(t, C.ProxylessProbeOutcomeStalled, attempt.Outcome)
	assert.Less(t, attempt.DurationMs, 5000)
}

func TestQUICStepWithoutADirectSocketDoesNotWaitForTheProxy(t *testing.T) {
	proxied := &stuckConn{tapConn: listenTap(t, false), released: make(chan struct{})}
	release := sync.OnceFunc(func() { close(proxied.released) })
	defer release()
	defer time.AfterFunc(5*time.Second, release).Stop()
	path := &directPath{
		proxied: func() (net.PacketConn, error) { return proxied, nil },
		dialErr: errors.New("no socket"),
	}
	port, certSrv := newH3Server(t, hello)
	attempt := fetchStepOver(t, port, certSrv, path, 5000)
	assert.Equal(t, C.ProxylessProbeOutcomeConnectFailed, attempt.Outcome)
	assert.Less(t, attempt.DurationMs, 3000)
}

// stuckConn blocks its writes and its close until it is released, as a proxy
// whose shared connection is congested can.
type stuckConn struct {
	*tapConn
	released chan struct{}
}

func (c *stuckConn) WriteTo([]byte, net.Addr) (int, error) {
	<-c.released
	return 0, net.ErrClosed
}

func (c *stuckConn) Close() error {
	<-c.released
	return c.tapConn.Close()
}

func TestQUICStepStopsAtItsTimeoutDespiteAStuckProxy(t *testing.T) {
	proxied := &stuckConn{tapConn: listenTap(t, false), released: make(chan struct{})}
	// Ends the test if the fetch waits for the proxy instead.
	release := sync.OnceFunc(func() { close(proxied.released) })
	defer release()
	defer time.AfterFunc(5*time.Second, release).Stop()
	attempt, _ := fetchStep(t, proxied, false, 500)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeTimeout, attempt.Outcome)
	assert.Less(t, attempt.DurationMs, 3000)
}

func TestStepConnNeverWaitsForAStuckProxy(t *testing.T) {
	proxied := &stuckConn{tapConn: listenTap(t, false), released: make(chan struct{})}
	defer close(proxied.released)
	c := newStepConn(proxied, listenTap(t, false), proxied.LocalAddr())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			_, err := c.WriteTo([]byte{0x40}, proxied.LocalAddr())
			assert.NoError(t, err)
		}
		c.move()
		assert.NoError(t, c.Close())
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("it waited for the proxy")
	}
}

func TestQUICStepWithoutAProxy(t *testing.T) {
	path := &directPath{}
	tgt, ok := parseTarget("https://127.0.0.1:1/a", C.ProxylessProbe{Network: C.ProxylessProbeNetworkQUIC, Bytes: 1})
	require.True(t, ok)
	tgt.addr, _ = lookup(t.Context(), path, tgt.url, true)
	pr := newProber(nil)
	attempt := pr.fetch(t.Context(), path, tgt, C.ProxylessProbeStrategyQUICStep)
	assert.Equal(t, C.ProxylessProbeOutcomeUnsupported, attempt.Outcome)
	assert.Empty(t, path.dials(), "no direct socket is opened")
}

func TestStepConnDropsHandshakePacketsOnceMoved(t *testing.T) {
	peer := listenTap(t, false)
	proxied, direct := listenTap(t, false), listenTap(t, false)
	c := newStepConn(proxied, direct, peer.LocalAddr())
	defer c.Close()
	for _, first := range []byte{0xc0, 0x40} {
		_, err := c.WriteTo([]byte{first}, peer.LocalAddr())
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return proxied.stats().sent == 2 }, 2*time.Second, 5*time.Millisecond)
	c.move()
	assert.Eventually(t, func() bool { return proxied.stats().closed }, 2*time.Second, 5*time.Millisecond, "left open, its silence would count against the proxy")
	assert.False(t, direct.stats().closed)
	for _, first := range []byte{0xc0, 0x40} {
		n, err := c.WriteTo([]byte{first}, peer.LocalAddr())
		require.NoError(t, err)
		assert.Equal(t, 1, n)
	}
	assert.Equal(t, 2, proxied.stats().sent)
	assert.Equal(t, 1, direct.stats().sent)
	assert.Zero(t, direct.stats().long)

	require.NoError(t, c.SetReadDeadline(time.Now()))
	_, _, err := c.ReadFrom(make([]byte, 1))
	assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NoError(t, c.SetReadDeadline(time.Time{}))
	_, err = peer.WriteTo([]byte("hi"), direct.LocalAddr())
	require.NoError(t, err)
	buf := make([]byte, 8)
	n, from, err := c.ReadFrom(buf)
	require.NoError(t, err)
	assert.Equal(t, "hi", string(buf[:n]))
	assert.Equal(t, peer.LocalAddr(), from)
	require.NoError(t, c.Close())
	_, _, err = c.ReadFrom(buf)
	assert.ErrorIs(t, err, net.ErrClosed)
}
