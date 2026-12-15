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
			glamourDetour("glamour-1", `{"rules":[]}`),
		}},
		NonSelectableOutbounds: []string{"glamour-1", "glamour-missing"},
	}
	list := serverListFromConfig(cfg)
	got := map[string]*servers.Server{}
	for _, s := range list.Servers {
		got[s.Tag] = s
	}
	assert.ElementsMatch(t, []string{"shaped", "chained", "plain"}, list.Tags())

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
