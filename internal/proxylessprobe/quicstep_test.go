//go:build !ios

package proxylessprobe

import (
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	C "github.com/getlantern/common"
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
func fetchStep(t *testing.T, proxied *tapConn, dropDirect bool, timeoutMs int) (C.ProxylessProbeAttempt, *tapConn) {
	t.Helper()
	port, certSrv := newH3Server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 200_000)))
	})
	var direct *tapConn
	path := &directPath{
		proxied: func() (net.PacketConn, error) { return proxied, nil },
		wrapDirect: func(conn net.PacketConn) net.PacketConn {
			direct = &tapConn{PacketConn: conn, drop: dropDirect}
			return direct
		},
	}
	tgt, ok := parseTarget("https://127.0.0.1:"+strconv.Itoa(port)+"/a",
		C.ProxylessProbe{Network: C.ProxylessProbeNetworkQUIC, Bytes: 100_000, TimeoutMs: timeoutMs})
	require.True(t, ok)
	tgt.addr, _ = lookup(t.Context(), path, tgt.url, true)
	pr := newProber(poolOf(t, certSrv.Certificate()))
	attempt := pr.fetch(t.Context(), path, tgt, C.ProxylessProbeStrategyQUICStep)
	require.NotNil(t, direct)
	return attempt, direct
}

func TestQUICStepMovesAfterTheHandshake(t *testing.T) {
	proxied := listenTap(t, false)
	attempt, directConn := fetchStep(t, proxied, false, 10_000)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, attempt.Outcome)
	assert.EqualValues(t, 100_000, attempt.Bytes)

	proxy, direct := proxied.stats(), directConn.stats()
	assert.NotZero(t, proxy.long, "the handshake goes through the proxy")
	assert.Less(t, proxy.received, 50_000, "the download doesn't")
	assert.True(t, proxy.closed)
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
	c.move()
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
