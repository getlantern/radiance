package backend

import (
	"slices"
	"strings"
	"testing"

	sbC "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"

	"github.com/getlantern/radiance/config"
	"github.com/getlantern/radiance/servers"
	"github.com/getlantern/radiance/vpn"
)

func glamourDetour(tag, spec string) option.Outbound {
	return option.Outbound{Type: lbC.TypeGlamour, Tag: tag, Options: &lbO.GlamourOutboundOptions{Spec: spec}}
}

func glamourVia(tag, detour string) option.Outbound {
	o := glamourDetour(tag, `{}`)
	o.Options.(*lbO.GlamourOutboundOptions).Detour = detour
	return o
}

func proxyVia(tag, detour string) option.Outbound {
	return option.Outbound{Type: sbC.TypeHTTP, Tag: tag, Options: &option.HTTPOutboundOptions{
		DialerOptions: option.DialerOptions{Detour: detour},
		ServerOptions: option.ServerOptions{Server: "192.0.2.1", ServerPort: 443},
	}}
}

// A server that dials through a non-selectable outbound carries an addressed
// copy of it; one whose detour the config lacks is dropped; one that dials
// through another selectable server is left as it was.
func TestServerListFromConfigAttachesDetours(t *testing.T) {
	cfg := &config.Config{
		Options: option.Options{Outbounds: []option.Outbound{
			proxyVia("shaped", "glamour-1"),
			proxyVia("stranded", "glamour-missing"),
			proxyVia("chained", "plain"),
			proxyVia("plain", ""),
			proxyVia("shaped-chain", "glamour-2"),
			glamourDetour("glamour-1", `{"rules":[]}`),
			glamourVia("glamour-2", "plain"),
		}},
		NonSelectableOutbounds: []string{"glamour-1", "glamour-2", "glamour-missing"},
	}
	list := serverListFromConfig(cfg)
	got := map[string]*servers.Server{}
	for _, s := range list.Servers {
		got[s.Tag] = s
	}
	assert.ElementsMatch(t, []string{"shaped", "chained", "plain", "shaped-chain"}, list.Tags())
	assert.Empty(t, got["shaped-chain"].Detours, "a chain that reaches another server is left as the config has it")
	assert.Equal(t, "glamour-2", servers.DetourOf(got["shaped-chain"].Options.(option.Outbound)))

	shaped := got["shaped"]
	require.Len(t, shaped.Detours, 1)
	assert.True(t, strings.HasPrefix(shaped.Detours[0].Tag, "glamour-1~"), shaped.Detours[0].Tag)
	assert.Equal(t, shaped.Detours[0].Tag, servers.DetourOf(shaped.Options.(option.Outbound)))
	assert.Equal(t, "glamour-1", servers.DetourOf(cfg.Options.Outbounds[0]), "the config is left alone")

	assert.Empty(t, got["chained"].Detours)
	assert.Equal(t, "plain", servers.DetourOf(got["chained"].Options.(option.Outbound)))
}

// The box gets each managed server's detours, kept out of the groups; a
// server the config still offers takes the managed copy, which dials through
// them; the config's slices are not changed.
func TestAppendManagedServerOptionsAddsDetours(t *testing.T) {
	cfg := &config.Config{
		Options: option.Options{Outbounds: []option.Outbound{
			proxyVia("current", "glamour-1"),
			glamourDetour("glamour-1", `{"rules":[]}`),
		}},
		NonSelectableOutbounds: []string{"glamour-1"},
	}
	managed := serverListFromConfig(cfg).Servers
	// A server an older config offered, with a detour the current one lacks.
	old, oldDetours, err := servers.WithDetours(proxyVia("retained", "glamour-0"),
		map[string]option.Outbound{"glamour-0": glamourDetour("glamour-0", `{"rules":[0]}`)})
	require.NoError(t, err)
	managed = append(managed, &servers.Server{Tag: "retained", Type: sbC.TypeHTTP, IsLantern: true, Options: old, Detours: oldDetours})
	cfgOutbounds := slices.Clone(cfg.Options.Outbounds)

	bOptions := vpn.BoxOptions{Options: cfg.Options, NonSelectableOutbounds: cfg.NonSelectableOutbounds}
	appendManagedServerOptions(&bOptions, managed)

	byTag := map[string]option.Outbound{}
	for _, o := range bOptions.Options.Outbounds {
		byTag[o.Tag] = o
	}
	current := managed[0]
	assert.Contains(t, byTag, current.Detours[0].Tag)
	assert.Contains(t, byTag, oldDetours[0].Tag, "a retained server's detour is in the box")
	assert.Equal(t, current.Detours[0].Tag, servers.DetourOf(byTag["current"]), "the managed copy replaced the config's")
	assert.ElementsMatch(t, []string{current.Detours[0].Tag, oldDetours[0].Tag}, bOptions.ServerDetours)
	assert.Equal(t, cfgOutbounds, cfg.Options.Outbounds, "the config's outbounds were changed")
	assert.Equal(t, []string{"glamour-1"}, cfg.NonSelectableOutbounds)
}

// A server whose detour's options change under the same tags is refreshed,
// as a helper is, so the new shaping spec reaches the client: its detour tag
// names the detour's content, so it arrives as new options.
func TestConfigUpdateRefreshesAServerWhoseDetourChanged(t *testing.T) {
	r := newPersonalProxiesBackend(t)
	offer := func(spec string) *servers.Server {
		return serverListFromConfig(&config.Config{
			Options: option.Options{Outbounds: []option.Outbound{
				proxyVia("shaped", "glamour-1"), glamourDetour("glamour-1", spec),
			}},
			NonSelectableOutbounds: []string{"glamour-1"},
		}).Servers[0]
	}
	first, second := offer(`{"rules":[1]}`), offer(`{"rules":[2]}`)
	require.NotEqual(t, first.Detours[0].Tag, second.Detours[0].Tag)

	require.NoError(t, r.updateServers(servers.ServerList{Servers: []*servers.Server{first}}, true))
	require.NoError(t, r.updateServers(servers.ServerList{Servers: []*servers.Server{second}}, true))
	stored, ok := r.srvManager.GetServerByTag("shaped")
	require.True(t, ok)
	require.Len(t, stored.Detours, 1)
	assert.Equal(t, second.Detours[0].Tag, stored.Detours[0].Tag, "the new spec was not stored")
	assert.Equal(t, second.Detours[0].Tag, servers.DetourOf(stored.Options.(option.Outbound)))
}

// An endpoint server's detours go into the box too.
func TestAppendManagedServerOptionsAddsEndpointDetours(t *testing.T) {
	d := glamourDetour("g~0123456789ab", `{}`)
	ep := &servers.Server{Tag: "wg", Type: "wireguard", IsLantern: true,
		Options: option.Endpoint{Tag: "wg", Type: "wireguard"}, Detours: []option.Outbound{d}}
	bOptions := vpn.BoxOptions{}
	appendManagedServerOptions(&bOptions, []*servers.Server{ep})
	assert.Equal(t, []string{d.Tag}, bOptions.ServerDetours)
	require.Len(t, bOptions.Options.Outbounds, 1)
	assert.Equal(t, d.Tag, bOptions.Options.Outbounds[0].Tag)
}

// An evicted server stays evicted even when it arrives with new detours.
func TestEvictionWinsOverADetourRefresh(t *testing.T) {
	r := newPersonalProxiesBackend(t)
	offer := func(spec string) *servers.Server {
		return serverListFromConfig(&config.Config{
			Options: option.Options{Outbounds: []option.Outbound{
				proxyVia("shaped", "glamour-1"), glamourDetour("glamour-1", spec),
			}},
			NonSelectableOutbounds: []string{"glamour-1"},
		}).Servers[0]
	}
	require.NoError(t, r.updateServers(servers.ServerList{Servers: []*servers.Server{offer(`{"rules":[1]}`)}}, true))
	stored, ok := r.srvManager.GetServerByTag("shaped")
	require.True(t, ok)
	stored.SelectionHistory = &servers.SelectionHistory{HardDemoted: true}
	require.NoError(t, r.srvManager.AddServers(servers.ServerList{Servers: []*servers.Server{stored}}, true))

	require.NoError(t, r.updateServers(servers.ServerList{Servers: []*servers.Server{offer(`{"rules":[2]}`)}}, true))
	_, ok = r.srvManager.GetServerByTag("shaped")
	assert.False(t, ok, "a hard-demoted server came back with its new detours")
}

// A server whose detours end is refreshed, so turning shaping off reaches the
// client; one whose new detour this client leaves as the config has it keeps
// its stored copy, which still carries its own.
func TestDetourRefreshWhenShapingEnds(t *testing.T) {
	shaped := serverListFromConfig(&config.Config{
		Options: option.Options{Outbounds: []option.Outbound{
			proxyVia("s", "glamour-1"), glamourDetour("glamour-1", `{}`),
		}},
		NonSelectableOutbounds: []string{"glamour-1"},
	}).Servers[0]
	direct := &servers.Server{Tag: "s", Type: sbC.TypeHTTP, IsLantern: true, Options: proxyVia("s", "")}
	unmanaged := &servers.Server{Tag: "s", Type: sbC.TypeHTTP, IsLantern: true, Options: proxyVia("s", "glamour-2")}
	assert.True(t, detoursChanged(shaped, direct), "turning shaping off must reach the client")
	assert.False(t, detoursChanged(shaped, unmanaged))
	assert.True(t, detoursChanged(direct, shaped))
	assert.False(t, detoursChanged(direct, direct))
}

// A server whose detour tag another outbound already holds is left out of the
// box, rather than dial through that outbound.
func TestAppendManagedServerOptionsRefusesATakenDetourTag(t *testing.T) {
	out, detours, err := servers.WithDetours(proxyVia("shaped", "g"),
		map[string]option.Outbound{"g": glamourDetour("g", `{}`)})
	require.NoError(t, err)
	shaped := &servers.Server{Tag: "shaped", Type: sbC.TypeHTTP, IsLantern: true, Options: out, Detours: detours}
	twin := &servers.Server{Tag: "twin", Type: sbC.TypeHTTP, IsLantern: true,
		Options: func() option.Outbound { o := out; o.Tag = "twin"; return o }(), Detours: detours}
	impostor := proxyVia(detours[0].Tag, "")

	bOptions := vpn.BoxOptions{Options: option.Options{Outbounds: []option.Outbound{impostor}}}
	appendManagedServerOptions(&bOptions, []*servers.Server{shaped})
	assert.Equal(t, []string{detours[0].Tag}, outboundTags(bOptions.Options.Outbounds), "the server was let in to dial through another outbound")
	assert.Empty(t, bOptions.ServerDetours)

	bOptions = vpn.BoxOptions{}
	appendManagedServerOptions(&bOptions, []*servers.Server{shaped, twin})
	assert.ElementsMatch(t, []string{detours[0].Tag, "shaped", "twin"}, outboundTags(bOptions.Options.Outbounds),
		"two servers share one detour")
	assert.Equal(t, []string{detours[0].Tag}, bOptions.ServerDetours)
}
