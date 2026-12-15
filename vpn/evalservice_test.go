package vpn

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
)

func TestBuildOptionsDropsEvalServices(t *testing.T) {
	options, _ := testBoxOptions(t)
	options.Services = append(options.Services, O.Service{
		Type: lbC.TypeOutboundEval, Tag: "eval", Options: &lbO.OutboundEvalServiceOptions{Token: "token", CountryCode: "RU"},
	})

	opts, _, err := buildOptions(BoxOptions{BasePath: t.TempDir(), Options: options})
	require.NoError(t, err)

	assert.Empty(t, opts.Services)
}

func initEvalTunnel(t *testing.T, dataPath string) {
	t.Helper()
	options := O.Options{
		Log: &O.LogOptions{Disabled: true},
		Outbounds: []O.Outbound{
			{Type: C.TypeDirect, Tag: "direct", Options: &O.DirectOutboundOptions{}},
			{Type: lbC.TypeMutableSelector, Tag: ManualSelectTag, Options: &lbO.MutableSelectorOutboundOptions{
				Outbounds: []string{"direct"},
			}},
			{Type: lbC.TypeMutableAutoSelect, Tag: AutoSelectTag, Options: &lbO.MutableAutoSelectOutboundOptions{
				Outbounds: []string{"direct"},
				URL:       "http://127.0.0.1:1",
			}},
		},
		Route: &O.RouteOptions{Rules: []O.Rule{{
			Type: C.RuleTypeDefault,
			DefaultOptions: O.DefaultRule{
				RawDefaultRule: O.RawDefaultRule{ClashMode: ManualSelectTag},
				RuleAction: O.RuleAction{
					Action:       C.RuleActionTypeRoute,
					RouteOptions: O.RouteActionOptions{Outbound: ManualSelectTag},
				},
			},
		}}},
		Services: []O.Service{{Type: lbC.TypeOutboundEval, Tag: "eval", Options: &lbO.OutboundEvalServiceOptions{
			AcquireURL:   "https://127.0.0.1/acquire",
			AttestURL:    "https://127.0.0.1/attest",
			SubmitURL:    "https://127.0.0.1/submit",
			Token:        "token",
			CountryCode:  "RU",
			PollInterval: badoption.Duration(time.Hour),
			NTPServer:    "127.0.0.1:1",
		}}},
		Experimental: &O.ExperimentalOptions{
			CacheFile: &O.CacheFileOptions{Enabled: true, Path: filepath.Join(t.TempDir(), "cache.db")},
		},
	}
	tun := &tunnel{dataPath: dataPath, initialMode: ManualSelectTag}
	t.Cleanup(func() { assert.NoError(t, tun.close()) })
	require.NoError(t, tun.init(t.Context(), options, nil))
	require.NoError(t, tun.boxInstance.Start())
}

func TestTunnelKeepsEvalStateInTheDataDirectory(t *testing.T) {
	dir := t.TempDir()
	initEvalTunnel(t, dir)

	assert.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, evalStateFileName))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
}

func TestTunnelWithoutADataPathStillRunsEval(t *testing.T) {
	initEvalTunnel(t, "")
}
