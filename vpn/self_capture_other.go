//go:build !windows && !novpn

package vpn

import (
	"errors"
	"net/netip"
)

func ownedBySelf(string, netip.AddrPort) (bool, error) {
	return false, errors.ErrUnsupported
}

func logNetworkSnapshot([]int) {}
