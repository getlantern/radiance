package vpn

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/protocol/mixed"

	"github.com/getlantern/radiance/bypass"
	"github.com/getlantern/radiance/internal/localproxy"
)

const tunnelProxyInboundTag = "tunnel-in"

var localProxyLoopback = netip.MustParseAddr("127.0.0.1")

func (t *tunnel) localProxiesStarted(dynamic bool) error {
	if dynamic {
		inbounds := t.boxInstance.Inbound()
		bypassAddr, err := localProxyAddress(inbounds, bypass.BypassInboundTag)
		if err != nil {
			return err
		}
		tunnelAddr, err := localProxyAddress(inbounds, tunnelProxyInboundTag)
		if err != nil {
			return err
		}
		t.releaseLocalProxies = localproxy.Publish(localproxy.Endpoints{Bypass: bypassAddr, Tunnel: tunnelAddr})
	}
	bypass.ProxyStateChanged()
	return nil
}

func localProxyAddress(inbounds adapter.InboundManager, tag string) (netip.AddrPort, error) {
	inbound, ok := inbounds.Get(tag)
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("missing local proxy inbound %q", tag)
	}
	listener, ok := inbound.(*mixed.Inbound)
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("local proxy inbound %q has no mixed TCP listener", tag)
	}
	addr, ok := listener.TCPListenAddr().(*net.TCPAddr)
	if !ok || addr == nil || addr.Port <= 0 || addr.Port > 65535 || addr.AddrPort().Addr().Unmap() != localProxyLoopback {
		return netip.AddrPort{}, fmt.Errorf("local proxy inbound %q has no bound IPv4 loopback port", tag)
	}
	return netip.AddrPortFrom(localProxyLoopback, uint16(addr.Port)), nil
}
