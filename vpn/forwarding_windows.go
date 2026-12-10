//go:build !novpn

package vpn

import (
	"log/slog"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/service"
	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

func attachForwardingGuard(t *tunnel) {
	network := service.FromContext[adapter.NetworkManager](t.ctx)
	if network == nil || network.InterfaceMonitor() == nil {
		return
	}
	monitor := network.InterfaceMonitor()
	guard := newForwardingGuard(winipcfgForwarding{})
	element := monitor.RegisterCallback(guard.disableForwarding)
	guard.unregister = append(guard.unregister, func() { monitor.UnregisterCallback(element) })
	// The monitor reports only default interface changes, not forwarding
	// being enabled on the current one.
	listener, err := winipcfg.RegisterInterfaceChangeCallback(func(_ winipcfg.MibNotificationType, row *winipcfg.MibIPInterfaceRow) {
		if defaultInterface := monitor.DefaultInterface(); defaultInterface != nil && row.InterfaceIndex == uint32(defaultInterface.Index) {
			guard.disableForwarding(defaultInterface, 0)
		}
	})
	if err != nil {
		slog.Error("Failed to watch interface changes for forwarding", "error", err)
	} else {
		guard.unregister = append(guard.unregister, func() { listener.Unregister() })
	}
	t.closers = append(t.closers, guard)
}

type winipcfgForwarding struct{}

func (winipcfgForwarding) luid(index int) (uint64, error) {
	luid, err := winipcfg.LUIDFromIndex(uint32(index))
	return uint64(luid), err
}

func (winipcfgForwarding) forwarding(key forwardingKey) (bool, error) {
	row, err := winipcfg.LUID(key.luid).IPInterface(addressFamily(key))
	if err != nil {
		return false, err
	}
	return row.ForwardingEnabled, nil
}

// setForwarding changes only ForwardingEnabled: SetIpInterfaceEntry skips
// every field InitializeIpInterfaceEntry leaves at its initial value.
func (winipcfgForwarding) setForwarding(key forwardingKey, enabled bool) error {
	var row winipcfg.MibIPInterfaceRow
	row.Init()
	row.Family = addressFamily(key)
	row.InterfaceLUID = winipcfg.LUID(key.luid)
	row.ForwardingEnabled = enabled
	return row.Set()
}

func addressFamily(key forwardingKey) winipcfg.AddressFamily {
	if key.ipv6 {
		return windows.AF_INET6
	}
	return windows.AF_INET
}
