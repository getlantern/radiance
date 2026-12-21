package proxylessprobe

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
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
	// firstDialDelay delays the first dial, as a strategy search does.
	firstDialDelay time.Duration
	// onDial, if set, runs before each dial and can fail it.
	onDial func() error
}

func (d *directPath) DialContext(ctx context.Context, network string, dest M.Socksaddr) (net.Conn, error) {
	if d.dials.Add(1) == 1 && d.firstDialDelay > 0 {
		if !sleep(ctx, d.firstDialDelay) {
			return nil, ctx.Err()
		}
	}
	if d.onDial != nil {
		if err := d.onDial(); err != nil {
			return nil, err
		}
	}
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
		w.Header().Set("Content-Length", "100000")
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
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome, "a whole asset smaller than bytes completes at its declared end")
	assert.EqualValues(t, 100_000, result.Bytes)

	result, ok = pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/asset.js", C.ProxylessProbeNetworkTCP, 0, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.EqualValues(t, 100_000, result.Bytes, "bytes 0 means the whole body, up to the 4 MiB bound")
}

func TestTCPProbeNotCompleted(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/forbidden":
			w.Header().Set("Content-Length", "9")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("forbidden"))
		case "/short":
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n" + strings.Repeat("x", 500))
			_ = rw.Flush()
			_ = conn.Close()
		case "/unsized":
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n" + strings.Repeat("x", 500))
			_ = rw.Flush()
			_ = conn.Close()
		}
	})
	pr := &prober{rootCAs: pool, now: time.Now}
	for path, why := range map[string]string{
		"/redirect":  "a 3xx isn't the asset",
		"/forbidden": "nor is a 403",
		"/short":     "a body ending before its Content-Length",
		"/unsized":   "a body ending early with no length to say it is whole",
	} {
		result, ok := pr.run(t.Context(), &directPath{}, probeFor(srv.URL+path, C.ProxylessProbeNetworkTCP, 4096, 5000))
		require.True(t, ok, path)
		assert.Equal(t, C.ProxylessProbeOutcomeStalled, result.Outcome, why)
	}
}

func TestTCPProbeWarmsUpThePath(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "5")
		_, _ = w.Write([]byte("hello"))
	})
	pr := &prober{rootCAs: pool, now: time.Now}
	path := &directPath{firstDialDelay: 500 * time.Millisecond}

	result, ok := pr.run(t.Context(), path, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 5, 300))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome, "the slow first dial runs outside the probe's timeout")
	assert.Less(t, result.DurationMs, 400, "and outside its clock")
	assert.EqualValues(t, 2, path.dials.Load(), "a warm-up dial, then the probe's")

	_, ok = pr.run(t.Context(), path, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 5, 300))
	require.True(t, ok)
	assert.EqualValues(t, 3, path.dials.Load(), "a warmed path isn't warmed again")

	other := &directPath{}
	_, ok = pr.run(t.Context(), other, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 5, 300))
	require.True(t, ok)
	assert.EqualValues(t, 2, other.dials.Load(), "a new path is")

	result, ok = (&prober{now: time.Now}).run(t.Context(), &directPath{dialErr: errors.New("no strategy works")}, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 5, 300))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeDialFailed, result.Outcome, "a failed warm-up is a failed dial")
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

func TestRunnerRequeuesAProbeFailedByTeardown(t *testing.T) {
	store := NewStore()
	var gone atomic.Bool
	path := &directPath{}
	path.onDial = func() error {
		gone.Store(true)
		return errors.New("outbound closed")
	}
	r := &Runner{
		Store:     store,
		Path:      func() (Path, bool) { return path, !gone.Load() },
		jitter:    func() time.Duration { return 0 },
		pathRetry: time.Hour,
		prober:    prober{now: time.Now},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	store.Add([]C.ProxylessProbe{probeFor("https://example.com/a", C.ProxylessProbeNetworkTCP, 5, 1000)}, time.Now())

	require.Eventually(t, func() bool { return path.dials.Load() == 1 && len(pendingTokens(store)) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Empty(t, store.Results(time.Now()), "a failure over a path that went away says nothing about it")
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
	// The warm-up dial, then the probe's, which hangs in its handshake.
	require.Eventually(t, func() bool { return path.dials.Load() == 2 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done
	assert.Equal(t, []string{"tok"}, pendingTokens(store), "the interrupted probe runs again on the next connect")
	assert.Empty(t, store.Results(time.Now()))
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

func TestTCPProbeEndsWithItsContext(t *testing.T) {
	for name, raw := range map[string]string{
		"after headers": "HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n",
		"mid-body":      "HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n" + strings.Repeat("x", 100),
	} {
		t.Run(name, func(t *testing.T) {
			srv, pool := newTLSServer(t, hijacked(t, raw, true))
			pr := &prober{rootCAs: pool, now: time.Now}
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(300*time.Millisecond, cancel)
			start := time.Now()
			_, ok := pr.run(ctx, &directPath{}, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 1000, 30_000))
			assert.False(t, ok)
			assert.Less(t, time.Since(start), 3*time.Second, "a disconnect ends the probe promptly")
		})
	}
}

func TestTCPProbeDoesNotDrainPastWant(t *testing.T) {
	// Chunked, so closing the body before the socket would read it to its end.
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		chunk := []byte(strings.Repeat("x", 32<<10))
		for range 128 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	pr := &prober{rootCAs: pool, now: time.Now}
	start := time.Now()
	result, ok := pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 64<<10, 10_000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.Less(t, time.Since(start), time.Second, "the probe returns without reading the rest of the body")
}

func TestTCPProbeSkipsInformationalResponses(t *testing.T) {
	srv, pool := newTLSServer(t, hijacked(t, "HTTP/1.1 103 Early Hints\r\nLink: </a.css>; rel=preload\r\n\r\n"+
		"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello", false))
	pr := &prober{rootCAs: pool, now: time.Now}
	result, ok := pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 5, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.EqualValues(t, 5, result.Bytes)

	srv, pool = newTLSServer(t, hijacked(t, strings.Repeat("HTTP/1.1 103 Early Hints\r\n\r\n", max1xxResponses+1)+
		"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello", false))
	pr = &prober{rootCAs: pool, now: time.Now}
	result, ok = pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 5, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeStalled, result.Outcome, "only so many")
}

func TestTCPProbeChunkedBodyOfExactlyWant(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
		w.(http.Flusher).Flush()
	})
	pr := &prober{rootCAs: pool, now: time.Now}
	result, ok := pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/a", C.ProxylessProbeNetworkTCP, 1000, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
}

// eofWithData returns all its data with io.EOF in one read.
type eofWithData struct{ data []byte }

func (e *eofWithData) Read(p []byte) (int, error) {
	n := copy(p, e.data)
	e.data = e.data[n:]
	return n, io.EOF
}

func TestReadCountsBytesReturnedWithEOF(t *testing.T) {
	pr := &prober{now: time.Now}
	resp := &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: io.NopCloser(&eofWithData{data: make([]byte, 100)})}
	dl := pr.read(resp, 100)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, dl.outcome, "want bytes arriving with EOF complete the probe")
	assert.EqualValues(t, 100, dl.bytes)
}

func TestRunnersDoNotOverlap(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	store := NewStore()
	release := make(chan struct{})
	slow := &directPath{}
	slow.onDial = func() error {
		if slow.dials.Load() == 2 {
			<-release
		}
		return nil
	}
	newRunner := func(path Path) *Runner {
		return &Runner{Store: store, Path: func() (Path, bool) { return path, true }, jitter: func() time.Duration { return 0 }, prober: prober{now: time.Now}}
	}
	store.Add([]C.ProxylessProbe{probeFor("https://"+ln.Addr().String()+"/a", C.ProxylessProbeNetworkTCP, 5, 10_000)}, time.Now())

	ctxA, cancelA := context.WithCancel(t.Context())
	doneA := make(chan struct{})
	go func() { newRunner(slow).Run(ctxA); close(doneA) }()
	require.Eventually(t, func() bool { return slow.dials.Load() == 2 }, 5*time.Second, 10*time.Millisecond, "A's probe is in its dial")
	cancelA()

	other := &directPath{}
	ctxB, cancelB := context.WithCancel(t.Context())
	doneB := make(chan struct{})
	go func() { newRunner(other).Run(ctxB); close(doneB) }()
	t.Cleanup(func() { cancelB(); <-doneB })
	time.Sleep(200 * time.Millisecond)
	assert.Zero(t, other.dials.Load(), "B can't take a probe while A's is running")

	close(release)
	<-doneA
	assert.Empty(t, store.Results(time.Now()), "A records nothing for the probe it was stopped in")
	require.Eventually(t, func() bool { return other.dials.Load() > 0 }, 5*time.Second, 10*time.Millisecond, "A put it back, and B runs it")
}

func TestTCPProbeTTFBIsTheFirstResponseByte(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(100 * time.Millisecond)
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\n")
		_ = rw.Flush()
		if r.URL.Path == "/frozen" {
			<-t.Context().Done()
			return
		}
		time.Sleep(400 * time.Millisecond)
		_, _ = rw.WriteString("hello")
		_ = rw.Flush()
	})
	pr := &prober{rootCAs: pool, now: time.Now}

	result, ok := pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/frozen", C.ProxylessProbeNetworkTCP, 5, 600))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeStalled, result.Outcome)
	assert.GreaterOrEqual(t, result.TTFBMs, 100, "headers before a frozen body still time the first byte")
	assert.Zero(t, result.Bytes)

	result, ok = pr.run(t.Context(), &directPath{}, probeFor(srv.URL+"/delayed", C.ProxylessProbeNetworkTCP, 5, 5000))
	require.True(t, ok)
	assert.Equal(t, C.ProxylessProbeOutcomeCompleted, result.Outcome)
	assert.GreaterOrEqual(t, result.TTFBMs, 100)
	assert.Less(t, result.TTFBMs, 400, "a delayed body doesn't move the first byte")
	assert.GreaterOrEqual(t, result.DurationMs, 500)
}

// capturedPath is a directPath whose tunnel reports self-capture.
type capturedPath struct {
	*directPath
	captured atomic.Bool
}

func (c *capturedPath) SelfCaptured() bool { return c.captured.Load() }

func TestRunnerDiscardsFailuresOnASelfCapturedPath(t *testing.T) {
	srv, pool := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "5")
		_, _ = w.Write([]byte("hello"))
	})
	run := func(t *testing.T, path Path, url string) *Store {
		t.Helper()
		store := NewStore()
		r := &Runner{Store: store, Path: func() (Path, bool) { return path, true }, jitter: func() time.Duration { return 0 },
			prober: prober{rootCAs: pool, now: time.Now}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
		store.Add([]C.ProxylessProbe{probeFor(url, C.ProxylessProbeNetworkTCP, 5, 2000)}, time.Now())
		require.Eventually(t, func() bool {
			store.mu.Lock()
			defer store.mu.Unlock()
			return len(store.pending) == 0 && store.running == ""
		}, 5*time.Second, 10*time.Millisecond)
		return store
	}

	t.Run("failed on a self-captured path", func(t *testing.T) {
		path := &capturedPath{directPath: &directPath{}}
		path.onDial = func() error {
			path.captured.Store(true)
			return errors.New("blocked")
		}
		store := run(t, path, srv.URL+"/a")
		time.Sleep(50 * time.Millisecond)
		assert.Empty(t, store.Results(time.Now()), "a failure the host may have caused isn't reported")
		assert.Empty(t, pendingTokens(store), "nor run again")
		assert.EqualValues(t, 1, path.dials.Load())
	})
	t.Run("completed on a self-captured path", func(t *testing.T) {
		path := &capturedPath{directPath: &directPath{}}
		path.captured.Store(true)
		store := run(t, path, srv.URL+"/a")
		results := store.Results(time.Now())
		require.Len(t, results, 1, "a success is genuine")
		assert.Equal(t, C.ProxylessProbeOutcomeCompleted, results[0].Outcome)
	})
	t.Run("failed on a clean path", func(t *testing.T) {
		path := &capturedPath{directPath: &directPath{dialErr: errors.New("blocked")}}
		store := run(t, path, srv.URL+"/a")
		results := store.Results(time.Now())
		require.Len(t, results, 1)
		assert.Equal(t, C.ProxylessProbeOutcomeDialFailed, results[0].Outcome)
	})
}
