//go:build !ios

package proxylessprobe

import (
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
	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newH3Server serves handler over HTTP/3 on 127.0.0.1 with httptest's
// certificate, and returns its port and a pool trusting it.
func newH3Server(t *testing.T, handler http.HandlerFunc) (int, *httptest.Server) {
	t.Helper()
	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(certSrv.Close)
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	srv := &http3.Server{
		Handler:   handler,
		TLSConfig: http3.ConfigureTLSConfig(&tls.Config{Certificates: certSrv.TLS.Certificates}),
	}
	go func() { _ = srv.Serve(conn) }()
	t.Cleanup(func() { _ = srv.Close(); _ = conn.Close() })
	return conn.LocalAddr().(*net.UDPAddr).Port, certSrv
}

func TestQUICProbeCompleted(t *testing.T) {
	port, certSrv := newH3Server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 200_000)))
	})
	pr := &prober{rootCAs: poolOf(t, certSrv.Certificate()), now: time.Now}

	result, ok := pr.run(t.Context(), &directPath{}, probeFor("https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 100_000, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.EqualValues(t, 100_000, result.Bytes)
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
	pr := &prober{rootCAs: poolOf(t, certSrv.Certificate()), now: time.Now}

	result, ok := pr.run(t.Context(), &directPath{}, probeFor("https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 100_000, 700))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeStalled, result.Outcome)
	assert.EqualValues(t, 1000, result.Bytes)
}

func TestQUICProbeHandshakeFailed(t *testing.T) {
	port, _ := newH3Server(t, func(http.ResponseWriter, *http.Request) {})
	// No root trusts the server's certificate.
	pr := &prober{rootCAs: x509.NewCertPool(), now: time.Now}

	result, ok := pr.run(t.Context(), &directPath{}, probeFor("https://127.0.0.1:"+strconv.Itoa(port)+"/a", C.ProxylessProbeNetworkQUIC, 10, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeHandshakeFailed, result.Outcome)
}

func TestQUICProbeNoUDPPath(t *testing.T) {
	// A socket that swallows every datagram, as a censor dropping UDP does.
	sink, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { sink.Close() })
	pr := &prober{now: time.Now}

	result, ok := pr.run(t.Context(), &directPath{}, probeFor("https://127.0.0.1:"+strconv.Itoa(sink.LocalAddr().(*net.UDPAddr).Port)+"/a", C.ProxylessProbeNetworkQUIC, 10, 500))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeDialFailed, result.Outcome)
}
