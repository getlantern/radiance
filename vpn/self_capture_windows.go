//go:build !novpn

package vpn

import (
	"cmp"
	"log/slog"
	"net/netip"
	"os"
	"slices"

	"github.com/sagernet/sing/common/winiphlpapi"
	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"

	rlog "github.com/getlantern/radiance/log"
)

// maxSnapshotRoutes bounds the routes one snapshot logs; a host can hold
// thousands, most of them host routes.
const maxSnapshotRoutes = 64

func ownedBySelf(network string, source netip.AddrPort) (bool, error) {
	if err := winiphlpapi.LoadExtendedTable(); err != nil {
		return false, err
	}
	pid, err := winiphlpapi.FindPid(network, source)
	if err != nil {
		return false, err
	}
	return pid == uint32(os.Getpid()), nil
}

// logNetworkSnapshot logs the connected interfaces and those in indexes, their
// addresses, and up to maxSnapshotRoutes routes: default and split-default
// routes plus those on the interfaces in indexes.
func logNetworkSnapshot(logger *slog.Logger, indexes []int) {
	relevant := make(map[uint32]bool, len(indexes))
	for _, index := range indexes {
		relevant[uint32(index)] = true
	}

	type ipInterface struct {
		family string
		row    winipcfg.MibIPInterfaceRow
	}
	var ipInterfaces []ipInterface
	included := make(map[uint32]bool)
	for _, family := range []struct {
		name string
		af   winipcfg.AddressFamily
	}{{"ipv4", windows.AF_INET}, {"ipv6", windows.AF_INET6}} {
		rows, err := winipcfg.GetIPInterfaceTable(family.af)
		if err != nil {
			logger.Warn("Network snapshot: reading IP interfaces failed", "family", family.name, "error", err)
			continue
		}
		for _, row := range rows {
			if row.Connected || relevant[row.InterfaceIndex] {
				ipInterfaces = append(ipInterfaces, ipInterface{family.name, row})
				included[row.InterfaceIndex] = true
			}
		}
	}

	adapters, err := winipcfg.GetAdaptersAddresses(windows.AF_UNSPEC, winipcfg.GAAFlagSkipUnicast|winipcfg.GAAFlagSkipAnycast|
		winipcfg.GAAFlagSkipMulticast|winipcfg.GAAFlagSkipDNSServer|winipcfg.GAAFlagSkipDNSInfo|winipcfg.GAAFlagIncludeAllInterfaces)
	if err != nil {
		logger.Warn("Network snapshot: reading adapters failed", "error", err)
	}
	for _, adapter := range adapters {
		if !included[adapter.IfIndex] && !included[adapter.IPv6IfIndex] {
			continue
		}
		logger.Warn("Network snapshot: adapter", "index", adapter.IfIndex, "ipv6_index", adapter.IPv6IfIndex,
			"name", adapter.FriendlyName(), "if_type", uint32(adapter.IfType), "oper_status", uint32(adapter.OperStatus))
	}

	for _, iface := range ipInterfaces {
		row := iface.row
		logger.Warn("Network snapshot: IP interface", "family", iface.family, "index", row.InterfaceIndex,
			"metric", row.Metric, "automatic_metric", row.UseAutomaticMetric, "forwarding", row.ForwardingEnabled,
			"weak_host_send", row.WeakHostSend, "weak_host_receive", row.WeakHostReceive, "connected", row.Connected)
	}

	addresses, err := winipcfg.GetUnicastIPAddressTable(windows.AF_UNSPEC)
	if err != nil {
		logger.Warn("Network snapshot: reading addresses failed", "error", err)
	}
	for _, row := range addresses {
		if !included[row.InterfaceIndex] {
			continue
		}
		logger.Warn("Network snapshot: address", "index", row.InterfaceIndex, "address", rlog.RedactAddr(row.Address.Addr()),
			"prefix_length", row.OnLinkPrefixLength, "dad_state", uint32(row.DadState), "skip_as_source", row.SkipAsSource)
	}

	routes, err := winipcfg.GetIPForwardTable2(windows.AF_UNSPEC)
	if err != nil {
		logger.Warn("Network snapshot: reading routes failed", "error", err)
	}
	isDefault := func(row winipcfg.MibIPforwardRow2) bool { return row.DestinationPrefix.PrefixLength <= 1 }
	// Default and split-default routes first, so interface routes can't crowd
	// them out of the cap.
	slices.SortStableFunc(routes, func(a, b winipcfg.MibIPforwardRow2) int {
		return -cmp.Compare(boolRank(isDefault(a)), boolRank(isDefault(b)))
	})
	logged, omitted := 0, 0
	for _, row := range routes {
		if !isDefault(row) && !relevant[row.InterfaceIndex] {
			continue
		}
		if logged == maxSnapshotRoutes {
			omitted++
			continue
		}
		logged++
		logger.Warn("Network snapshot: route", "index", row.InterfaceIndex, "destination", snapshotPrefix(row.DestinationPrefix.Prefix()),
			"next_hop", rlog.RedactAddr(row.NextHop.Addr()), "metric", row.Metric)
	}
	if omitted > 0 {
		logger.Warn("Network snapshot: routes omitted", "omitted", omitted)
	}
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
