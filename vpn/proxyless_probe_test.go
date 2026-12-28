package vpn

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/getlantern/lantern-box/protocol/outline"
	"github.com/sagernet/sing-box/adapter"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/control"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"

	rlog "github.com/getlantern/radiance/log"
	"github.com/getlantern/radiance/servers"
	M "github.com/sagernet/sing/common/metadata"
)

func ruleSetOutbound() O.Outbound {
	return O.Outbound{Type: lbC.TypeOutline, Tag: ProxylessRuleSetTag, Options: &lbO.OutboundOutlineOptions{
		Domains: []string{"raw.githubusercontent.com"}, TLS: []string{"split:2"},
	}}
}

func TestProxylessProbeOutbound(t *testing.T) {
	_, ok := ProxylessProbeOutbound([]O.Outbound{{Type: "direct", Tag: "direct"}}, nil)
	assert.False(t, ok, "no proxyless outbound, no probe outbound")

	src := ruleSetOutbound()
	probe, ok := ProxylessProbeOutbound([]O.Outbound{src}, nil)
	require.True(t, ok, "the rule-set outbound, sent whatever the proxyless flag says, is a source")
	assert.Equal(t, ProxylessProbeTag, probe.Tag)
	assert.Equal(t, lbC.TypeOutline, probe.Type)
	opts := probe.Options.(*lbO.OutboundOutlineOptions)
	assert.Equal(t, []string{"raw.githubusercontent.com"}, opts.Domains)
	require.NotNil(t, opts.UDP, "the probe outbound carries QUIC probes")
	assert.Equal(t, proxylessUDP, *opts.UDP)
	require.NotNil(t, opts.PerSite)
	assert.False(t, *opts.PerSite)
	assert.Nil(t, src.Options.(*lbO.OutboundOutlineOptions).UDP, "the source is not modified")

	plain := ""
	proxyless := WithProxylessDefaults(proxylessOutbound(&plain), []string{"youtube.com"})
	probe, ok = ProxylessProbeOutbound([]O.Outbound{ruleSetOutbound(), proxyless}, nil)
	require.True(t, ok)
	opts = probe.Options.(*lbO.OutboundOutlineOptions)
	assert.Equal(t, []string{"cdn.jsdelivr.net"}, opts.Domains, "the proxyless outbound is preferred")
	assert.Equal(t, "", *opts.UDP, "with the UDP transport the server chose")
	assert.False(t, *opts.PerSite, "and no per-site searches")
	assert.Empty(t, opts.PerSiteDomains)
	assert.True(t, *proxyless.Options.(*lbO.OutboundOutlineOptions).PerSite, "the source is not modified")

	_, ok = ProxylessProbeOutbound([]O.Outbound{ruleSetOutbound(), {Type: "direct", Tag: ProxylessProbeTag}}, nil)
	assert.False(t, ok, "an outbound already under the probe's tag is left alone")
	_, ok = ProxylessProbeOutbound([]O.Outbound{ruleSetOutbound()}, []O.Endpoint{{Type: "wireguard", Tag: ProxylessProbeTag}})
	assert.False(t, ok, "and an endpoint")
}

func TestBuildOptions_ProxylessProbe(t *testing.T) {
	for name, src := range map[string]O.Outbound{"proxyless": proxylessOutbound(nil), "rule-set": ruleSetOutbound()} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Options.Outbounds = append(cfg.Options.Outbounds, src)
			opts, _, err := buildOptions(BoxOptions{BasePath: t.TempDir(), Options: cfg.Options, NonSelectableOutbounds: []string{src.Tag}})
			require.NoError(t, err)
			probe := findOutbound(opts.Outbounds, ProxylessProbeTag)
			require.NotNil(t, probe, "built without the hedge or the proxyless flag")
			others := slices.DeleteFunc(slices.Clone(opts.Outbounds), func(o O.Outbound) bool { return o.Tag == ProxylessProbeTag })
			want, ok := ProxylessProbeOutbound(others, opts.Endpoints)
			require.True(t, ok)
			assert.Equal(t, want, *probe)
			auto := findOutbound(opts.Outbounds, AutoSelectTag).Options.(*lbO.MutableAutoSelectOutboundOptions)
			assert.NotContains(t, auto.Outbounds, ProxylessProbeTag, "never an auto member")
			manual := findOutbound(opts.Outbounds, ManualSelectTag).Options.(*lbO.MutableSelectorOutboundOptions)
			assert.NotContains(t, manual.Outbounds, ProxylessProbeTag, "nor selectable")
			for _, r := range opts.Route.Rules {
				assert.NotEqual(t, ProxylessProbeTag, r.DefaultOptions.RouteOptions.Outbound, "no rule routes to it")
			}
		})
	}

	cfg := testConfig(t)
	opts, _, err := buildOptions(BoxOptions{BasePath: t.TempDir(), Options: cfg.Options})
	require.NoError(t, err)
	assert.Nil(t, findOutbound(opts.Outbounds, ProxylessProbeTag), "no source, no probe outbound")
}

// TestProxylessProbeReconcile checks that a config update keeps the probe
// outbound the tunnel was built with, rebuilds it when its source changes and
// removes it when the source goes.
func TestProxylessProbeReconcile(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	tun.manageProbe = true
	probe, ok := ProxylessProbeOutbound([]O.Outbound{ruleSetOutbound()}, nil)
	require.True(t, ok)
	list := func(outs ...O.Outbound) servers.ServerList {
		var l servers.ServerList
		for _, o := range outs {
			l.Servers = append(l.Servers, &servers.Server{Tag: o.Tag, Type: o.Type, IsLantern: true, Options: o})
		}
		return l
	}
	live := func() adapter.Outbound {
		out, _ := service.FromContext[adapter.OutboundManager](tun.ctx).Outbound(ProxylessProbeTag)
		return out
	}

	require.NoError(t, tun.updateNonSelectableOutbounds(list(probe)))
	first := live()
	require.NotNil(t, first)
	assert.Equal(t, []string{ProxylessProbeTag}, tunPathTags(t, tun))

	require.NoError(t, tun.updateNonSelectableOutbounds(list(probe)))
	assert.Same(t, first, live(), "an unchanged config keeps it")

	changed := ruleSetOutbound()
	changed.Options.(*lbO.OutboundOutlineOptions).Domains = []string{"example.com"}
	rebuilt, ok := ProxylessProbeOutbound([]O.Outbound{changed}, nil)
	require.True(t, ok)
	require.NoError(t, tun.updateNonSelectableOutbounds(list(rebuilt)))
	require.NotNil(t, live())
	assert.NotSame(t, first, live(), "a changed source rebuilds it")

	require.NoError(t, tun.updateNonSelectableOutbounds(list()))
	assert.Nil(t, live(), "no source removes it")
}

// TestProxylessProbeSeededAtConnect checks that the probe outbound a tunnel
// was built with is tracked from the start, so a config without a source
// removes it.
func TestProxylessProbeSeededAtConnect(t *testing.T) {
	probe, ok := ProxylessProbeOutbound([]O.Outbound{ruleSetOutbound()}, nil)
	require.True(t, ok)
	c := NewVPNClient(t.TempDir(), rlog.NoOpLogger(), nil)
	tun := c.newTunnel(BoxOptions{}, ManualSelectTag)
	assert.True(t, tun.manageProbe)
	seeded := makeNonSelectableTagSet(tun.initialNonSelectable, O.Options{Outbounds: []O.Outbound{probe}})
	assert.Contains(t, seeded, ProxylessProbeTag)
	assert.Empty(t, makeNonSelectableTagSet(tun.initialNonSelectable, O.Options{}), "only when it was built")

	user := BoxOptions{Options: O.Options{Outbounds: []O.Outbound{{Type: "direct", Tag: ProxylessProbeTag}}}}
	tun = c.newTunnel(user, ManualSelectTag)
	assert.False(t, tun.manageProbe, "a saved user server holds the tag")
	assert.NotContains(t, tun.initialNonSelectable, ProxylessProbeTag)
	tun = c.newTunnel(BoxOptions{Options: O.Options{Endpoints: []O.Endpoint{{Type: "wireguard", Tag: ProxylessProbeTag}}}}, ManualSelectTag)
	assert.False(t, tun.manageProbe, "or a saved endpoint")
}

// TestProxylessProbeTagHeldByUserServer covers a user server saved under the
// tag before it was reserved: no probe outbound is built, the server is left
// alone, and the tunnel's tags stay unique.
func TestProxylessProbeTagHeldByUserServer(t *testing.T) {
	userOut := O.Outbound{Type: "direct", Tag: ProxylessProbeTag, Options: &O.DirectOutboundOptions{}}
	userEP := O.Endpoint{Type: "wireguard", Tag: ProxylessProbeTag}
	for name, add := range map[string]func(*O.Options){
		"outbound": func(o *O.Options) { o.Outbounds = append(o.Outbounds, userOut) },
		"endpoint": func(o *O.Options) { o.Endpoints = append(o.Endpoints, userEP) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Options.Outbounds = append(cfg.Options.Outbounds, ruleSetOutbound())
			add(&cfg.Options)
			opts, _, err := buildOptions(BoxOptions{BasePath: t.TempDir(), Options: cfg.Options, NonSelectableOutbounds: []string{ProxylessRuleSetTag}})
			require.NoError(t, err)
			seen := map[string]int{}
			for _, o := range opts.Outbounds {
				seen[o.Tag]++
			}
			for _, e := range opts.Endpoints {
				seen[e.Tag]++
			}
			assert.Equal(t, 1, seen[ProxylessProbeTag], "only the user's server has the tag")
			if name == "outbound" {
				assert.Equal(t, userOut, *findOutbound(opts.Outbounds, ProxylessProbeTag), "untouched")
			}
		})
	}

	tun := startPolicyTestTunnel(t)
	router := service.FromContext[adapter.Router](tun.ctx)
	require.NoError(t, tun.outboundMgr.Create(tun.ctx, router, tun.logFactory.NewLogger("user"), ProxylessProbeTag, userOut.Type, userOut.Options))
	user, _ := tun.outboundMgr.Outbound(ProxylessProbeTag)
	require.NotNil(t, user)
	probe, ok := ProxylessProbeOutbound([]O.Outbound{ruleSetOutbound()}, nil)
	require.True(t, ok)
	require.NoError(t, tun.updateNonSelectableOutbounds(servers.ServerList{Servers: []*servers.Server{
		{Tag: probe.Tag, Type: probe.Type, IsLantern: true, Options: probe},
	}}))
	got, _ := tun.outboundMgr.Outbound(ProxylessProbeTag)
	assert.Same(t, user, got, "a config update doesn't replace the user's server")
}

func tunPathTags(t *testing.T, tun *tunnel) []string {
	t.Helper()
	tun.outboundMu.Lock()
	defer tun.outboundMu.Unlock()
	var tags []string
	for tag := range tun.nonSelectableTags {
		tags = append(tags, tag)
	}
	return tags
}

// TestProxylessProbeBuildMatchesReconcile checks that a config update's probe
// outbound equals the one the tunnel was built with, so it isn't rebuilt.
func TestProxylessProbeBuildMatchesReconcile(t *testing.T) {
	ctx := box.BaseContext()
	cfg := testConfig(t)
	cfg.Options.Outbounds = append(cfg.Options.Outbounds, ruleSetOutbound(), proxylessOutbound(nil))
	sites := []string{"youtube.com"}
	opts, _, err := buildOptions(BoxOptions{
		BasePath:               t.TempDir(),
		Options:                cfg.Options,
		NonSelectableOutbounds: []string{ProxylessRuleSetTag, ProxylessTag},
		ProxylessPerSiteSites:  sites,
	})
	require.NoError(t, err)
	probe, ok := ConfigProxylessProbeOutbound(cfg.Options, sites)
	require.True(t, ok)
	update := removeDuplicates(ctx, makeOutboundOptsMap(ctx, opts), servers.ServerList{Servers: []*servers.Server{
		{Tag: probe.Tag, Type: probe.Type, IsLantern: true, Options: probe},
	}})
	assert.Empty(t, update.Servers)
}

func TestBuildOptions_SavedSelectionOfTheReservedProbeTag(t *testing.T) {
	cfg := testConfig(t)
	cfg.Options.Outbounds = append(cfg.Options.Outbounds, ruleSetOutbound())
	opts, mode, err := buildOptions(BoxOptions{
		BasePath: t.TempDir(), Options: cfg.Options,
		NonSelectableOutbounds: []string{ProxylessRuleSetTag}, InitialServer: ProxylessProbeTag,
	})
	require.NoError(t, err, "a saved selection of the probe's tag starts on auto-select")
	assert.Equal(t, AutoSelectTag, mode)
	assert.NotNil(t, findOutbound(opts.Outbounds, ProxylessProbeTag))
}

func TestProxylessProbePathNeedsTheTag(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	probe, ok := ProxylessProbeOutbound([]O.Outbound{ruleSetOutbound()}, nil)
	require.True(t, ok)
	router := service.FromContext[adapter.Router](tun.ctx)
	require.NoError(t, tun.outboundMgr.Create(tun.ctx, router, tun.logFactory.NewLogger("probe"), probe.Tag, probe.Type, probe.Options))
	c := NewVPNClient(t.TempDir(), rlog.NoOpLogger(), nil)
	c.tunnel = tun
	c.status.Store(Connected)

	tun.manageProbe = true
	path, ok := c.ProxylessProbePath()
	require.True(t, ok)
	live, _ := tun.outboundMgr.Outbound(ProxylessProbeTag)
	unwrapped, ok := common.Cast[*outline.Outbound](live)
	require.True(t, ok)
	assert.Same(t, unwrapped, path.Identity())

	tun.manageProbe = false
	_, ok = c.ProxylessProbePath()
	assert.False(t, ok, "probes never run through a user's server under the tag")

	tun.manageProbe = true
	path, ok = c.ProxylessProbePath()
	require.True(t, ok)
	assert.False(t, path.SelfCaptured(), "no diagnostics attached, no self-capture")
	var captured bool
	tun.selfCaptured = func() bool { return captured }
	path, ok = c.ProxylessProbePath()
	require.True(t, ok)
	assert.False(t, path.SelfCaptured())
	captured = true
	assert.True(t, path.SelfCaptured(), "it follows the live diagnostics")

	c.status.Store(Restarting)
	_, ok = c.ProxylessProbePath()
	assert.False(t, ok, "nor through a tunnel that isn't connected")
	c.tunnel = nil
}

func TestNetworkID(t *testing.T) {
	iface := func(name string, prefixes ...string) *control.Interface {
		out := &control.Interface{Name: name}
		for _, p := range prefixes {
			out.Addresses = append(out.Addresses, netip.MustParsePrefix(p))
		}
		return out
	}
	home := networkID(iface("en0", "192.168.1.5/24", "10.0.0.2/8", "2001:db8::1/64"))
	assert.Equal(t, home, networkID(iface("en0", "10.0.0.2/8", "2001:db8::2/64", "192.168.1.5/24")), "address order and IPv6 privacy addresses don't matter")
	assert.NotEqual(t, home, networkID(iface("en0", "192.168.7.5/24")), "another Wi-Fi network")
	assert.NotEqual(t, home, networkID(iface("pdp_ip0", "192.168.1.5/24", "10.0.0.2/8")), "another interface")
	assert.Equal(t, "rmnet0", networkID(iface("rmnet0", "2001:db8::1/64")), "an IPv6-only network is still known")
	assert.Empty(t, networkID(iface("wlan0")), "an interface without addresses tells nothing")
	assert.Empty(t, networkID(nil))
}

// udpProxy is a proxy group on the networks it lists.
type udpProxy struct {
	adapter.Outbound
	networks []string
	dialed   M.Socksaddr
	err      error
}

func (p *udpProxy) Network() []string { return p.networks }

func (p *udpProxy) ListenPacket(_ context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	p.dialed = destination
	if p.err != nil {
		return nil, p.err
	}
	return net.ListenPacket("udp", "127.0.0.1:0")
}

func TestProxylessProbePathListenPacketProxied(t *testing.T) {
	destination := netip.MustParseAddrPort("192.0.2.1:443")
	for name, proxy := range map[string]adapter.Outbound{"no group": nil, "TCP only": &udpProxy{networks: []string{"tcp"}}} {
		_, err := (&ProxylessProbePath{proxy: proxy}).ListenPacketProxied(t.Context(), destination)
		assert.ErrorIs(t, err, outline.ErrUnsupportedStrategy, name)
	}

	proxy := &udpProxy{networks: []string{"tcp", "udp"}}
	conn, err := (&ProxylessProbePath{proxy: proxy}).ListenPacketProxied(t.Context(), destination)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	assert.Equal(t, destination, proxy.dialed.AddrPort())

	proxy.err = errors.New("proxy down")
	_, err = (&ProxylessProbePath{proxy: proxy}).ListenPacketProxied(t.Context(), destination)
	assert.ErrorIs(t, err, proxy.err)
	assert.NotErrorIs(t, err, outline.ErrUnsupportedStrategy)
}
