//go:build !windows || novpn

package vpn

func attachForwardingGuard(*tunnel) {}
