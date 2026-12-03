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

// localProxyInbound configures a mixed HTTP/SOCKS listener on IPv4 loopback.
// The tag identifies its connections to the routing rules.
func localProxyInbound(tag string, port uint16) O.Inbound {
	listen := badoption.Addr(localProxyLoopback)
	return O.Inbound{
		Type: C.TypeMixed, Tag: tag,
		Options: &O.HTTPMixedInboundOptions{ListenOptions: O.ListenOptions{
			Listen: &listen, ListenPort: port,
		}},
	}
}

// startLocalProxies notifies bypass connections that the box is running.
// For instance-scoped proxies it binds both listeners before publishing the pair.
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

// bindLocalProxy returns the address of a box-owned listener. It retries busy
// ports with another candidate from the dynamic port range.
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
