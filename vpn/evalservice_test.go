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

func evalService(tag, token string) O.Service {
	return O.Service{Type: lbC.TypeOutboundEval, Tag: tag, Options: &lbO.OutboundEvalServiceOptions{Token: token}}
}

func evalOptions(t *testing.T, services []O.Service, tag string) *lbO.OutboundEvalServiceOptions {
	t.Helper()
	for _, s := range services {
		if s.Tag == tag {
			options, ok := s.Options.(*lbO.OutboundEvalServiceOptions)
			require.True(t, ok)
			return options
		}
	}
	t.Fatalf("no service %q", tag)
	return nil
}

func TestWithEvalCountry(t *testing.T) {
	fromServer := &lbO.OutboundEvalServiceOptions{Token: "token-b", CountryCode: "IR"}
	other := O.Service{Type: C.TypeResolved, Tag: "resolved", Options: &O.ResolvedServiceOptions{}}
	services := []O.Service{evalService("a", "token-a"), {Type: lbC.TypeOutboundEval, Tag: "b", Options: fromServer}, other}

	got := withEvalCountry(services, "ru")

	for _, tag := range []string{"a", "b"} {
		assert.Equal(t, "ru", evalOptions(t, got, tag).CountryCode, tag)
	}
	assert.Equal(t, other, got[2])
	assert.Empty(t, evalOptions(t, services, "a").CountryCode, "the config's own options are left alone")
	assert.Equal(t, "IR", fromServer.CountryCode)
}

func TestWithEvalCountryDropsEvalWithoutACountryCode(t *testing.T) {
	other := O.Service{Type: C.TypeResolved, Tag: "resolved", Options: &O.ResolvedServiceOptions{}}
	services := []O.Service{evalService("a", "token-a"), other}

	for _, country := range []string{"", "R", "RUS", "--", "R1", "GB-ENG"} {
		assert.Equal(t, []O.Service{other}, withEvalCountry(services, country), "%q", country)
	}
	assert.Len(t, services, 2, "the config's own services are left alone")
}

func TestBuildOptions_SetsEvalCountry(t *testing.T) {
	options, _ := testBoxOptions(t)
	options.Services = append(options.Services, evalService("eval", "token-a"))

	opts, _, err := buildOptions(BoxOptions{BasePath: t.TempDir(), Options: options, CountryCode: "RU"})
	require.NoError(t, err)

	assert.Equal(t, "RU", evalOptions(t, opts.Services, "eval").CountryCode)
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
