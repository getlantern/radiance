//go:build !ios

package proxylessprobe

import (
	"bytes"
	"compress/gzip"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	C "github.com/getlantern/common"
	"github.com/sagernet/quic-go/http3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newH3Server serves handler over HTTP/3 on 127.0.0.1 with httptest's
// certificate, and returns its port and a pool trusting it.
func newH3Server(t *testing.T, handler http.HandlerFunc) (int, *httptest.Server) {
	t.Helper()
	return newH3ServerWithAuth(t, handler, tls.NoClientCert)
}

func newH3ServerWithAuth(t *testing.T, handler http.HandlerFunc, auth tls.ClientAuthType) (int, *httptest.Server) {
	t.Helper()
	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(certSrv.Close)
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	srv := &http3.Server{
		Handler:   handler,
		TLSConfig: http3.ConfigureTLSConfig(&tls.Config{Certificates: certSrv.TLS.Certificates, ClientAuth: auth}),
	}
	go func() { _ = srv.Serve(conn) }()
	t.Cleanup(func() { _ = srv.Close(); _ = conn.Close() })
	return conn.LocalAddr().(*net.UDPAddr).Port, certSrv
}

func TestQUICProbeCompleted(t *testing.T) {
	port, certSrv := newH3Server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 200_000)))
	})
	pool := poolOf(t, certSrv.Certificate())

	result := fetchOnce(t, pool, &directPath{}, "https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 100_000, 5000)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.EqualValues(t, 100_000, result.Bytes)
}

// Where plain QUIC is blocked, a control over TCP lets the strategies run.
func TestQUICProbeWithTCPControl(t *testing.T) {
	port, certSrv := newH3Server(t, hello)
	tcpSrv, _ := newTLSServer(t, hello)
	pool := poolOf(t, certSrv.Certificate())
	pool.AddCert(tcpSrv.Certificate())
	p := probeFor("https://127.0.0.1:"+strconv.Itoa(port)+"/a", tcpSrv.URL+"/control", "quicprelude:count=1", "")
	p.Network = C.ProxylessProbeNetworkQUIC
	pr := newProber(pool)

	p.ControlNetwork = C.ProxylessProbeNetworkTCP
	result, ok := pr.run(t.Context(), &directPath{}, p, never)
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.ControlBefore)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.ControlAfter)
	require.Len(t, result.Attempts, 2)
	for _, a := range result.Attempts {
		assert.Equal(t, C.ProxylessProbeOutcomeCompleted, a.Outcome, a.Strategy)
	}

	p.ControlNetwork = "udp"
	_, ok = pr.run(t.Context(), &directPath{}, p, never)
	assert.False(t, ok, "a control network it doesn't know")

	p.ControlNetwork, p.TimeoutMs = "", 300
	result, ok = pr.run(t.Context(), &directPath{}, p, never)
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeTimeout, result.ControlBefore, "the control's server has no HTTP/3")
	assert.Empty(t, result.Attempts)
}

func TestQUICProbeStalled(t *testing.T) {
	release := make(chan struct{})
	port, certSrv := newH3Server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
		w.(http.Flusher).Flush()
		<-release
	})
	// Registered after the server, so it runs before the server closes and the
	// handler returns.
	t.Cleanup(func() { close(release) })
	pool := poolOf(t, certSrv.Certificate())

	result := fetchOnce(t, pool, &directPath{}, "https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 100_000, 700)
	assert.Equal(t, C.ProxylessProbeOutcomeStalled, result.Outcome)
	assert.EqualValues(t, 1000, result.Bytes)
}

func TestQUICProbeHandshakeFailed(t *testing.T) {
	port, _ := newH3Server(t, func(http.ResponseWriter, *http.Request) {})
	// No root trusts the server's certificate.
	pool := x509.NewCertPool()

	result := fetchOnce(t, pool, &directPath{}, "https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 10, 5000)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeFailed, result.Outcome)
}

func TestQUICProbeNoUDPPath(t *testing.T) {
	// A socket that swallows every datagram, as a censor dropping UDP does.
	sink, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { sink.Close() })
	var pool *x509.CertPool

	result := fetchOnce(t, pool, &directPath{}, "https://127.0.0.1:"+strconv.Itoa(sink.LocalAddr().(*net.UDPAddr).Port)+"/a", C.ProxylessProbeNetworkQUIC, 10, 500)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeTimeout, result.Outcome)
}

func TestQUICProbeTTFBIsTheFirstResponseByte(t *testing.T) {
	port, certSrv := newH3Server(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.Header().Set("Content-Length", "5")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte("hello"))
	})
	pool := poolOf(t, certSrv.Certificate())

	result := fetchOnce(t, pool, &directPath{}, "https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 5, 5000)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.GreaterOrEqual(t, result.TTFBMs, 100)
	assert.Less(t, result.TTFBMs, 400, "a delayed body doesn't move the first byte")

	result = fetchOnce(t, pool, &directPath{}, "https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 5, 300)
	assert.Equal(t, C.ProxylessProbeOutcomeStalled, result.Outcome)
	assert.GreaterOrEqual(t, result.TTFBMs, 100, "headers before a stalled body still time the first byte")
}

func TestQUICProbeCountsTransferredBytes(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(strings.Repeat("compressible ", 10_000)))
	require.NoError(t, zw.Close())
	port, certSrv := newH3Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(gz.Len()))
		_, _ = w.Write(gz.Bytes())
	})
	pool := poolOf(t, certSrv.Certificate())

	result := fetchOnce(t, pool, &directPath{}, "https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 1<<20, 5000)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome, "a whole gzip body smaller than bytes completes at its Content-Length")
	assert.EqualValues(t, gz.Len(), result.Bytes, "counting the bytes transferred, not the decompressed ones")
}

func TestQUICProbeCompletesAnUnsizedBody(t *testing.T) {
	port, certSrv := newH3Server(t, func(w http.ResponseWriter, _ *http.Request) {
		// Flushing before the handler returns leaves the length undeclared.
		_, _ = w.Write([]byte("hello"))
		w.(http.Flusher).Flush()
	})
	pool := poolOf(t, certSrv.Certificate())

	result := fetchOnce(t, pool, &directPath{}, "https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 100, 5000)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.EqualValues(t, 5, result.Bytes)
}

func TestQUICProbeRunsItsStrategies(t *testing.T) {
	port, certSrv := newH3Server(t, hello)
	url := "https://127.0.0.1:" + strconv.Itoa(port) + "/a"
	p := probeFor(url, url, "", "quicprelude:count=1")
	p.Network = C.ProxylessProbeNetworkQUIC
	path := &directPath{}
	pr := newProber(poolOf(t, certSrv.Certificate()))
	result, ok := pr.run(t.Context(), path, p, never)
	require.True(t, ok)
	assert.Equal(t, []string{"", "quicprelude:count=1", "", ""}, path.dials())
	require.Len(t, result.Attempts, 2)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Attempts[0].Outcome)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Attempts[1].Outcome)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.ControlAfter)
}

// TestQUICProbeSendsChromesInitial checks the probe's Initials aren't
// quic-go's own, whose ClientHello scrambling is an evasion in itself.
func TestQUICProbeSendsChromesInitial(t *testing.T) {
	sink, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { sink.Close() })
	result := fetchOnce(t, nil, &directPath{}, "https://"+sink.LocalAddr().String()+"/a", C.ProxylessProbeNetworkQUIC, 10, 200)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeTimeout, result.Outcome)
	require.NoError(t, sink.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 2048)
	n, _, err := sink.ReadFrom(buf)
	require.NoError(t, err)
	require.Equal(t, 1250, n, "Chrome's Initial size; quic-go's is 1280")
	// After the first byte and the version come the destination connection ID's
	// length and value, then the source's.
	assert.Zero(t, buf[6+int(buf[5])], "Chrome's source connection ID is empty")
}

func TestQUICHandshakeGetsTheWholeTimeout(t *testing.T) {
	t.Parallel()
	sink, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { sink.Close() })
	result := fetchOnce(t, nil, &directPath{}, "https://"+sink.LocalAddr().String()+"/a", C.ProxylessProbeNetworkQUIC, 10, 6000)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeTimeout, result.Outcome)
	assert.GreaterOrEqual(t, result.DurationMs, 5900, "quic-go's default is 5 seconds")
}
