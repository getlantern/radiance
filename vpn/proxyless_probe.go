package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"

	lbA "github.com/getlantern/lantern-box/adapter"
	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/outline"
	"github.com/sagernet/sing-box/adapter"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/control"
	"github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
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
	// Probes name their own strategies, so only the source's dialer options and
	// DNS resolvers matter.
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

// ProxylessProbePath is the running tunnel's probe outbound.
type ProxylessProbePath struct {
	*outline.Outbound
	// proxy returns the proxy for ListenPacketProxied, or nil.
	proxy func() adapter.Outbound
	// dialing is set while ListenPacketProxied has a dial in progress, for the
	// tunnel's life.
	dialing      *atomic.Bool
	network      adapter.NetworkManager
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

// ListenPacketProxied returns a socket to destination through one of the
// user's working Lantern proxies, or outline.ErrUnsupportedStrategy when none
// carries UDP. It dials the proxy itself rather than the auto group, which would
// count the probe's outcome as user traffic and could change the selection.
func (p *ProxylessProbePath) ListenPacketProxied(ctx context.Context, destination netip.AddrPort) (net.PacketConn, error) {
	proxy := p.proxy()
	if proxy == nil {
		return nil, fmt.Errorf("%w: no working proxy carries UDP", outline.ErrUnsupportedStrategy)
	}
	type result struct {
		conn net.PacketConn
		err  error
	}
	done := make(chan result, 1)
	// The dial outlives ctx: canceling one can close a tunnel the proxy shares
	// with the user's connections. Not every proxy bounds its dials, so a dial
	// that never ends allows no more of them.
	if !p.dialing.CompareAndSwap(false, true) {
		return nil, errors.New("opening a proxied socket: an earlier dial hasn't ended")
	}
	dialCtx := lbA.ContextWithProbe(context.WithoutCancel(ctx))
	go func() {
		conn, err := proxy.ListenPacket(dialCtx, metadata.SocksaddrFromNetIP(destination))
		p.dialing.Store(false)
		done <- result{conn, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("opening a proxied socket: %w", r.err)
		}
		return r.conn, nil
	case <-ctx.Done():
		go func() {
			if r := <-done; r.err == nil {
				_ = r.conn.Close()
			}
		}()
		return nil, fmt.Errorf("opening a proxied socket: %w", ctx.Err())
	}
}

// workingUDPProxy returns the Lantern proxy to run a probe's handshake
// through: the auto group's selection, or else its fastest member, among those
// that carry UDP and passed their last health check. It returns nil when there
// is none, or while the outbounds are being updated, when a tag's history can
// be another server's. It changes nothing in the group.
func (t *tunnel) workingUDPProxy() adapter.Outbound {
	if !t.outboundMu.TryLock() {
		return nil
	}
	defer t.outboundMu.Unlock()
	group, ok := t.liveOutbound(AutoSelectTag).(adapter.OutboundGroup)
	if !ok || t.selectionHistory == nil {
		return nil
	}
	var (
		best      adapter.Outbound
		bestDelay uint32
		selected  = group.Now()
	)
	for _, tag := range group.All() {
		// The group can also hold a user's own servers, even a direct one, and
		// friends' personal proxies.
		if _, lantern := t.lanternTags.Load(tag); !lantern || isHelperOutboundTag(tag) {
			continue
		}
		h := t.selectionHistory.Load(tag)
		if h == nil || h.LastSuccessDelayMs == 0 || h.ConsecutiveFailures > 0 || h.HardDemoted {
			continue
		}
		out := t.liveOutbound(tag)
		// Unbounded is a volunteer's connection, not a proxy of Lantern's.
		if out == nil || out.Type() == lbC.TypeUnbounded || !slices.Contains(out.Network(), N.NetworkUDP) {
			continue
		}
		if tag == selected {
			return out
		}
		if best == nil || h.LastSuccessDelayMs < bestDelay {
			best, bestDelay = out, h.LastSuccessDelayMs
		}
	}
	return best
}

// Network returns the default interface's name and IPv4 addresses, or "" when
// it is unknown or has no address at all. IPv6 addresses are left out, since
// privacy extensions replace them while the device stays put. Two networks that
// give the device the same interface and address can't be told apart.
func (p *ProxylessProbePath) Network() string {
	if p.network == nil {
		return ""
	}
	monitor := p.network.InterfaceMonitor()
	if monitor == nil {
		return ""
	}
	return networkID(monitor.DefaultInterface())
}

func networkID(iface *control.Interface) string {
	if iface == nil || len(iface.Addresses) == 0 {
		return ""
	}
	id := []string{iface.Name}
	for _, prefix := range iface.Addresses {
		if prefix.Addr().Unmap().Is4() {
			id = append(id, prefix.String())
		}
	}
	slices.Sort(id[1:])
	return strings.Join(id, " ")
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
	// Cast sees through the wrapper clientcontext may put around an outbound.
	out, ok := common.Cast[*outline.Outbound](c.tunnel.liveOutbound(ProxylessProbeTag))
	if !ok {
		return nil, false
	}
	return &ProxylessProbePath{
		Outbound:     out,
		proxy:        c.tunnel.workingUDPProxy,
		dialing:      &c.tunnel.probeDialing,
		network:      service.FromContext[adapter.NetworkManager](c.tunnel.ctx),
		selfCaptured: c.tunnel.selfCaptured,
	}, true
}
