// Package localproxy tracks the running tunnel's loopback listeners.
package localproxy

import (
	"net/netip"
	"sync/atomic"
)

const (
	// BypassPort is the fixed bypass port used by clients in separate processes.
	BypassPort = 14985
	// TunnelAddr is the fixed tunnel proxy address used by clients in separate processes.
	TunnelAddr = "127.0.0.1:14986"
)

// Endpoints holds the bypass and tunneled proxy addresses for one tunnel.
type Endpoints struct {
	Bypass netip.AddrPort
	Tunnel netip.AddrPort
}

var active atomic.Pointer[Endpoints]
var legacy = Endpoints{
	Bypass: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), BypassPort),
	Tunnel: netip.MustParseAddrPort(TunnelAddr),
}

// Current returns a snapshot of the published endpoints. Without a publication,
// Android VPN builds return the zero value and other builds return the fixed addresses.
func Current() Endpoints {
	if endpoints := active.Load(); endpoints != nil {
		return *endpoints
	}
	if InstanceScoped {
		return Endpoints{}
	}
	return legacy
}

// Publish replaces the endpoints and returns a release function that clears only this publication.
func Publish(endpoints Endpoints) func() {
	active.Store(&endpoints)
	return func() { active.CompareAndSwap(&endpoints, nil) }
}
