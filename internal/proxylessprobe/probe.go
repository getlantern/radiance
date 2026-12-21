package proxylessprobe

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	C "github.com/getlantern/common"
	M "github.com/sagernet/sing/common/metadata"
)

const (
	defaultTimeout = 15 * time.Second
	maxTimeout     = 60 * time.Second
	// maxBytes is the server's bound on a probe's download.
	maxBytes = 4 << 20
)

// Path is the proxyless path probes run through.
type Path interface {
	DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error)
	ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error)
	// Lookup resolves host the way the tunnel resolves names for UDP
	// destinations. The TCP path resolves names itself.
	Lookup(ctx context.Context, host string) ([]netip.Addr, error)
}

// prober runs one probe. rootCAs nil means the system roots.
type prober struct {
	rootCAs *x509.CertPool
	now     func() time.Time
}

// run runs p through path and returns its result, or false when p can't be
// run or ctx, rather than p's own timeout, ended it.
func (pr *prober) run(ctx context.Context, path Path, p C.ProxylessProbe) (C.ProxylessProbeResult, bool) {
	start := pr.now()
	result := C.ProxylessProbeResult{Token: p.Token}
	u, err := url.Parse(p.URL)
	if err != nil || u.Hostname() == "" {
		return result, false
	}
	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	timeout = min(timeout, maxTimeout)
	want := int64(min(max(p.Bytes, 1), maxBytes))
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var dl download
	switch p.Network {
	case C.ProxylessProbeNetworkTCP:
		dl = pr.fetchTCP(probeCtx, path, u, want)
	case C.ProxylessProbeNetworkQUIC:
		dl = pr.fetchQUIC(probeCtx, path, u, want)
	default:
		return result, false
	}
	if ctx.Err() != nil || dl.outcome == "" {
		return result, false
	}
	result.Outcome = dl.outcome
	result.Bytes = dl.bytes
	if !dl.firstByte.IsZero() {
		result.TTFBMs = int(dl.firstByte.Sub(start).Milliseconds())
	}
	result.DurationMs = int(pr.now().Sub(start).Milliseconds())
	return result, true
}

type download struct {
	outcome   string
	bytes     int64
	firstByte time.Time
}

// handshakeOutcome is the outcome of a probe whose connection failed before
// or during its handshake: running out of time before the handshake ends is
// a failure to reach the site at all.
func handshakeOutcome(ctx context.Context, err error, timedOut func(error) bool) string {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || (timedOut != nil && timedOut(err)) {
		return C.ProxylessProbeOutcomeDialFailed
	}
	return C.ProxylessProbeOutcomeHandshakeFailed
}

func (pr *prober) tlsConfig(host string, nextProto string) *tls.Config {
	return &tls.Config{ServerName: host, NextProtos: []string{nextProto}, RootCAs: pr.rootCAs, MinVersion: tls.VersionTLS12}
}

func port(u *url.URL) uint16 {
	if p, err := strconv.ParseUint(u.Port(), 10, 16); err == nil && p != 0 {
		return uint16(p)
	}
	return 443
}

func (pr *prober) fetchTCP(ctx context.Context, path Path, u *url.URL, want int64) download {
	host := u.Hostname()
	conn, err := path.DialContext(ctx, "tcp", M.ParseSocksaddrHostPort(host, port(u)))
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeDialFailed}
	}
	defer conn.Close()
	tlsConn := tls.Client(conn, pr.tlsConfig(host, "http/1.1"))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return download{outcome: handshakeOutcome(ctx, err, isTimeout)}
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = tlsConn.SetDeadline(deadline)
	}
	req, err := newRequest(ctx, u)
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeStalled}
	}
	if err := req.Write(tlsConn); err != nil {
		return download{outcome: C.ProxylessProbeOutcomeStalled}
	}
	resp, err := http.ReadResponse(bufio.NewReader(tlsConn), req)
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeStalled}
	}
	defer resp.Body.Close()
	return pr.read(resp.Body, want)
}

func newRequest(ctx context.Context, u *url.URL) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Accept", "*/*")
	req.Close = true
	return req, nil
}

// read reads body until want bytes, its end, or an error. Reaching either of
// the first two completes the probe.
func (pr *prober) read(body io.Reader, want int64) download {
	dl := download{outcome: C.ProxylessProbeOutcomeStalled}
	buf := make([]byte, 32<<10)
	for dl.bytes < want {
		n, err := body.Read(buf[:min(int64(len(buf)), want-dl.bytes)])
		if n > 0 {
			if dl.firstByte.IsZero() {
				dl.firstByte = pr.now()
			}
			dl.bytes += int64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return dl
		}
	}
	dl.outcome = C.ProxylessProbeOutcomeCompleted
	return dl
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
