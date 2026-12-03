package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"

	"github.com/sagernet/sing-box/experimental/libbox"
)

// The TUN the host's iosmem-tund builds. OpenTun refuses options that differ,
// so a change to radiance's iOS TUN fails the run instead of measuring an
// interface the extension would not get.
const (
	tunAddress = "10.10.1.1"
	tunPrefix  = 30
	tunMTU     = 4064
)

var errUnsupported = errors.New("not supported by iosmem")

// platform answers libbox the way lantern's iOS ExtensionPlatformInterface
// does, except that the TUN is a utun the host created and the default
// interface is a host interface named on the command line.
type platform struct {
	tunFD int32
	iface *net.Interface

	mu        sync.Mutex
	listeners []libbox.InterfaceUpdateListener
}

func (p *platform) OpenTun(options libbox.TunOptions) (int32, error) {
	if mtu := options.GetMTU(); mtu != tunMTU {
		return -1, fmt.Errorf("TUN MTU %d, iosmem-tund builds %d", mtu, tunMTU)
	}
	addrs := options.GetInet4Address()
	if !addrs.HasNext() {
		return -1, errors.New("TUN has no IPv4 address")
	}
	a := addrs.Next()
	if a.Address() != tunAddress || a.Prefix() != tunPrefix || addrs.HasNext() {
		return -1, fmt.Errorf("TUN IPv4 %s/%d, iosmem-tund builds %s/%d", a.Address(), a.Prefix(), tunAddress, tunPrefix)
	}
	return p.tunFD, nil
}

func (p *platform) StartDefaultInterfaceMonitor(l libbox.InterfaceUpdateListener) error {
	p.mu.Lock()
	p.listeners = append(p.listeners, l)
	p.mu.Unlock()
	l.UpdateDefaultInterface(p.iface.Name, int32(p.iface.Index), false, false)
	return nil
}

func (p *platform) CloseDefaultInterfaceMonitor(l libbox.InterfaceUpdateListener) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, x := range p.listeners {
		if x == l {
			p.listeners = append(p.listeners[:i], p.listeners[i+1:]...)
			break
		}
	}
	return nil
}

// networkChange reports the default interface going away and coming back, as
// NWPathMonitor does when the device changes networks.
func (p *platform) networkChange() {
	p.mu.Lock()
	ls := append([]libbox.InterfaceUpdateListener(nil), p.listeners...)
	p.mu.Unlock()
	for _, l := range ls {
		l.UpdateDefaultInterface("", -1, false, false)
	}
	for _, l := range ls {
		l.UpdateDefaultInterface(p.iface.Name, int32(p.iface.Index), false, false)
	}
}

func (p *platform) GetInterfaces() (libbox.NetworkInterfaceIterator, error) {
	return &ifaceIterator{list: []*libbox.NetworkInterface{{
		Index: int32(p.iface.Index),
		MTU:   int32(p.iface.MTU),
		Name:  p.iface.Name,
		Type:  libbox.InterfaceTypeWIFI,
	}}}, nil
}

type ifaceIterator struct{ list []*libbox.NetworkInterface }

func (it *ifaceIterator) HasNext() bool { return len(it.list) > 0 }

func (it *ifaceIterator) Next() *libbox.NetworkInterface {
	n := it.list[0]
	it.list = it.list[1:]
	return n
}

func (p *platform) UnderNetworkExtension() bool                 { return true }
func (p *platform) IncludeAllNetworks() bool                    { return true }
func (p *platform) UsePlatformAutoDetectInterfaceControl() bool { return false }
func (p *platform) AutoDetectInterfaceControl(int32) error      { return nil }
func (p *platform) UseProcFS() bool                             { return false }
func (p *platform) LocalDNSTransport() libbox.LocalDNSTransport { return nil }
func (p *platform) ReadWIFIState() *libbox.WIFIState            { return nil }
func (p *platform) ClearDNSCache()                              {}
func (p *platform) RegisterMyInterface(string)                  {}
func (p *platform) UsePlatformShell() bool                      { return false }
func (p *platform) UsePlatformBridge() bool                     { return false }
func (p *platform) TailscaleHostname() string                   { return "" }

func (p *platform) FindConnectionOwner(int32, string, int32, string, int32) (*libbox.ConnectionOwner, error) {
	return nil, errUnsupported
}
func (p *platform) SendNotification(*libbox.Notification) error { return nil }
func (p *platform) CancelNotification(string, int32) error      { return nil }
func (p *platform) StartNeighborMonitor(libbox.NeighborUpdateListener) error {
	return errUnsupported
}
func (p *platform) CloseNeighborMonitor(libbox.NeighborUpdateListener) error { return nil }
func (p *platform) CheckPlatformShell() error                                { return errUnsupported }
func (p *platform) OpenShellSession(*libbox.PlatformUser, string, libbox.StringIterator, string, int32, int32) (libbox.ShellSession, error) {
	return nil, errUnsupported
}
func (p *platform) LookupUser(string) (*libbox.PlatformUser, error) { return nil, errUnsupported }
func (p *platform) LookupSFTPServer() (string, error)               { return "", errUnsupported }
func (p *platform) ReadSystemSSHHostKey() (string, error)           { return "", errUnsupported }
func (p *platform) CreateBridge(*libbox.BridgeOptions) (libbox.BridgeSession, error) {
	return nil, errUnsupported
}

// RestartService is how radiance asks the extension to rebuild the tunnel; the
// harness has no extension to restart, so a scenario that triggers it leaves
// the tunnel in an error state.
func (p *platform) RestartService() error {
	slog.Error("iosmem: RestartService called")
	return errUnsupported
}

func (p *platform) PostServiceClose() {}
