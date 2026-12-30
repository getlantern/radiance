package backend

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	C "github.com/getlantern/common"

	"github.com/getlantern/radiance/common/settings"
)

func TestWithoutDirectRules(t *testing.T) {
	direct := C.SmartRoutingRule{Category: "direct", Outbounds: []string{"direct"}}
	proxied := C.SmartRoutingRule{Category: "streaming", Outbounds: []string{"srv-a", "srv-b"}}
	mixed := C.SmartRoutingRule{Category: "mixed", Outbounds: []string{"direct", "srv-a"}}
	padded := C.SmartRoutingRule{Category: "padded", Outbounds: []string{" direct", ""}}
	blank := C.SmartRoutingRule{Category: "blank", Outbounds: []string{" "}}
	rules := C.SmartRoutingRules{direct, proxied, mixed, padded, blank}

	got := withoutDirectRules(rules)
	assert.Equal(t, C.SmartRoutingRules{proxied, mixed, blank}, got,
		"rules whose outbounds are only direct, blank tags aside, are dropped")
	assert.Equal(t, C.SmartRoutingRules{direct, proxied, mixed, padded, blank}, rules, "the config's rules are left as they were")
	assert.Empty(t, withoutDirectRules(C.SmartRoutingRules{direct}))
}

func TestSkipDirectRulesSetting(t *testing.T) {
	cfg := cachedConfig()
	cfg.Features = map[string]bool{proxylessFeature: true}
	cfg.SmartRouting = C.SmartRoutingRules{{
		Category:  "direct",
		Outbounds: []string{"direct"},
		RuleSets:  C.RuleSets{{Tag: "smart-routing-us-common-direct", URL: "https://example.com/common.srs"}},
	}}
	r := proxylessBackend(t, t.TempDir(), cfg)

	opts := r.getBoxOptions()
	require.Len(t, opts.SmartRouting, 1, "off by default: the direct rule stays")

	require.NoError(t, settings.Set(settings.SmartRoutingSkipDirectKey, true))
	opts = r.getBoxOptions()
	assert.Empty(t, opts.SmartRouting, "on: the direct rule is dropped")
	require.NotNil(t, opts.Proxyless, "the hedge is still built")
	assert.True(t, opts.Proxyless.Enabled)
}

func TestSkipDirectRulesMustBeABool(t *testing.T) {
	r := proxylessBackend(t, t.TempDir(), cachedConfig())
	require.Error(t, r.PatchSettings(settings.Settings{settings.SmartRoutingSkipDirectKey: "on"}))
	assert.False(t, settings.GetBool(settings.SmartRoutingSkipDirectKey), "a non-bool isn't saved")
	require.NoError(t, r.PatchSettings(settings.Settings{settings.SmartRoutingSkipDirectKey: true}))
	assert.True(t, settings.GetBool(settings.SmartRoutingSkipDirectKey))
}

func TestDirectChinaIPs(t *testing.T) {
	for _, country := range []string{"CN", "HK", "MO", "US"} {
		t.Run(country, func(t *testing.T) {
			cfg := cachedConfig()
			cfg.Country = country
			r := proxylessBackend(t, t.TempDir(), cfg)
			assert.Equal(t, country == "CN", r.getBoxOptions().DirectChinaIPs)

			require.NoError(t, settings.Set(settings.SmartRoutingSkipDirectKey, true))
			assert.False(t, r.getBoxOptions().DirectChinaIPs)

			require.NoError(t, settings.Set(settings.SmartRoutingSkipDirectKey, false))
			require.NoError(t, settings.Set(settings.SmartRoutingKey, false))
			assert.False(t, r.getBoxOptions().DirectChinaIPs)
		})
	}
}
