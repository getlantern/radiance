//go:build with_wireguard && with_gvisor

package vpn

import (
	"net/netip"
	"testing"
	"time"

	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/servers"
)

// TestLanternEndpointTags covers endpoints separately because they take no
// client info, so only the tunnel's own list says one is Lantern's.
func TestLanternEndpointTags(t *testing.T) {
	tun := startPolicyTestTunnel(t)
	const tag, key = "wg", "YAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk="
	add := func(lantern bool) {
		require.NoError(t, tun.addOutbounds(servers.ServerList{Servers: []*servers.Server{{
			Tag: tag, Type: C.TypeWireGuard, IsLantern: lantern,
			Options: O.Endpoint{Tag: tag, Type: C.TypeWireGuard, Options: &O.WireGuardEndpointOptions{
				Address:    []netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")},
				PrivateKey: key,
			}},
		}}}))
	}
	isLantern := func() bool {
		_, ok := tun.lanternTags.Load(tag)
		return ok
	}
	add(true)
	assert.True(t, isLantern())
	require.NoError(t, tun.removeOutbounds([]string{tag}))
	assert.False(t, isLantern())
	require.Eventually(t, func() bool { return tun.liveOutbound(tag) == nil }, 10*time.Second, 50*time.Millisecond)
	add(false)
	assert.False(t, isLantern())
}
