//go:build !novpn

package vpn

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"syscall"
	"testing"
	"time"

	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/internal/localproxy"
	"github.com/getlantern/radiance/internal/testutil"
)

func TestLocalProxyPorts(t *testing.T) {
	check := func(inbounds []O.Inbound, dynamic bool) {
		t.Helper()
		want := []uint16{14985, 14986}
		if dynamic {
			want = []uint16{0, 0}
		}
		require.Len(t, inbounds, len(want))
		for i, in := range inbounds {
			listen := in.Options.(*O.HTTPMixedInboundOptions).ListenOptions
			require.Equal(t, netip.MustParseAddr("127.0.0.1"), netip.Addr(*listen.Listen))
			require.Equal(t, want[i], listen.ListenPort)
		}
	}
	setHasGlobalIPv6(t, false)
	check(baseInbounds()[1:], localproxy.InstanceScoped)
	check(localProxyInbounds(true), true)
	check(localProxyInbounds(false), false)
}

func TestLocalProxyConcurrentBoxes(t *testing.T) {
	t.Cleanup(testutil.LockBypassPort())
	for _, addr := range []string{"127.0.0.1:14985", "127.0.0.1:14986"} {
		ln, err := net.Listen("tcp4", addr)
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		require.NoError(t, err)
		t.Cleanup(func() { ln.Close() })
	}
	marker := func(name string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, name)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	direct := marker("direct")
	start := func(name string) (*tunnel, localproxy.Endpoints) {
		dst := marker(name).Listener.Addr().(*net.TCPAddr).AddrPort()
		fallback := O.Rule{Type: C.RuleTypeDefault, DefaultOptions: O.DefaultRule{
			RuleAction: O.RuleAction{Action: C.RuleActionTypeRoute, RouteOptions: O.RouteActionOptions{
				Outbound: "direct", RawRouteOptionsActionOptions: O.RawRouteOptionsActionOptions{OverridePort: dst.Port()},
			}},
		}}
		tun := startLocalProxyBox(t, localProxyInbounds(true), append(bypassRoutingRules(), fallback))
		require.NoError(t, tun.localProxiesStarted(true))
		return tun, localproxy.Current()
	}
	request := func(proxy netip.AddrPort, want string) {
		t.Helper()
		client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: proxy.String()}), DisableKeepAlives: true,
		}}
		resp, err := client.Get(direct.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, want, string(body))
	}

	idle := localproxy.Current()
	first, a := start("first")
	second, b := start("second")
	ports := make(map[uint16]bool)
	for _, addr := range []netip.AddrPort{a.Bypass, a.Tunnel, b.Bypass, b.Tunnel} {
		require.Equal(t, netip.MustParseAddr("127.0.0.1"), addr.Addr())
		require.NotZero(t, addr.Port())
		require.NotContains(t, []uint16{14985, 14986}, addr.Port())
		ports[addr.Port()] = true
	}
	require.Len(t, ports, 4)
	request(a.Bypass, "direct")
	request(a.Tunnel, "first")
	request(b.Bypass, "direct")
	request(b.Tunnel, "second")

	require.NoError(t, first.close())
	require.Equal(t, b, localproxy.Current())
	request(b.Tunnel, "second")
	require.NoError(t, second.close())
	require.Equal(t, idle, localproxy.Current())
}

func TestLocalProxyPublicationRequiresBothInbounds(t *testing.T) {
	idle := localproxy.Current()
	tun := startLocalProxyBox(t, localProxyInbounds(true)[:1], bypassRoutingRules())
	require.ErrorContains(t, tun.localProxiesStarted(true), tunnelProxyInboundTag)
	require.Nil(t, tun.releaseLocalProxies)
	require.Equal(t, idle, localproxy.Current())
}

func TestLocalProxyReleasedBeforeCloseTimeout(t *testing.T) {
	idle := localproxy.Current()
	tun := startLocalProxyBox(t, localProxyInbounds(true), bypassRoutingRules())
	require.NoError(t, tun.localProxiesStarted(true))
	require.NotEqual(t, idle, localproxy.Current())
	resume, done := make(chan struct{}), make(chan struct{})
	defer func() {
		close(resume)
		<-done
	}()
	tun.closers = append([]io.Closer{closerFunc(func() error { <-resume; return nil })}, tun.closers...)
	tun.closers = append(tun.closers, closerFunc(func() error { close(done); return nil }))
	tun.closeTimeout = 10 * time.Millisecond
	require.ErrorContains(t, tun.close(), "timeout")
	require.Equal(t, idle, localproxy.Current())
}
