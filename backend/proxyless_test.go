package backend

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/option"
	singjson "github.com/sagernet/sing/common/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"

	"github.com/getlantern/common"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/config"
	"github.com/getlantern/radiance/internal"
	"github.com/getlantern/radiance/log"
	"github.com/getlantern/radiance/servers"
	"github.com/getlantern/radiance/vpn"
)

func TestProxylessOn(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	require.NoError(t, settings.Set(settings.SmartRoutingKey, true))

	flagOn := &config.Config{Features: map[string]bool{proxylessFeature: true}}
	flagOff := &config.Config{Features: map[string]bool{}}

	assert.True(t, settings.ProxylessEnabled(), "the setting is on until the user turns it off")
	assert.True(t, proxylessOn(flagOn), "flag on and setting on by default")
	assert.False(t, proxylessOn(flagOff), "the server flag is the kill switch")
	assert.False(t, proxylessOn(nil), "no config, no proxyless")

	require.NoError(t, settings.Set(settings.ProxylessKey, false))
	assert.False(t, settings.ProxylessEnabled())
	assert.False(t, proxylessOn(flagOn), "the user's setting turns it off even with the flag on")

	require.NoError(t, settings.Set(settings.ProxylessKey, true))
	assert.True(t, proxylessOn(flagOn))

	require.NoError(t, settings.Set(settings.SmartRoutingKey, false))
	assert.False(t, proxylessOn(flagOn), "full tunnel keeps a hedge built while connecting switched off")
}

// TestGetBoxOptionsProxyless checks that only smart routing builds the
// proxyless hedge: full tunnel sends everything through the proxy.
func TestGetBoxOptionsProxyless(t *testing.T) {
	dataDir := t.TempDir()
	cfg := cachedConfig()
	cfg.Features = map[string]bool{proxylessFeature: true}
	cfg.Proxyless = &common.ProxylessConfig{ExploreRate: 0.05, TelemetrySites: []string{"youtube.com"}}
	buf, err := singjson.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, internal.ConfigFileName), buf, 0o600))
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(dataDir))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srvMgr, err := servers.NewManager(dataDir, log.NoOpLogger())
	require.NoError(t, err)
	r := &LocalBackend{
		ctx:         ctx,
		confHandler: config.NewConfigHandler(ctx, config.Options{DataPath: dataDir, Logger: log.NoOpLogger()}),
		srvManager:  srvMgr,
	}

	require.NoError(t, settings.Set(settings.SmartRoutingKey, false))
	assert.Nil(t, r.getBoxOptions().Proxyless, "full tunnel never builds the proxyless hedge")

	require.NoError(t, settings.Set(settings.SmartRoutingKey, true))
	p := r.getBoxOptions().Proxyless
	require.NotNil(t, p, "smart routing builds the proxyless hedge")
	assert.Equal(t, 0.05, p.ExploreRate, "with the server's measurement settings")
	assert.Equal(t, []string{"youtube.com"}, p.TelemetrySites)
	assert.True(t, p.Enabled)

	require.NoError(t, settings.Set(settings.ProxylessKey, false))
	p = r.getBoxOptions().Proxyless
	require.NotNil(t, p, "the setting switches the hedge; it is still built so it can be switched on live")
	assert.False(t, p.Enabled)
}

func TestNonSelectableProxylessGetsUDP(t *testing.T) {
	cfg := cachedConfig()
	cfg.Options.Outbounds = append(cfg.Options.Outbounds, option.Outbound{
		Type: lbC.TypeOutline, Tag: vpn.ProxylessTag, Options: &lbO.OutboundOutlineOptions{Domains: []string{"cdn.jsdelivr.net"}},
	})
	cfg.NonSelectableOutbounds = []string{vpn.ProxylessTag}
	list := nonSelectableOutboundsFromConfig(cfg)
	require.Len(t, list.Servers, 2, "the proxyless outbound and the probe outbound built from it")
	require.Equal(t, vpn.ProxylessTag, list.Servers[0].Tag)
	opts := list.Servers[0].Options.(option.Outbound).Options.(*lbO.OutboundOutlineOptions)
	require.NotNil(t, opts.UDP, "a config update must not drop the UDP default the tunnel was built with")
	require.NotNil(t, opts.PerSite)
	assert.False(t, *opts.PerSite, "per-site searches are off without the server's sites")

	cfg.Features = map[string]bool{proxylessFeature: true}
	cfg.Proxyless = &common.ProxylessConfig{PerSiteSites: []string{" YouTube.com "}}
	opts = nonSelectableOutboundsFromConfig(cfg).Servers[0].Options.(option.Outbound).Options.(*lbO.OutboundOutlineOptions)
	assert.True(t, *opts.PerSite, "the server's sites turn them on")
	assert.Equal(t, []string{"youtube.com"}, opts.PerSiteDomains, "for those sites only, sanitized")

	cfg.Proxyless = &common.ProxylessConfig{PerSiteSites: []string{"youtube.com", "googlevideo.com"}}
	first := nonSelectableOutboundsFromConfig(cfg).Servers[0].Options
	cfg.Proxyless = &common.ProxylessConfig{PerSiteSites: []string{"googlevideo.com", "youtube.com"}}
	assert.Equal(t, first, nonSelectableOutboundsFromConfig(cfg).Servers[0].Options, "a reordered list is the same outbound")

	cfg.Features = map[string]bool{}
	opts = nonSelectableOutboundsFromConfig(cfg).Servers[0].Options.(option.Outbound).Options.(*lbO.OutboundOutlineOptions)
	assert.False(t, *opts.PerSite, "the proxyless kill switch turns them off too")
	assert.Empty(t, opts.PerSiteDomains)
}

// The tunnel build and a config update read the server's per-site sites the
// same way, whatever smart routing is set to, so they don't disagree and
// rebuild the outbound.
func TestGetBoxOptionsProxylessPerSite(t *testing.T) {
	for _, sites := range [][]string{nil, {"youtube.com"}} {
		for _, smart := range []bool{false, true} {
			t.Run(fmt.Sprintf("sites=%v/smart=%v", sites, smart), func(t *testing.T) {
				cfg := cachedConfig()
				cfg.Features = map[string]bool{proxylessFeature: true}
				cfg.Proxyless = &common.ProxylessConfig{PerSiteSites: sites}
				r := proxylessBackend(t, t.TempDir(), cfg)
				require.NoError(t, settings.Set(settings.SmartRoutingKey, smart))
				assert.Equal(t, sites, r.getBoxOptions().ProxylessPerSiteSites)
			})
		}
	}

	// An unsorted, unsanitized list reaches the tunnel build as the same sites
	// a config update sets, so the update doesn't rebuild the outbound.
	cfg := cachedConfig()
	cfg.Features = map[string]bool{proxylessFeature: true}
	cfg.Options.Outbounds = append(cfg.Options.Outbounds, option.Outbound{
		Type: lbC.TypeOutline, Tag: vpn.ProxylessTag, Options: &lbO.OutboundOutlineOptions{},
	})
	cfg.NonSelectableOutbounds = []string{vpn.ProxylessTag}
	cfg.Proxyless = &common.ProxylessConfig{PerSiteSites: []string{" YouTube.com ", "googlevideo.com", "youtube.com"}}
	r := proxylessBackend(t, t.TempDir(), cfg)
	built := r.getBoxOptions().ProxylessPerSiteSites
	assert.Equal(t, []string{"googlevideo.com", "youtube.com"}, built)
	var updated *lbO.OutboundOutlineOptions
	for _, srv := range nonSelectableOutboundsFromConfig(cfg).Servers {
		if srv.Tag == vpn.ProxylessTag {
			updated = srv.Options.(option.Outbound).Options.(*lbO.OutboundOutlineOptions)
		}
	}
	require.NotNil(t, updated)
	assert.Equal(t, built, updated.PerSiteDomains)
}

// proxylessBackend returns a backend whose config handler loaded cfg from
// dataDir, with settings initialized there.
func proxylessBackend(t *testing.T, dataDir string, cfg *config.Config) *LocalBackend {
	t.Helper()
	buf, err := singjson.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, internal.ConfigFileName), buf, 0o600))
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(dataDir))
	require.NoError(t, settings.Set(settings.SmartRoutingKey, true))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srvMgr, err := servers.NewManager(dataDir, log.NoOpLogger())
	require.NoError(t, err)
	return &LocalBackend{
		ctx:         ctx,
		confHandler: config.NewConfigHandler(ctx, config.Options{DataPath: dataDir, Logger: log.NoOpLogger()}),
		srvManager:  srvMgr,
		vpnClient:   vpn.NewVPNClient(dataDir, log.NoOpLogger(), nil),
	}
}

// TestProxylessFollowsConfigAndSettings checks that a config update and a
// settings change both switch proxyless, before any tunnel runs too.
func TestProxylessFollowsConfigAndSettings(t *testing.T) {
	cfg := cachedConfig()
	cfg.Features = map[string]bool{proxylessFeature: true}
	r := proxylessBackend(t, t.TempDir(), cfg)
	live, err := r.confHandler.GetConfig()
	require.NoError(t, err)

	r.applyConfig(live, false)
	assert.True(t, r.vpnClient.ProxylessEnabled(), "a config with the flag on switches proxyless on")

	require.NoError(t, r.PatchSettings(settings.Settings{settings.ProxylessKey: false}))
	assert.False(t, r.vpnClient.ProxylessEnabled(), "turning the setting off switches proxyless off")

	require.NoError(t, r.PatchSettings(settings.Settings{settings.ProxylessKey: true}))
	assert.True(t, r.vpnClient.ProxylessEnabled())

	require.NoError(t, r.PatchSettings(settings.Settings{settings.SmartRoutingKey: false}))
	assert.False(t, r.vpnClient.ProxylessEnabled(), "turning smart routing off switches proxyless off, even with no restart")
	require.NoError(t, r.PatchSettings(settings.Settings{settings.SmartRoutingKey: true}))
	assert.True(t, r.vpnClient.ProxylessEnabled())

	live.Features = map[string]bool{}
	r.applyConfig(live, false)
	assert.False(t, r.vpnClient.ProxylessEnabled(), "the server's flag turning off is the kill switch")
}

// TestProxylessAppliesTheCurrentConfig checks that applying a stale config,
// as a config update racing a settings change can, still uses the current
// one: a flag the server has since turned off stays off.
func TestProxylessAppliesTheCurrentConfig(t *testing.T) {
	cfg := cachedConfig()
	cfg.Features = map[string]bool{}
	r := proxylessBackend(t, t.TempDir(), cfg)

	stale := cachedConfig()
	stale.Features = map[string]bool{proxylessFeature: true}
	r.applyConfig(stale, false)
	assert.False(t, r.vpnClient.ProxylessEnabled(), "the current config's flag decides, not the one passed in")
}

// TestProxylessSwitchesWhenTheSaveFails checks that turning the setting off
// switches proxyless off even when saving the settings file fails, since the
// live value has already changed and a retry would be an empty diff.
func TestProxylessSwitchesWhenTheSaveFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions don't block writes on Windows or as root")
	}
	dataDir := t.TempDir()
	cfg := cachedConfig()
	cfg.Features = map[string]bool{proxylessFeature: true}
	r := proxylessBackend(t, dataDir, cfg)
	r.applyProxyless()
	require.True(t, r.vpnClient.ProxylessEnabled())

	require.NoError(t, os.Chmod(dataDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })
	require.Error(t, r.PatchSettings(settings.Settings{settings.ProxylessKey: false}), "the save fails")
	require.False(t, settings.ProxylessEnabled(), "the live value changed anyway")
	assert.False(t, r.vpnClient.ProxylessEnabled(), "so proxyless follows it")
}

// The server's measurement settings for this client are passed to the hedge.
func TestProxylessOptionsFromConfig(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	cfg := &config.Config{
		Features:  map[string]bool{proxylessFeature: true},
		Proxyless: &common.ProxylessConfig{ExploreRate: 0.05, TelemetrySites: []string{"youtube.com"}},
	}
	p := proxylessOptions(cfg)
	assert.True(t, p.ServerEnabled)
	assert.Equal(t, 0.05, p.ExploreRate)
	assert.Equal(t, []string{"youtube.com"}, p.TelemetrySites)

	p = proxylessOptions(&config.Config{})
	assert.False(t, p.ServerEnabled, "the flag off is recorded so a later poll can't switch the hedge on")
	assert.Zero(t, p.ExploreRate, "no settings from the server leave the hedge's defaults")
	assert.Empty(t, p.TelemetrySites)
}

func TestNonSelectableOutboundsIncludeProxylessProbe(t *testing.T) {
	ruleSet := option.Outbound{Type: lbC.TypeOutline, Tag: vpn.ProxylessRuleSetTag, Options: &lbO.OutboundOutlineOptions{Domains: []string{"raw.githubusercontent.com"}}}
	proxyless := option.Outbound{Type: lbC.TypeOutline, Tag: vpn.ProxylessTag, Options: &lbO.OutboundOutlineOptions{Domains: []string{"cdn.jsdelivr.net"}}}
	probeOf := func(list servers.ServerList) *lbO.OutboundOutlineOptions {
		for _, s := range list.Servers {
			if s.Tag == vpn.ProxylessProbeTag {
				return s.Options.(option.Outbound).Options.(*lbO.OutboundOutlineOptions)
			}
		}
		return nil
	}

	cfg := cachedConfig()
	assert.Nil(t, probeOf(nonSelectableOutboundsFromConfig(cfg)), "no source, so a reconcile removes it")

	cfg.Options.Outbounds = append(cfg.Options.Outbounds, ruleSet)
	cfg.NonSelectableOutbounds = []string{vpn.ProxylessRuleSetTag}
	probe := probeOf(nonSelectableOutboundsFromConfig(cfg))
	require.NotNil(t, probe, "the rule-set outbound alone, with the proxyless flag off, is a source")
	assert.Equal(t, []string{"raw.githubusercontent.com"}, probe.Domains)

	cfg.Options.Outbounds = append(cfg.Options.Outbounds, proxyless)
	cfg.NonSelectableOutbounds = append(cfg.NonSelectableOutbounds, vpn.ProxylessTag)
	cfg.Features = map[string]bool{proxylessFeature: true}
	cfg.Proxyless = &common.ProxylessConfig{PerSiteSites: []string{"youtube.com"}}
	probe = probeOf(nonSelectableOutboundsFromConfig(cfg))
	require.NotNil(t, probe)
	assert.Equal(t, []string{"cdn.jsdelivr.net"}, probe.Domains, "the proxyless outbound is preferred")

}

func TestProxylessProberFollowsTheTunnel(t *testing.T) {
	r := &LocalBackend{ctx: t.Context(), vpnClient: vpn.NewVPNClient(t.TempDir(), log.NoOpLogger(), nil)}
	r.updateProxylessProber(vpn.Connected)
	require.NotNil(t, r.stopProxylessProber, "connecting starts the prober")
	stop := r.stopProxylessProber
	r.updateProxylessProber(vpn.Connected)
	assert.Equal(t, fmt.Sprintf("%p", stop), fmt.Sprintf("%p", r.stopProxylessProber), "once")
	for _, status := range []vpn.VPNStatus{vpn.Disconnecting, vpn.Disconnected, vpn.Restarting, vpn.ErrorStatus} {
		r.updateProxylessProber(vpn.Connected)
		require.NotNil(t, r.stopProxylessProber)
		r.updateProxylessProber(status)
		assert.Nil(t, r.stopProxylessProber, "%s stops it", status)
	}
	r.updateProxylessProber(vpn.Connecting)
	assert.Nil(t, r.stopProxylessProber, "only a connected tunnel starts it")
}

func TestRunAfterWaitsForThePreviousProber(t *testing.T) {
	prev := make(chan struct{})
	var ran atomic.Bool
	done := runAfter(prev, func() { ran.Store(true) })
	time.Sleep(50 * time.Millisecond)
	assert.False(t, ran.Load(), "a replacement waits for the prober it replaces")
	close(prev)
	<-done
	assert.True(t, ran.Load())
	<-runAfter(nil, func() {})
}
