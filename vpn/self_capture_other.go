//go:build !windows && !novpn

package vpn

import (
	"errors"
	"log/slog"
	"net/netip"
)

func ownedBySelf(string, netip.AddrPort) (bool, error) {
	return false, errors.ErrUnsupported
}

func logNetworkSnapshot(*slog.Logger, []int) {}
