//go:build !novpn

package vpn

import (
	"log/slog"
	"sync"

	"github.com/sagernet/sing/common/control"
)

type forwardingKey struct {
	luid uint64
	ipv6 bool
}

func (k forwardingKey) family() string {
	if k.ipv6 {
		return "ipv6"
	}
	return "ipv4"
}

type forwardingOps interface {
	luid(index int) (uint64, error)
	// forwarding fails if the interface no longer has the key's family.
	forwarding(key forwardingKey) (bool, error)
	setForwarding(key forwardingKey, enabled bool) error
}

// forwardingGuard disables IP forwarding on the default interface while the
// tunnel runs, since Windows ignores interface binding on an interface that
// forwards and routes the tunnel's own egress back into the TUN. This breaks
// Mobile Hotspot and Internet Connection Sharing until the tunnel closes.
type forwardingGuard struct {
	ops        forwardingOps
	unregister []func()

	mu       sync.Mutex
	closed   bool
	disabled map[forwardingKey]string
}

func newForwardingGuard(ops forwardingOps) *forwardingGuard {
	return &forwardingGuard{ops: ops, disabled: make(map[forwardingKey]string)}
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
	luid, err := g.ops.luid(defaultInterface.Index)
	if err != nil {
		slog.Error("Failed to look up default interface", "interface", defaultInterface.Name, "error", err)
		return
	}
	for _, ipv6 := range []bool{false, true} {
		key := forwardingKey{luid: luid, ipv6: ipv6}
		enabled, err := g.ops.forwarding(key)
		if err != nil || !enabled {
			continue
		}
		if err := g.ops.setForwarding(key, false); err != nil {
			slog.Error("Failed to disable forwarding on default interface",
				"interface", defaultInterface.Name, "family", key.family(), "error", err)
			continue
		}
		level := slog.LevelInfo
		if _, loaded := g.disabled[key]; loaded {
			level = slog.LevelDebug
		}
		g.disabled[key] = defaultInterface.Name
		slog.Log(nil, level, "Disabled forwarding on default interface while the tunnel runs",
			"interface", defaultInterface.Name, "family", key.family())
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
		if _, err := g.ops.forwarding(key); err != nil {
			continue
		}
		if err := g.ops.setForwarding(key, true); err != nil {
			slog.Error("Failed to restore forwarding", "interface", name, "family", key.family(), "error", err)
			continue
		}
		slog.Info("Restored forwarding", "interface", name, "family", key.family())
	}
	clear(g.disabled)
	return nil
}
