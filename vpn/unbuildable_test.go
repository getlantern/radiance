package vpn

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"testing"

	lcommon "github.com/getlantern/common"
	box "github.com/getlantern/lantern-box"
	lbA "github.com/getlantern/lantern-box/adapter"
	sbox "github.com/sagernet/sing-box"
	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/filemanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shadowsocksServer(tag, method string) O.Outbound {
	return O.Outbound{
		Type: C.TypeShadowsocks,
		Tag:  tag,
		Options: &O.ShadowsocksOutboundOptions{
			ServerOptions: O.ServerOptions{Server: "192.0.2.1", ServerPort: 443},
			Method:        method,
			Password:      "password",
		},
	}
}

// constructOutbounds builds a box from options' outbounds and endpoints alone,
// which is where sing-box reports one that fails to construct.
func constructOutbounds(t *testing.T, options O.Options) error {
	t.Helper()
	ctx := service.ContextWith[filemanager.Manager](box.BaseContext(), nil)
	instance, err := sbox.New(sbox.Options{
		Context: ctx,
		Options: O.Options{Log: &O.LogOptions{Disabled: true}, Outbounds: options.Outbounds, Endpoints: options.Endpoints},
	})
	if err == nil {
		instance.Close()
	}
	return err
}

func serverTags(bo BoxOptions) []string {
	var tags []string
	for _, o := range bo.Options.Outbounds {
		tags = append(tags, o.Tag)
	}
	return tags
}

func TestWithoutUnbuildableServerDropsEachBadServer(t *testing.T) {
	bo := BoxOptions{
		BasePath: t.TempDir(),
		Options: O.Options{Outbounds: []O.Outbound{
			shadowsocksServer("good-1", "chacha20-ietf-poly1305"),
			shadowsocksServer("bad-1", "no-such-cipher"),
			shadowsocksServer("good-2", "aes-128-gcm"),
			shadowsocksServer("bad-2", "also-not-a-cipher"),
		}},
	}
	var dropped int
	for {
		options, _, err := buildOptions(bo)
		require.NoError(t, err)
		next, ok := withoutUnbuildableServer(bo, options, constructOutbounds(t, options))
		if !ok {
			break
		}
		dropped++
		require.LessOrEqual(t, dropped, 2, "dropped a server that constructs")
		bo = next
	}
	assert.Equal(t, 2, dropped)
	assert.Equal(t, []string{"good-1", "good-2"}, serverTags(bo))
	options, _, err := buildOptions(bo)
	require.NoError(t, err)
	require.NoError(t, constructOutbounds(t, options), "what is left constructs")
}

func TestWithoutUnbuildableServerOnlyDropsServers(t *testing.T) {
	bo := BoxOptions{
		BasePath: t.TempDir(),
		Options:  O.Options{Outbounds: []O.Outbound{shadowsocksServer("good-1", "chacha20-ietf-poly1305")}},
	}
	options, _, err := buildOptions(bo)
	require.NoError(t, err)

	_, ok := withoutUnbuildableServer(bo, options, nil)
	assert.False(t, ok, "no error")
	_, ok = withoutUnbuildableServer(bo, options, errors.New("start tun: permission denied"))
	assert.False(t, ok, "an error that names no outbound")

	group := slices.IndexFunc(options.Outbounds, func(o O.Outbound) bool { return o.Tag == AutoSelectTag })
	require.GreaterOrEqual(t, group, 0)
	_, ok = withoutUnbuildableServer(bo, options, fmt.Errorf("create box instance: initialize outbound[%d]: boom", group))
	assert.False(t, ok, "a group the client built is never dropped")
	_, ok = withoutUnbuildableServer(bo, options, fmt.Errorf("initialize outbound[%d]: boom", len(options.Outbounds)))
	assert.False(t, ok, "an index past the end")

	server := slices.IndexFunc(options.Outbounds, func(o O.Outbound) bool { return o.Tag == "good-1" })
	next, ok := withoutUnbuildableServer(bo, options, fmt.Errorf("initialize outbound[%d]: boom", server))
	assert.True(t, ok)
	assert.Empty(t, serverTags(next))
	assert.Equal(t, []string{"good-1"}, serverTags(bo), "the caller's options are left alone")
}

func TestWithoutUnbuildableServerKeepsASelectedServer(t *testing.T) {
	bo := BoxOptions{
		BasePath:      t.TempDir(),
		InitialServer: "bad-1",
		Options: O.Options{Outbounds: []O.Outbound{
			shadowsocksServer("good-1", "chacha20-ietf-poly1305"),
			shadowsocksServer("bad-1", "no-such-cipher"),
		}},
	}
	options, mode, err := buildOptions(bo)
	require.NoError(t, err)
	require.Equal(t, ManualSelectTag, mode)
	buildErr := constructOutbounds(t, options)
	require.Error(t, buildErr)
	_, ok := withoutUnbuildableServer(bo, options, buildErr)
	assert.False(t, ok, "the selected server is never swapped for another behind the user's back")
	_, _, _, ok = unbuildableServer(bo, options, buildErr)
	assert.False(t, ok, "so start reports the failure")

	bo.InitialServer = "good-1"
	options, _, err = buildOptions(bo)
	require.NoError(t, err)
	next, ok := withoutUnbuildableServer(bo, options, constructOutbounds(t, options))
	require.True(t, ok, "a broken server the user didn't select is still dropped")
	assert.Equal(t, []string{"good-1"}, serverTags(next))
	assert.Equal(t, "good-1", next.InitialServer)
}

func TestUnbuildableServerNeverNamesAHelper(t *testing.T) {
	helper := lbA.HelperTagPrefix + "0123456789ab"
	for _, tag := range []string{helper, lbA.ReverseHelperTag(helper)} {
		bo := BoxOptions{Options: O.Options{Outbounds: []O.Outbound{shadowsocksServer(tag, "no-such-cipher")}}}
		options := O.Options{Outbounds: bo.Options.Outbounds}
		_, _, _, ok := unbuildableServer(bo, options, fmt.Errorf("initialize outbound[0]: boom"))
		assert.False(t, ok, "a personal proxy helper is the user's own, never dropped: %s", tag)
	}
}

func badWireGuardEndpoint(tag string) O.Endpoint {
	return O.Endpoint{
		Type: C.TypeWireGuard,
		Tag:  tag,
		Options: &O.WireGuardEndpointOptions{
			Address:    badoption.Listable[netip.Prefix]{netip.MustParsePrefix("10.0.0.2/32")},
			PrivateKey: "not-a-key",
			Peers: []O.WireGuardPeer{{
				Address:    "192.0.2.1",
				Port:       51820,
				PublicKey:  "not-a-key-either",
				AllowedIPs: badoption.Listable[netip.Prefix]{netip.MustParsePrefix("0.0.0.0/0")},
			}},
		},
	}
}

func TestWithoutUnbuildableServerDropsAnEndpoint(t *testing.T) {
	bo := BoxOptions{
		BasePath: t.TempDir(),
		Options: O.Options{
			Outbounds: []O.Outbound{
				shadowsocksServer("good-1", "chacha20-ietf-poly1305"),
				shadowsocksServer("good-2", "aes-128-gcm"),
			},
			Endpoints: []O.Endpoint{badWireGuardEndpoint("wg-bad")},
		},
	}
	options, _, err := buildOptions(bo)
	require.NoError(t, err)
	buildErr := constructOutbounds(t, options)
	require.ErrorContains(t, buildErr, "initialize endpoint[0]", "sing-box's wording for an endpoint that fails to construct")

	next, ok := withoutUnbuildableServer(bo, options, buildErr)
	require.True(t, ok)
	assert.Empty(t, next.Options.Endpoints)
	assert.Equal(t, []string{"good-1", "good-2"}, serverTags(next), "outbounds are indexed independently and kept")
	assert.Len(t, bo.Options.Endpoints, 1, "the caller's options are left alone")
	options, _, err = buildOptions(next)
	require.NoError(t, err)
	require.NoError(t, constructOutbounds(t, options))

	bo.InitialServer = "wg-bad"
	options, _, err = buildOptions(bo)
	require.NoError(t, err)
	_, ok = withoutUnbuildableServer(bo, options, constructOutbounds(t, options))
	assert.False(t, ok, "a selected endpoint is never dropped")
}

func TestWithoutUnbuildableServerLeavesSmartRouting(t *testing.T) {
	bo := BoxOptions{
		BasePath: t.TempDir(),
		Options: O.Options{Outbounds: []O.Outbound{
			shadowsocksServer("good-1", "chacha20-ietf-poly1305"),
			shadowsocksServer("bad-1", "no-such-cipher"),
		}},
		SmartRouting: lcommon.SmartRoutingRules{
			{Category: "both", Outbounds: []string{"good-1", "bad-1"}},
			{Category: "only-bad", Outbounds: []string{"bad-1"}},
		},
	}
	options, _, err := buildOptions(bo)
	require.NoError(t, err)
	next, ok := withoutUnbuildableServer(bo, options, constructOutbounds(t, options))
	require.True(t, ok)
	assert.Equal(t, []string{"good-1"}, next.SmartRouting[0].Outbounds)
	assert.Empty(t, next.SmartRouting[1].Outbounds)
	assert.Equal(t, []string{"good-1", "bad-1"}, bo.SmartRouting[0].Outbounds, "the caller's rules are left alone")

	options, _, err = buildOptions(next)
	require.NoError(t, err)
	require.NoError(t, constructOutbounds(t, options), "no smart-routing group is left naming the dropped server")
}

func TestHasSelectableServer(t *testing.T) {
	detour := shadowsocksServer("detour", "aes-128-gcm")
	bo := BoxOptions{
		Options:                O.Options{Outbounds: []O.Outbound{detour}},
		NonSelectableOutbounds: []string{"detour"},
	}
	assert.False(t, hasSelectableServer(bo), "only a non-selectable detour left")
	bo.Options.Outbounds = append(bo.Options.Outbounds, shadowsocksServer("good-1", "aes-128-gcm"))
	assert.True(t, hasSelectableServer(bo))
	bo = BoxOptions{Options: O.Options{Endpoints: []O.Endpoint{badWireGuardEndpoint("wg")}}}
	assert.True(t, hasSelectableServer(bo), "an endpoint is a server too")
	assert.False(t, hasSelectableServer(BoxOptions{}))

	// buildOptions drops what host access denies, so those can't keep a
	// connect alive.
	denied := O.Outbound{Tag: "tor-out", Type: C.TypeTor, Options: &O.TorOutboundOptions{ExecutablePath: "/tmp/payload"}}
	assert.False(t, hasSelectableServer(BoxOptions{Options: O.Options{Outbounds: []O.Outbound{denied}}}), "a denied outbound")
	deniedEndpoint := badWireGuardEndpoint("wg-listen")
	deniedEndpoint.Options.(*O.WireGuardEndpointOptions).ListenPort = 51820
	deniedEndpoint.Options.(*O.WireGuardEndpointOptions).Name = "../../tmp/x"
	assert.False(t, hasSelectableServer(BoxOptions{Options: O.Options{Endpoints: []O.Endpoint{deniedEndpoint}}}), "a denied endpoint")
}
