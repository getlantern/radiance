package proxylessprobe

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	C "github.com/getlantern/common"
	"github.com/getlantern/lantern-box/protocol/outline"
)

const (
	defaultTimeout = 15 * time.Second
	maxTimeout     = 60 * time.Second
	defaultGap     = 20 * time.Second
	maxGap         = 5 * time.Minute
	lookupTimeout  = 10 * time.Second
	// maxBytes is the server's bound on a fetch's download.
	maxBytes = 4 << 20
	// maxStrategies is the server's bound on a probe's strategies.
	maxStrategies = 8
	// max1xxResponses bounds the informational responses skipped before the
	// final one, as quic-go's HTTP/3 client does.
	max1xxResponses = 5
)

// Path reaches the internet directly, outside the tunnel's proxies, except
// where a method says otherwise.
type Path interface {
	// DialStrategy and ListenPacketStrategy use strategy and nothing else.
	// They return outline.ErrUnsupportedStrategy for one they can't run.
	DialStrategy(ctx context.Context, strategy string, destination netip.AddrPort) (net.Conn, error)
	ListenPacketStrategy(ctx context.Context, strategy string, destination netip.AddrPort) (net.PacketConn, error)
	// ListenPacketProxied returns a socket whose packets reach destination
	// through one of the tunnel's working proxies. It returns
	// outline.ErrUnsupportedStrategy when none carries UDP.
	ListenPacketProxied(ctx context.Context, destination netip.AddrPort) (net.PacketConn, error)
	// LookupIPv4 doesn't trust a censor's resolver with a host that may be
	// blocked. It returns outline.ErrNoEncryptedResolver when it has no resolver
	// to ask.
	LookupIPv4(ctx context.Context, host string, mayBeBlocked bool) ([]netip.Addr, error)
	// Network identifies the network the device is on, or is "" while that
	// isn't known. It changes when the device moves to another one.
	Network() string
}

// prober runs one probe. rootCAs nil means the system roots.
type prober struct {
	rootCAs *x509.CertPool
	now     func() time.Time
	// wait waits out the gap between two fetches, reporting false when ctx
	// ends first. nil sleeps.
	wait func(ctx context.Context, gap time.Duration) bool
	// shuffle orders the strategies in place; nil is random.
	shuffle func([]string)
}

// pathIdentity returns a comparable value that is equal for Paths over the
// same outbound: path's Identity() if it has one, else path itself.
func pathIdentity(path Path) any {
	if p, ok := path.(interface{ Identity() any }); ok {
		return p.Identity()
	}
	return path
}

// target is one asset to fetch, at one address.
type target struct {
	url     *url.URL
	addr    netip.AddrPort
	network string
	want    int64
	timeout time.Duration
}

// run runs p's control and strategies through path and returns the result. It
// returns false when p can't be run, when ctx ended it, or when stop, checked
// before and after every fetch, reports true. Even then, the result has an
// attempt for every strategy that started.
func (pr *prober) run(ctx context.Context, path Path, p C.ProxylessProbe, stop func() bool) (C.ProxylessProbeResult, bool) {
	result := C.ProxylessProbeResult{Token: p.Token}
	site, siteOK := parseTarget(p.URL, p)
	addressURL, addressOK := addressHostURL(p.AddressHost, site.url)
	control, controlOK := parseTarget(p.ControlURL, p)
	control.network = cmp.Or(p.ControlNetwork, p.Network)
	if !siteOK || !addressOK || !controlOK || !knownNetwork(site.network) || !knownNetwork(control.network) ||
		len(p.Strategies) == 0 || len(p.Strategies) > maxStrategies {
		return result, false
	}
	gap := time.Duration(p.GapMs) * time.Millisecond
	if gap <= 0 {
		gap = defaultGap
	}
	gap = min(gap, maxGap)
	ended := func() bool { return ctx.Err() != nil || stop() }

	fetchControl := func() (string, bool) {
		if !control.addr.IsValid() {
			var err error
			if control.addr, err = lookup(ctx, path, control.url, false); errors.Is(err, outline.ErrNoEncryptedResolver) {
				return "", false
			}
		}
		if ended() {
			return "", false
		}
		attempt := pr.fetch(ctx, path, control, C.ProxylessProbeStrategyPlain)
		return attempt.Outcome, attempt.Outcome != "" && !ended()
	}
	var ok bool
	if result.ControlBefore, ok = fetchControl(); !ok {
		return result, false
	}
	if result.ControlBefore != C.ProxylessProbeOutcomeCompleted {
		return result, true
	}
	var err error
	if site.addr, err = lookup(ctx, path, cmp.Or(addressURL, site.url), true); errors.Is(err, outline.ErrNoEncryptedResolver) {
		return result, false
	}
	if site.addr.IsValid() {
		result.SiteIP = site.addr.Addr().String()
	}
	for _, strategy := range pr.order(p.Strategies) {
		// A site that doesn't resolve sends nothing to space out.
		if site.addr.IsValid() && !pr.sleep(ctx, gap) || ended() {
			return result, false
		}
		attempt := pr.fetch(ctx, path, site, strategy)
		result.Attempts = append(result.Attempts, attempt)
		if attempt.Outcome == "" || ended() {
			return result, false
		}
	}
	if !pr.sleep(ctx, gap) {
		return result, false
	}
	result.ControlAfter, ok = fetchControl()
	return result, ok
}

func knownNetwork(network string) bool {
	return network == C.ProxylessProbeNetworkTCP || network == C.ProxylessProbeNetworkQUIC
}

// order returns strategies in a random order with the plain one last. A
// censor may block an address for a while after it sees a fetch it wants to
// block, which would fail the fetches that follow.
func (pr *prober) order(strategies []string) []string {
	out := slices.Clone(strategies)
	if pr.shuffle != nil {
		pr.shuffle(out)
	} else {
		rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	}
	slices.SortStableFunc(out, func(a, b string) int { return cmp.Compare(isPlain(a), isPlain(b)) })
	return out
}

func isPlain(strategy string) int {
	if strategy == C.ProxylessProbeStrategyPlain {
		return 1
	}
	return 0
}

// sleep waits for gap plus up to half of it, so fetches aren't evenly spaced.
func (pr *prober) sleep(ctx context.Context, gap time.Duration) bool {
	if pr.wait != nil {
		return pr.wait(ctx, gap)
	}
	return sleep(ctx, gap+rand.N(gap/2+1))
}

func parseTarget(rawURL string, p C.ProxylessProbe) (target, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return target{}, false
	}
	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	want := int64(p.Bytes)
	if want <= 0 || want > maxBytes {
		want = maxBytes
	}
	return target{url: u, network: p.Network, want: want, timeout: min(timeout, maxTimeout)}, true
}

// addressHostURL returns site with host in place of its own, for lookup, or
// nil when host is empty. It reports false when host isn't a bare host.
func addressHostURL(host string, site *url.URL) (*url.URL, bool) {
	if host == "" {
		return nil, true
	}
	if site == nil {
		return nil, false
	}
	u, err := url.Parse(site.Scheme + "://" + host)
	if err != nil || u.Host != host || u.Hostname() != host {
		return nil, false
	}
	if p := site.Port(); p != "" {
		u.Host = net.JoinHostPort(host, p)
	}
	return u, true
}

// lookup returns u's address, which is valid only if the error is nil.
func lookup(ctx context.Context, path Path, u *url.URL, mayBeBlocked bool) (netip.AddrPort, error) {
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil {
		return netip.AddrPortFrom(addr.Unmap(), port(u)), nil
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	addrs, err := path.LookupIPv4(ctx, u.Hostname(), mayBeBlocked)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("looking up %q: %w", u.Hostname(), err)
	}
	if len(addrs) == 0 {
		return netip.AddrPort{}, fmt.Errorf("%q has no IPv4 address", u.Hostname())
	}
	return netip.AddrPortFrom(addrs[0], port(u)), nil
}

// fetch fetches t with strategy. The attempt has no outcome when t's network
// can't be fetched over.
func (pr *prober) fetch(ctx context.Context, path Path, t target, strategy string) C.ProxylessProbeAttempt {
	attempt := C.ProxylessProbeAttempt{Strategy: strategy}
	if !t.addr.IsValid() {
		attempt.Outcome = C.ProxylessProbeOutcomeDNSFailed
		return attempt
	}
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	start := pr.now()
	var dl download
	switch t.network {
	case C.ProxylessProbeNetworkTCP:
		dl = pr.fetchTCP(ctx, path, t, strategy)
	case C.ProxylessProbeNetworkQUIC:
		dl = pr.fetchQUIC(ctx, path, t, strategy)
	}
	attempt.Outcome = dl.outcome
	attempt.Bytes = dl.bytes
	if !dl.firstByte.IsZero() {
		attempt.TTFBMs = int(dl.firstByte.Sub(start).Milliseconds())
	}
	attempt.DurationMs = int(pr.now().Sub(start).Milliseconds())
	return attempt
}

type download struct {
	outcome string
	bytes   int64
	// firstByte is when the response's first byte, not its body's, arrived, or
	// zero if none did.
	firstByte time.Time
}

func openOutcome(err error) string {
	if errors.Is(err, outline.ErrUnsupportedStrategy) {
		return C.ProxylessProbeOutcomeUnsupported
	}
	return C.ProxylessProbeOutcomeConnectFailed
}

func tlsHandshakeOutcome(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil, isTimeout(err):
		return C.ProxylessProbeOutcomeHandshakeTimeout
	case isReset(err):
		return C.ProxylessProbeOutcomeHandshakeReset
	}
	return C.ProxylessProbeOutcomeHandshakeFailed
}

// isReset reports whether the other end, or something posing as it, closed
// the connection.
func isReset(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	const wsaeConnAborted, wsaeConnReset = 10053, 10054
	var errno syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &errno) && (errno == wsaeConnAborted || errno == wsaeConnReset)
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

func (pr *prober) fetchTCP(ctx context.Context, path Path, t target, strategy string) download {
	conn, err := path.DialStrategy(ctx, strategy, t.addr)
	if err != nil {
		return download{outcome: openOutcome(err)}
	}
	defer conn.Close()
	// Ending ctx unblocks every read and write on the connection.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	tlsConn := tls.Client(conn, pr.tlsConfig(t.url.Hostname(), "http/1.1"))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return download{outcome: tlsHandshakeOutcome(ctx, err)}
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = tlsConn.SetDeadline(deadline)
	}
	req, err := newRequest(ctx, t.url)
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
	dl := read(resp, t.want)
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

// read reads a 2xx resp's body up to want bytes. The fetch completes at want
// bytes or at the body's end; a body cut short stalls it.
func read(resp *http.Response, want int64) download {
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return download{outcome: C.ProxylessProbeOutcomeBadStatus}
	}
	dl := download{outcome: C.ProxylessProbeOutcomeStalled}
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf[:min(int64(len(buf)), want-dl.bytes)])
		dl.bytes += int64(n)
		if dl.bytes >= want {
			dl.outcome = C.ProxylessProbeOutcomeCompleted
			return dl
		}
		if errors.Is(err, io.EOF) {
			if endsCleanly(resp, dl.bytes) {
				dl.outcome = C.ProxylessProbeOutcomeCompleted
			}
			return dl
		}
		if err != nil {
			return dl
		}
	}
}

// endsCleanly reports whether an EOF after n bytes is the end of resp's body.
// A body with neither a length nor framing of its own ends when the
// connection closes, which a censor can cause too.
func endsCleanly(resp *http.Response, n int64) bool {
	if resp.ContentLength >= 0 {
		return n == resp.ContentLength
	}
	return resp.ProtoMajor >= 3 || slices.Contains(resp.TransferEncoding, "chunked")
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
