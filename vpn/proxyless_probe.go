package vpn

import (
	"context"
	"net/netip"
	"slices"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
	"github.com/sagernet/sing-box/adapter"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"
)

const (
	// ProxylessRuleSetTag is lantern-cloud's non-selectable proxyless outbound
	// for rule-set downloads, sent to every proxyless-capable client whatever
	// the proxyless flag says.
	ProxylessRuleSetTag = "proxyless-ruleset"
	// ProxylessProbeTag is the outbound proxyless probes run through. No route
	// rule names it, so it carries nothing but probes.
	ProxylessProbeTag = "proxyless-probe"
)

// ProxylessProbeOutbound returns the probe outbound, a copy of the ProxylessTag
// outline outbound (or ProxylessRuleSetTag when that is absent) with per-site
// searches off and proxylessUDP as its UDP transport if it has none. It
// reports false when there is no source or when an outbound or endpoint
// already has ProxylessProbeTag.
func ProxylessProbeOutbound(outbounds []O.Outbound, endpoints []O.Endpoint) (O.Outbound, bool) {
	if hasProbeTag(outbounds, endpoints) {
		return O.Outbound{}, false
	}
	var src *lbO.OutboundOutlineOptions
	// Probe results reflect the chosen source's dial strategy.
	for _, tag := range []string{ProxylessTag, ProxylessRuleSetTag} {
		i := slices.IndexFunc(outbounds, func(o O.Outbound) bool { return o.Tag == tag && o.Type == lbC.TypeOutline })
		if i < 0 {
			continue
		}
		if opts, ok := outbounds[i].Options.(*lbO.OutboundOutlineOptions); ok && opts != nil {
			src = opts
			break
		}
	}
	if src == nil {
		return O.Outbound{}, false
	}
	probe := *src
	if probe.UDP == nil {
		udp := proxylessUDP
		probe.UDP = &udp
	}
	perSite := false
	probe.PerSite = &perSite
	probe.PerSiteDomains = nil
	return O.Outbound{Type: lbC.TypeOutline, Tag: ProxylessProbeTag, Options: &probe}, true
}

func hasProbeTag(outbounds []O.Outbound, endpoints []O.Endpoint) bool {
	return slices.ContainsFunc(outbounds, func(o O.Outbound) bool { return o.Tag == ProxylessProbeTag }) ||
		slices.ContainsFunc(endpoints, func(e O.Endpoint) bool { return e.Tag == ProxylessProbeTag })
}

// ConfigProxylessProbeOutbound returns the probe outbound a tunnel builds
// from a config's options and per-site sites, for a config update to
// reconcile against.
func ConfigProxylessProbeOutbound(options O.Options, perSiteSites []string) (O.Outbound, bool) {
	defaulted := make([]O.Outbound, len(options.Outbounds))
	for i, out := range options.Outbounds {
		defaulted[i] = WithProxylessDefaults(out, perSiteSites)
	}
	return ProxylessProbeOutbound(defaulted, options.Endpoints)
}

// ProxylessProbePath is the running tunnel's probe outbound and DNS router.
type ProxylessProbePath struct {
	adapter.Outbound
	dns          adapter.DNSRouter
	selfCaptured func() bool
}

// SelfCaptured reports whether the tunnel has blocked sockets the TUN
// captured from outside it. Once true, it stays true for the tunnel's life.
func (p *ProxylessProbePath) SelfCaptured() bool {
	return p.selfCaptured != nil && p.selfCaptured()
}

// Identity returns the probe outbound, so a tunnel restart or a config
// update, which replaces it, changes the identity.
func (p *ProxylessProbePath) Identity() any {
	return p.Outbound
}

// Lookup resolves host with the tunnel's DNS router.
func (p *ProxylessProbePath) Lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return p.dns.Lookup(ctx, host, adapter.DNSQueryOptions{})
}

// ProxylessProbePath returns the connected tunnel's probe outbound, or false
// when there is none or a user server holds its tag. It doesn't wait for a
// tunnel that is starting or stopping.
func (c *VPNClient) ProxylessProbePath() (*ProxylessProbePath, bool) {
	if !c.mu.TryRLock() {
		return nil, false
	}
	defer c.mu.RUnlock()
	if c.tunnel == nil || !c.tunnel.manageProbe || c.Status() != Connected {
		return nil, false
	}
	out := c.tunnel.liveOutbound(ProxylessProbeTag)
	dns := service.FromContext[adapter.DNSRouter](c.tunnel.ctx)
	if out == nil || dns == nil {
		return nil, false
	}
	return &ProxylessProbePath{Outbound: out, dns: dns, selfCaptured: c.tunnel.selfCaptured}, true
}
