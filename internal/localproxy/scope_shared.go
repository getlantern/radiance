//go:build !android || novpn

package localproxy

// InstanceScoped reports whether the VPN owns per-instance listener addresses.
const InstanceScoped = false
