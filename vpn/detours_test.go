package vpn

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"

	rlog "github.com/getlantern/radiance/log"
	"github.com/getlantern/radiance/servers"
)

type countingOutbound struct {
	adapter.Outbound
	dials *atomic.Int32
}

func (o *countingOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	o.dials.Add(1)
	return o.Outbound.DialContext(ctx, network, destination)
}

// connectCounter returns an HTTP proxy outbound tagged tag, and a count of
// the CONNECTs its proxy has seen: what an outbound dialing through it sends.
// Those to testDialTarget are counted in targetDials too.
func connectCounter(t *testing.T, tag string) (O.Outbound, *atomic.Int32) {
	out, dials, _ := connectCounters(t, tag)
	return out, dials
}

// testDialTarget is the destination tests dial through a group, which no
// probe ever dials.
const testDialTarget = "192.0.2.1:443"

func connectCounters(t *testing.T, tag string) (out O.Outbound, dials, targetDials *atomic.Int32) {
	dials, targetDials = new(atomic.Int32), new(atomic.Int32)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			dials.Add(1)
			if r.Host == testDialTarget {
				targetDials.Add(1)
			}
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	addr := proxy.Listener.Addr().(*net.TCPAddr)
	return O.Outbound{Type: C.TypeHTTP, Tag: tag, Options: &O.HTTPOutboundOptions{
		ServerOptions: O.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(addr.Port)},
	}}, dials, targetDials
}

func registerCounting(ctx context.Context, typ string, dials *atomic.Int32) {
	registerWrappedDirect(ctx, typ, func(_ context.Context, ob adapter.Outbound) adapter.Outbound {
		return &countingOutbound{Outbound: ob, dials: dials}
	})
}

func withDetour(t *testing.T, out *O.Outbound, detour string) {
	t.Helper()
	w, ok := out.Options.(O.DialerOptionsWrapper)
	require.True(t, ok, "%s has no dialer options", out.Tag)
	d := w.TakeDialerOptions()
	d.Detour = detour
	w.ReplaceDialerOptions(d)
}

// shapedServer returns a server tagged tag that dials as server does but
// through detour, as a config gives it: with a copy of detour tagged by its
// content.
func shapedServer(t *testing.T, tag string, server, detour O.Outbound) *servers.Server {
	t.Helper()
	withDetour(t, &server, detour.Tag)
	out, detours, err := servers.WithDetours(server, map[string]O.Outbound{detour.Tag: detour})
	require.NoError(t, err)
	return &servers.Server{Tag: tag, Type: server.Type, IsLantern: true, Options: out, Detours: detours}
}

func httpVia(tag, detour string) O.Outbound {
	return O.Outbound{Type: C.TypeHTTP, Tag: tag, Options: &O.HTTPOutboundOptions{
		DialerOptions: O.DialerOptions{Detour: detour},
		ServerOptions: O.ServerOptions{Server: "192.0.2.1", ServerPort: 443},
	}}
}

// A server added to a live tunnel dials through its detour: the detour goes
// in first, so the probe its joining the auto group starts finds it.
// Removing the server removes the detour once its teardown has run.
func TestLiveTunnelAddsAndSweepsServerDetours(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	via, dials := connectCounter(t, "via")
	srv := shapedServer(t, "shaped", httpVia("shaped", ""), via)
	detour := srv.Detours[0]

	require.NoError(t, tun.addOutbounds(servers.ServerList{Servers: []*servers.Server{srv}}))
	_, found := tun.outboundMgr.Outbound(detour.Tag)
	require.True(t, found, "the detour wasn't added")
	require.Eventually(t, func() bool { return dials.Load() > 0 }, 10*time.Second, 50*time.Millisecond,
		"the server never dialed through its detour")

	require.NoError(t, tun.removeOutbounds([]string{"shaped"}))
	require.Eventually(t, func() bool {
		tun.outboundMu.Lock()
		defer tun.outboundMu.Unlock()
		tun.sweepDetoursLocked()
		_, found := tun.outboundMgr.Outbound(detour.Tag)
		return !found
	}, 10*time.Second, 50*time.Millisecond, "the detour outlived its server")
	assert.NotContains(t, tun.detourTags, detour.Tag)
}

// The sweep never removes a detour something still dials through.
func TestSweepKeepsDetoursInUse(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	srv := shapedServer(t, "shaped", httpVia("shaped", ""),
		O.Outbound{Type: C.TypeDirect, Tag: "via", Options: &O.DirectOutboundOptions{}})
	detour := srv.Detours[0]
	require.NoError(t, tun.addOutbounds(servers.ServerList{Servers: []*servers.Server{srv}}))
	tun.outboundMu.Lock()
	tun.sweepDetoursLocked()
	tun.outboundMu.Unlock()
	_, found := tun.outboundMgr.Outbound(detour.Tag)
	assert.True(t, found)
}

// A server whose detour can't be built isn't loaded, rather than loaded
// without it.
func TestServerWithBrokenDetourIsNotLoaded(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	// Tagged by its content, so it passes the checks, but no outbound builds
	// from it.
	srv := shapedServer(t, "shaped", httpVia("shaped", ""), O.Outbound{Type: C.TypeShadowsocks, Tag: "via",
		Options: &O.ShadowsocksOutboundOptions{Method: "no-such-method", ServerOptions: O.ServerOptions{Server: "192.0.2.1", ServerPort: 443}}})
	assert.Error(t, tun.addOutbounds(servers.ServerList{Servers: []*servers.Server{srv}}))
	_, found := tun.outboundMgr.Outbound("shaped")
	assert.False(t, found)
}

// The non-selectable reconcile keeps an outbound that something still dials
// through, and removes it once nothing does: sing-box drops a tag before it
// refuses to remove one with dependents.
func TestNonSelectableReconcileKeepsDependedOn(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	ns := O.Outbound{Type: C.TypeDirect, Tag: "infra", Options: &O.DirectOutboundOptions{}}
	require.NoError(t, tun.updateNonSelectableOutbounds(servers.ServerList{Servers: []*servers.Server{{Tag: ns.Tag, Type: ns.Type, Options: ns}}}))
	srv := &servers.Server{Tag: "user", Type: C.TypeHTTP, Options: httpVia("user", "infra")}
	require.NoError(t, tun.addOutbounds(servers.ServerList{Servers: []*servers.Server{srv}}))

	require.NoError(t, tun.updateNonSelectableOutbounds(servers.ServerList{}))
	_, found := tun.outboundMgr.Outbound("infra")
	assert.True(t, found, "removed while a server dials through it")
	assert.Contains(t, tun.nonSelectableTags, "infra", "no longer tracked, so never removed")

	require.NoError(t, tun.removeOutbounds([]string{"user"}))
	require.Eventually(t, func() bool {
		_ = tun.updateNonSelectableOutbounds(servers.ServerList{})
		_, found := tun.outboundMgr.Outbound("infra")
		return !found
	}, 10*time.Second, 50*time.Millisecond)
}

// Offline, a server is probed through its detour: the box gets the detours
// the probed servers reach, and no others, so neither a missing detour nor
// an unrelated one costs the run. A detour may be another probed server.
func TestRunOfflineURLTestsBuildsDetours(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)
	serverPort := freePort(t)
	serverCtx, cancelServer := context.WithCancel(box.Context(context.Background()))
	t.Cleanup(cancelServer)
	serverOpts := loadBoxOptions(t, serverCtx, "testdata/http_server.json")
	setListenPort(t, &serverOpts.Inbounds[0], serverPort)
	server := startBox(t, serverCtx, serverOpts)
	t.Cleanup(func() { assert.NoError(t, server.Close()) })

	ctx, cancel := context.WithCancel(box.Context(t.Context()))
	defer cancel()
	var dials atomic.Int32
	registerCounting(ctx, "counting-direct", &dials)
	httpOut := findOutbound(loadBoxOptions(t, ctx, "testdata/boxopts.json").Outbounds, "http-out")
	require.NotNil(t, httpOut)
	setServerPort(t, httpOut, serverPort)
	withDetour(t, httpOut, "via")
	stranded := httpVia("stranded", "absent")
	chained := httpVia("chained", "http-out")

	pool := []O.Outbound{
		{Type: "counting-direct", Tag: "via", Options: &O.DirectOutboundOptions{}},
		// Building this would fail the box: no such type is registered.
		{Type: "unregistered-type", Tag: "unused", Options: &O.DirectOutboundOptions{}},
	}
	urls := map[string]string{"http-out": target.URL}
	results, err := NewVPNClient(t.TempDir(), rlog.NoOpLogger(), nil).RunOfflineURLTests(ctx, "",
		[]O.Outbound{*httpOut, stranded, chained}, pool, urls, nil)
	require.NoError(t, err)
	assert.Contains(t, results, "http-out")
	assert.NotContains(t, results, "via", "a detour is dialed through, not probed")
	assert.NotContains(t, results, "stranded", "an outbound whose detour is missing is dropped")
	assert.Positive(t, dials.Load(), "the probe didn't dial through the detour")
}

func TestDetoursFor(t *testing.T) {
	tags := func(os []O.Outbound) []string {
		var ts []string
		for _, o := range os {
			ts = append(ts, o.Tag)
		}
		return ts
	}
	pool := []O.Outbound{httpVia("g1", ""), httpVia("g2", "g1"), httpVia("loop-a", "loop-b"), httpVia("loop-b", "loop-a"), httpVia("idle", "")}
	kept, via := detoursFor([]O.Outbound{
		httpVia("plain", ""), httpVia("a", "g1"), httpVia("b", "g2"), httpVia("c", "missing"), httpVia("d", "loop-a"), httpVia("e", "plain"),
	}, pool)
	assert.Equal(t, []string{"plain", "a", "b", "e"}, tags(kept))
	assert.Equal(t, []string{"g1", "g2"}, tags(via), "each pool detour once, chains followed, unused and tested ones left out")

	// An outbound under a pool detour's tag doesn't stand in for it.
	kept, via = detoursFor([]O.Outbound{httpVia("g1", ""), httpVia("a", "g1")}, pool)
	assert.Equal(t, []string{"a"}, tags(kept))
	assert.Equal(t, []string{"g1"}, tags(via))
}

// A server queued for teardown still depends on its detour until the queue
// removes it, so the sweep keeps the detour meanwhile.
func TestSweepKeepsDetoursOfDrainingServers(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	srv := shapedServer(t, "shaped", httpVia("shaped", ""),
		O.Outbound{Type: C.TypeDirect, Tag: "via", Options: &O.DirectOutboundOptions{}})
	detour := srv.Detours[0]
	require.NoError(t, tun.addOutbounds(servers.ServerList{Servers: []*servers.Server{srv}}))

	tun.outboundMu.Lock()
	defer tun.outboundMu.Unlock()
	// As removeOutboundsLocked leaves it before the queue has run.
	tun.optsMap.Delete("shaped")
	tun.draining = map[string]struct{}{"shaped": {}}
	tun.sweepDetoursLocked()
	_, found := tun.outboundMgr.Outbound(detour.Tag)
	assert.True(t, found, "swept while a draining server still dials through it")
}

// A detour under the tag of an outbound the tunnel doesn't track as one is
// refused, not adopted: the sweep would remove that outbound later.
func TestAddDetoursRefusesAnotherOutboundsTag(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	tun.outboundMu.Lock()
	defer tun.outboundMu.Unlock()
	err := tun.addDetoursLocked([]O.Outbound{{Type: C.TypeDirect, Tag: ManualSelectTag, Options: &O.DirectOutboundOptions{}}})
	assert.Error(t, err)
	assert.NotContains(t, tun.detourTags, ManualSelectTag)
}

// A tunnel with no detours still forgets the servers whose teardown has run.
func TestSweepForgetsDrainedServers(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	srv := &servers.Server{Tag: "plain", Type: C.TypeHTTP, IsLantern: true, Options: httpVia("plain", "")}
	require.NoError(t, tun.addOutbounds(servers.ServerList{Servers: []*servers.Server{srv}}))
	require.NoError(t, tun.removeOutbounds([]string{"plain"}))
	require.Eventually(t, func() bool {
		tun.outboundMu.Lock()
		defer tun.outboundMu.Unlock()
		tun.sweepDetoursLocked()
		return len(tun.draining) == 0
	}, 10*time.Second, 50*time.Millisecond)
}

// A server dials through a real glamour outbound as its detour, as
// lantern-cloud sends one: the outbound builds in the tunnel and carries the
// server's traffic. The server is a plain HTTP proxy, whose CONNECT glamour
// passes through unshaped, as anything but a TLS ClientHello.
func TestLiveTunnelDialsThroughAGlamourDetour(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	proxy, dials := connectCounter(t, "shaped")
	shape := O.Outbound{Type: lbC.TypeGlamour, Tag: "shape", Options: &lbO.GlamourOutboundOptions{
		Spec: `{"shaping": 1, "rules": [{"on": {"unit": "tls.client_hello", "dir": "out"}, "do": [{"segment": {"pieces": 2}}]}]}`,
	}}
	srv := shapedServer(t, "shaped", proxy, shape)
	require.NoError(t, tun.addOutbounds(servers.ServerList{Servers: []*servers.Server{srv}}))

	detour, found := tun.outboundMgr.Outbound(srv.Detours[0].Tag)
	require.True(t, found, "the glamour detour wasn't built")
	assert.Equal(t, lbC.TypeGlamour, detour.Type())
	require.Eventually(t, func() bool { return dials.Load() > 0 }, 10*time.Second, 50*time.Millisecond,
		"the server never dialed through its glamour detour")
}
