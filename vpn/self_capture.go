//go:build !novpn

package vpn

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	tun "github.com/sagernet/sing-tun"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"

	rlog "github.com/getlantern/radiance/log"
)

// selfCaptureReportInterval is the minimum time between reports while flows
// from foreign sources keep arriving.
const selfCaptureReportInterval = 10 * time.Minute

// selfCaptureDiagnostics logs the TUN flows that tunForeignSourceRule routes to
// the block outbound, to diagnose hosts whose TUN captures sockets sourced from
// a physical interface.
type selfCaptureDiagnostics struct {
	// report runs on the routing goroutine, while the client socket still
	// exists, so its owning process can be looked up.
	report func(metadata A.InboundContext, blocked int)
	now    func() time.Time

	mu         sync.Mutex
	reported   bool
	lastReport time.Time
	pending    int
	total      int
}

var _ A.ConnectionTracker = (*selfCaptureDiagnostics)(nil)

func attachSelfCaptureDiagnostics(t *tunnel) {
	if len(tunForeignSourceRules()) == 0 {
		return
	}
	tracker := newSelfCaptureDiagnostics(t.ctx)
	t.boxInstance.Router().AppendTracker(tracker)
	t.closers = append(t.closers, tracker)
	t.selfCaptured = tracker.blocked
}

func newSelfCaptureDiagnostics(ctx context.Context) *selfCaptureDiagnostics {
	network := service.FromContext[A.NetworkManager](ctx)
	return &selfCaptureDiagnostics{
		now: time.Now,
		report: func(metadata A.InboundContext, blocked int) {
			reportSelfCapture(slog.Default(), network, metadata, blocked)
		},
	}
}

func (d *selfCaptureDiagnostics) RoutedConnection(_ context.Context, conn net.Conn, metadata A.InboundContext, _ A.Rule, outbound A.Outbound) net.Conn {
	d.observe(metadata, outbound)
	return conn
}

func (d *selfCaptureDiagnostics) RoutedPacketConnection(_ context.Context, conn N.PacketConn, metadata A.InboundContext, _ A.Rule, outbound A.Outbound) N.PacketConn {
	d.observe(metadata, outbound)
	return conn
}

// RoutedFlow observes nothing: the block outbound takes no pre-matched flows.
func (d *selfCaptureDiagnostics) RoutedFlow(context.Context, A.InboundContext, A.Rule, A.Outbound) tun.FlowTracker {
	return nil
}

// blocked reports whether any flow sourced outside the TUN has been blocked.
func (d *selfCaptureDiagnostics) blocked() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.total > 0
}

// Close logs the total blocked, including flows since the last report.
func (d *selfCaptureDiagnostics) Close() error {
	d.mu.Lock()
	total, pending := d.total, d.pending
	d.mu.Unlock()
	if total > 0 {
		slog.Warn("Tunnel blocked connections from sources outside the TUN", "total", total, "unreported", pending)
	}
	return nil
}

func (d *selfCaptureDiagnostics) observe(metadata A.InboundContext, outbound A.Outbound) {
	if outbound == nil || outbound.Tag() != blockOutboundTag ||
		metadata.Inbound != inboundTag || isTUNSource(metadata.Source.Addr) {
		return
	}
	d.mu.Lock()
	d.total++
	d.pending++
	now := d.now()
	if d.reported && now.Sub(d.lastReport) < selfCaptureReportInterval {
		d.mu.Unlock()
		return
	}
	d.reported, d.lastReport = true, now
	blocked := d.pending
	d.pending = 0
	d.mu.Unlock()
	d.report(metadata, blocked)
}

func isTUNSource(addr netip.Addr) bool {
	addr = addr.Unmap()
	return tunPrefix4.Masked().Contains(addr) || tunPrefix6.Masked().Contains(addr)
}

func reportSelfCapture(logger *slog.Logger, network A.NetworkManager, metadata A.InboundContext, blocked int) {
	attrs := []any{
		"network", metadata.Network,
		"destination_port", metadata.Destination.Port,
		"blocked", blocked,
		"owner", connectionOwner(metadata.Network, metadata.Source.AddrPort()),
	}
	var snapshotIndexes []int
	if iface, ok := localInterface(metadata.Source.Addr); ok {
		attrs = append(attrs, "source_interface", iface.Name, "source_interface_index", iface.Index)
		snapshotIndexes = append(snapshotIndexes, iface.Index)
	} else {
		attrs = append(attrs, "source_interface", "none")
	}
	if iface, ok := localInterface(tunPrefix4.Addr()); ok {
		snapshotIndexes = append(snapshotIndexes, iface.Index)
	}
	if network != nil {
		if monitor := network.InterfaceMonitor(); monitor != nil {
			if iface := monitor.DefaultInterface(); iface != nil {
				attrs = append(attrs, "default_interface", iface.Name, "default_interface_index", iface.Index)
			}
		}
	}
	logger.Warn("Tunnel blocked a connection from a source outside the TUN", attrs...)
	go logNetworkSnapshot(logger, snapshotIndexes)
}

func connectionOwner(network string, source netip.AddrPort) string {
	self, err := ownedBySelf(network, source)
	switch {
	case err != nil:
		return "unknown"
	case self:
		return "tunnel"
	default:
		return "other"
	}
}

func localInterface(addr netip.Addr) (net.Interface, bool) {
	addr = addr.Unmap()
	ifaces, err := net.Interfaces()
	if err != nil {
		return net.Interface{}, false
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip, ok := netip.AddrFromSlice(ipNet.IP); ok && ip.Unmap() == addr {
				return iface, true
			}
		}
	}
	return net.Interface{}, false
}

// snapshotPrefix returns prefix redacted like a logged address. A prefix of 8
// bits or fewer names no destination, and is kept so default and split-default
// routes stay recognizable.
func snapshotPrefix(prefix netip.Prefix) string {
	if prefix.Bits() <= 8 {
		return prefix.String()
	}
	return rlog.RedactAddr(prefix.Addr()) + "/" + strconv.Itoa(prefix.Bits())
}
