//go:build !novpn

package vpn

import (
	"log/slog"
	"sync"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/control"
	"github.com/sagernet/sing/service"
	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

type interfaceFamily struct {
	luid   winipcfg.LUID
	family winipcfg.AddressFamily
}

// forwardingGuard disables IP forwarding on the default interface while the
// tunnel runs, since Windows ignores interface binding on an interface that
// forwards and routes the tunnel's own egress back into the TUN. This breaks
// Mobile Hotspot and Internet Connection Sharing until the tunnel closes.
type forwardingGuard struct {
	unregister []func()

	mu       sync.Mutex
	closed   bool
	disabled map[interfaceFamily]string
}

func attachForwardingGuard(t *tunnel) {
	network := service.FromContext[adapter.NetworkManager](t.ctx)
	if network == nil || network.InterfaceMonitor() == nil {
		return
	}
	monitor := network.InterfaceMonitor()
	guard := &forwardingGuard{disabled: make(map[interfaceFamily]string)}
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

func (g *forwardingGuard) disableForwarding(defaultInterface *control.Interface, _ int) {
	if defaultInterface == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	luid, err := winipcfg.LUIDFromIndex(uint32(defaultInterface.Index))
	if err != nil {
		slog.Error("Failed to look up default interface", "interface", defaultInterface.Name, "error", err)
		return
	}
	for _, family := range []winipcfg.AddressFamily{windows.AF_INET, windows.AF_INET6} {
		row, err := luid.IPInterface(family)
		if err != nil || !row.ForwardingEnabled {
			continue
		}
		if err := setForwarding(luid, family, false); err != nil {
			slog.Error("Failed to disable forwarding on default interface",
				"interface", defaultInterface.Name, "family", familyName(family), "error", err)
			continue
		}
		key := interfaceFamily{luid, family}
		level := slog.LevelInfo
		if _, loaded := g.disabled[key]; loaded {
			level = slog.LevelDebug
		}
		g.disabled[key] = defaultInterface.Name
		slog.Log(nil, level, "Disabled forwarding on default interface while the tunnel runs",
			"interface", defaultInterface.Name, "family", familyName(family))
	}
}

// Close restores forwarding where the guard disabled it. It must run after
// the TUN closes, or the restored forwarding loops traffic back into it.
func (g *forwardingGuard) Close() error {
	for _, unregister := range g.unregister {
		unregister()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	for key, name := range g.disabled {
		if _, err := key.luid.IPInterface(key.family); err != nil {
			continue
		}
		if err := setForwarding(key.luid, key.family, true); err != nil {
			slog.Error("Failed to restore forwarding", "interface", name, "family", familyName(key.family), "error", err)
			continue
		}
		slog.Info("Restored forwarding", "interface", name, "family", familyName(key.family))
	}
	clear(g.disabled)
	return nil
}

// setForwarding changes only ForwardingEnabled: SetIpInterfaceEntry skips
// every field InitializeIpInterfaceEntry leaves at its initial value.
func setForwarding(luid winipcfg.LUID, family winipcfg.AddressFamily, enabled bool) error {
	var row winipcfg.MibIPInterfaceRow
	row.Init()
	row.Family = family
	row.InterfaceLUID = luid
	row.ForwardingEnabled = enabled
	return row.Set()
}

func familyName(family winipcfg.AddressFamily) string {
	if family == windows.AF_INET {
		return "ipv4"
	}
	return "ipv6"
}
