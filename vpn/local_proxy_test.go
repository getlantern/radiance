//go:build !novpn

package vpn

import (
	"context"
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

	box "github.com/getlantern/lantern-box"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/bypass"
	"github.com/getlantern/radiance/internal/localproxy"
	"github.com/getlantern/radiance/internal/testutil"
)

func TestLocalProxyPorts(t *testing.T) {
	setHasGlobalIPv6(t, false)
	inbounds := baseInbounds()[1:]
	if localproxy.InstanceScoped {
		require.Empty(t, inbounds)
		return
	}
	require.Len(t, inbounds, 2)
	for i, port := range []uint16{14985, 14986} {
		listen := inbounds[i].Options.(*O.HTTPMixedInboundOptions).ListenOptions
		require.Equal(t, netip.MustParseAddr("127.0.0.1"), netip.Addr(*listen.Listen))
		require.Equal(t, port, listen.ListenPort)
	}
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
		tun := startLocalProxyBox(t, box.Context(t.Context()), append(bypassRoutingRules(), fallback))
		require.NoError(t, tun.startLocalProxies(true))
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
	request(b.Bypass, "direct")
	request(b.Tunnel, "second")
	require.NoError(t, second.close())
	require.Equal(t, idle, localproxy.Current())
}

type localProxyTestRegistry struct {
	adapter.InboundRegistry
	beforeCreate func(tag string, addr netip.AddrPort) error
}

func (r localProxyTestRegistry) Create(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag, typ string, options any) (adapter.Inbound, error) {
	if typ == C.TypeMixed {
		opts := options.(*O.HTTPMixedInboundOptions)
		addr := netip.AddrPortFrom(netip.Addr(*opts.Listen), opts.ListenPort)
		if err := r.beforeCreate(tag, addr); err != nil {
			return nil, err
		}
	}
	return r.InboundRegistry.Create(ctx, router, logger, tag, typ, options)
}

func TestLocalProxyBindFailures(t *testing.T) {
	rejected := errors.New("inbound creation rejected")
	for _, tc := range []struct {
		name         string
		occupyFirst  bool
		occupySecond bool
		rejectSecond bool
		wantErr      error
	}{
		{name: "retry occupied first candidate", occupyFirst: true},
		{name: "exhaust second listener candidates", occupySecond: true, wantErr: syscall.EADDRINUSE},
		{name: "propagate second listener error", rejectSecond: true, wantErr: rejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := make(map[string]int)
			var firstAddr netip.AddrPort
			ctx := box.Context(t.Context())
			registry := localProxyTestRegistry{
				InboundRegistry: service.FromContext[adapter.InboundRegistry](ctx),
				beforeCreate: func(tag string, addr netip.AddrPort) error {
					attempts[tag]++
					require.Less(t, attempts[tag], 128, "inbound bind retries must be bounded")
					if tag == bypass.BypassInboundTag {
						firstAddr = addr
					}
					if tc.rejectSecond && tag == tunnelProxyInboundTag {
						return rejected
					}
					if (tc.occupyFirst && tag == bypass.BypassInboundTag && attempts[tag] == 1) ||
						(tc.occupySecond && tag == tunnelProxyInboundTag) {
						ln, err := net.Listen("tcp4", addr.String())
						if errors.Is(err, syscall.EADDRINUSE) {
							return err
						}
						require.NoError(t, err)
						t.Cleanup(func() { ln.Close() })
					}
					return nil
				},
			}
			ctx = service.ContextWith[adapter.InboundRegistry](ctx, registry)
			tun := startLocalProxyBox(t, ctx, bypassRoutingRules())
			idle := localproxy.Current()
			err := tun.startLocalProxies(true)
			if tc.wantErr == nil {
				require.NoError(t, err)
				require.Greater(t, attempts[bypass.BypassInboundTag], 1)
				require.Equal(t, firstAddr, localproxy.Current().Bypass)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, tun.releaseLocalProxies)
			require.Equal(t, idle, localproxy.Current())
			if tc.rejectSecond {
				require.Equal(t, 1, attempts[tunnelProxyInboundTag])
			} else {
				require.Greater(t, attempts[tunnelProxyInboundTag], 1)
			}
			require.True(t, firstAddr.IsValid())
			require.NoError(t, tun.close())
			ln, err := net.Listen("tcp4", firstAddr.String())
			require.NoError(t, err)
			require.NoError(t, ln.Close())
		})
	}
}

func TestLocalProxyReleasedBeforeCloseTimeout(t *testing.T) {
	idle := localproxy.Current()
	tun := startLocalProxyBox(t, box.Context(t.Context()), bypassRoutingRules())
	require.NoError(t, tun.startLocalProxies(true))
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
