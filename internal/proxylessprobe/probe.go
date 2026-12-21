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
	"sync"
	"time"

	C "github.com/getlantern/common"
	M "github.com/sagernet/sing/common/metadata"
)

const (
	defaultTimeout = 15 * time.Second
	maxTimeout     = 60 * time.Second
	// warmUpTimeout bounds the first dial over a path, which runs the
	// smart dialer's strategy search, several tests of up to 5s each.
	warmUpTimeout = 60 * time.Second
	// maxBytes is the server's bound on a probe's download.
	maxBytes = 4 << 20
	// max1xxResponses bounds the informational responses skipped before the
	// final one, as quic-go's HTTP/3 client does.
	max1xxResponses = 5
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
	// warmed is the identity of the last path warmUp succeeded over, or nil.
	warmed any
}

// pathIdentity returns a comparable value that is equal for Paths over the
// same outbound: path's Identity() if it has one, else path itself.
func pathIdentity(path Path) any {
	if p, ok := path.(interface{ Identity() any }); ok {
		return p.Identity()
	}
	return path
}

// run runs p through path and returns its result, or false when p can't be
// run or ctx, rather than p's own timeout, ended it.
func (pr *prober) run(ctx context.Context, path Path, p C.ProxylessProbe) (C.ProxylessProbeResult, bool) {
	result := C.ProxylessProbeResult{Token: p.Token}
	u, err := url.Parse(p.URL)
	if err != nil || u.Hostname() == "" {
		return result, false
	}
	if p.Network == C.ProxylessProbeNetworkTCP && pr.warmed != pathIdentity(path) {
		warmStart := pr.now()
		if err := pr.warmUp(ctx, path, u); err != nil {
			if ctx.Err() != nil {
				return result, false
			}
			result.Outcome = C.ProxylessProbeOutcomeDialFailed
			result.DurationMs = int(pr.now().Sub(warmStart).Milliseconds())
			return result, true
		}
	}
	start := pr.now()
	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	timeout = min(timeout, maxTimeout)
	want := int64(p.Bytes)
	if want <= 0 || want > maxBytes {
		want = maxBytes
	}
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
	outcome string
	bytes   int64
	// firstByte is when the response's first byte, not its body's, arrived, or
	// zero if none did.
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

// warmUp dials u's host through path and, on success, records path as
// warmed, so the path's strategy search runs outside a probe's timeout.
func (pr *prober) warmUp(ctx context.Context, path Path, u *url.URL) error {
	ctx, cancel := context.WithTimeout(ctx, warmUpTimeout)
	defer cancel()
	conn, err := path.DialContext(ctx, "tcp", M.ParseSocksaddrHostPort(u.Hostname(), port(u)))
	if err != nil {
		return fmt.Errorf("warming up the path: %w", err)
	}
	pr.warmed = pathIdentity(path)
	return conn.Close()
}

func (pr *prober) fetchTCP(ctx context.Context, path Path, u *url.URL, want int64) download {
	host := u.Hostname()
	conn, err := path.DialContext(ctx, "tcp", M.ParseSocksaddrHostPort(host, port(u)))
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeDialFailed}
	}
	defer conn.Close()
	// Ending ctx unblocks every read and write on the connection.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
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
	first := &firstByte{now: pr.now}
	resp, err := readFinalResponse(bufio.NewReader(first.reader(tlsConn)), req)
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeStalled, firstByte: first.time()}
	}
	dl := pr.read(resp, want)
	dl.firstByte = first.time()
	// Closing the socket first stops the body's Close draining past want.
	_ = conn.Close()
	_ = resp.Body.Close()
	return dl
}

// firstByte records when a response's first byte arrived. It is safe for
// concurrent use.
type firstByte struct {
	now func() time.Time
	mu  sync.Mutex
	at  time.Time
}

func (f *firstByte) mark() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.at.IsZero() {
		f.at = f.now()
	}
}

// time returns when the first byte arrived, or the zero time if none has.
func (f *firstByte) time() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.at
}

// reader wraps r to mark the first read that returns data.
func (f *firstByte) reader(r io.Reader) io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		n, err := r.Read(p)
		if n > 0 {
			f.mark()
		}
		return n, err
	})
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// readFinalResponse reads the response to req from br, skipping
// informational responses other than 101, and fails after max1xxResponses of
// them.
func readFinalResponse(br *bufio.Reader, req *http.Request) (*http.Response, error) {
	for range max1xxResponses + 1 {
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			return nil, fmt.Errorf("reading response: %w", err)
		}
		if resp.StatusCode < 100 || resp.StatusCode > 199 || resp.StatusCode == http.StatusSwitchingProtocols {
			return resp, nil
		}
	}
	return nil, errors.New("too many informational responses")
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

// read reads a 2xx resp's body up to want bytes. The probe completes at want
// bytes or at an end matching resp's Content-Length; a non-2xx status, an
// error, or any other end stalls it.
func (pr *prober) read(resp *http.Response, want int64) download {
	dl := download{outcome: C.ProxylessProbeOutcomeStalled}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return dl
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf[:min(int64(len(buf)), want-dl.bytes)])
		dl.bytes += int64(n)
		if dl.bytes >= want {
			dl.outcome = C.ProxylessProbeOutcomeCompleted
			return dl
		}
		if errors.Is(err, io.EOF) {
			if resp.ContentLength >= 0 && dl.bytes == resp.ContentLength {
				dl.outcome = C.ProxylessProbeOutcomeCompleted
			}
			return dl
		}
		if err != nil {
			return dl
		}
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
