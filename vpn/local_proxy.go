package vpn

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"syscall"

	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"

	"github.com/getlantern/radiance/bypass"
	"github.com/getlantern/radiance/internal/localproxy"
)

const tunnelProxyInboundTag = "tunnel-in"

var localProxyLoopback = netip.MustParseAddr("127.0.0.1")

func localProxyInbound(tag string, port uint16) O.Inbound {
	listen := badoption.Addr(localProxyLoopback)
	return O.Inbound{
		Type: C.TypeMixed, Tag: tag,
		Options: &O.HTTPMixedInboundOptions{ListenOptions: O.ListenOptions{
			Listen: &listen, ListenPort: port,
		}},
	}
}

func (t *tunnel) startLocalProxies(dynamic bool) error {
	if dynamic {
		bypassAddr, err := t.bindLocalProxy(bypass.BypassInboundTag)
		if err != nil {
			return err
		}
		tunnelAddr, err := t.bindLocalProxy(tunnelProxyInboundTag)
		if err != nil {
			return err
		}
		t.releaseLocalProxies = localproxy.Publish(localproxy.Endpoints{Bypass: bypassAddr, Tunnel: tunnelAddr})
	}
	bypass.ProxyStateChanged()
	return nil
}

func (t *tunnel) bindLocalProxy(tag string) (netip.AddrPort, error) {
	const (
		firstDynamicPort = 49152
		maxBindAttempts  = 16
	)
	box := t.boxInstance
	logger := box.LogFactory().NewLogger("inbound/" + C.TypeMixed + "[" + tag + "]")
	var err error
	for range maxBindAttempts {
		port := uint16(firstDynamicPort + rand.IntN(65536-firstDynamicPort))
		in := localProxyInbound(tag, port)
		err = box.Inbound().Create(t.ctx, box.Router(), logger, tag, in.Type, in.Options)
		if err == nil {
			return netip.AddrPortFrom(localProxyLoopback, port), nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			break
		}
	}
	return netip.AddrPort{}, fmt.Errorf("bind local proxy %q: %w", tag, err)
}
