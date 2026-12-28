//go:build !novpn

package vpn

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/srs"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/experimental/cachefile"
	"github.com/sagernet/sing-box/log"
	O "github.com/sagernet/sing-box/option"
	R "github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func chinaRoute() *O.RouteOptions {
	return &O.RouteOptions{
		RuleSet: []O.RuleSet{{
			Type:   C.RuleSetTypeRemote,
			Tag:    []string{"geosite-cn"},
			Format: C.RuleSetFormatBinary,
			RemoteOptions: O.RemoteRuleSet{
				URL:            "https://example.org/domains.srs",
				DownloadDetour: "direct",
			},
		}, {
			Type:   C.RuleSetTypeRemote,
			Tag:    []string{"geoip-cn-fallback"},
			Format: C.RuleSetFormatBinary,
			RemoteOptions: O.RemoteRuleSet{
				URL:            "https://example.org/ips.srs",
				DownloadDetour: "proxyless",
			},
		}},
		Rules: []O.Rule{{
			Type: C.RuleTypeDefault,
			DefaultOptions: O.DefaultRule{
				RawDefaultRule: O.RawDefaultRule{RuleSet: []string{"geosite-cn"}},
				RuleAction:     O.RuleAction{Action: C.RuleActionTypeRoute, RouteOptions: O.RouteActionOptions{Outbound: "direct"}},
			},
		}},
	}
}

func TestChinaIPFallback(t *testing.T) {
	cloud, _ := testBoxOptions(t)
	cloud.Route = chinaRoute()
	cloud.Route.Rules = append([]O.Rule{{
		Type: C.RuleTypeDefault,
		DefaultOptions: O.DefaultRule{
			RawDefaultRule: O.RawDefaultRule{IPCIDR: []string{"101.91.37.37/32"}},
			RuleAction:     O.RuleAction{Action: C.RuleActionTypeRoute, RouteOptions: O.RouteActionOptions{Outbound: AutoSelectTag}},
		},
	}}, cloud.Route.Rules...)
	dir := t.TempDir()
	cloud, err := jsonRoundTrip(dir, cloud)
	require.NoError(t, err)
	b := BoxOptions{BasePath: dir, Options: cloud, DirectChinaIPs: true}
	opts, _, err := buildOptions(b)
	require.NoError(t, err)
	require.Len(t, cloud.Route.RuleSet, 2)
	require.Empty(t, cloud.Route.RuleSet[1].RemoteOptions.InitialPath)
	require.Contains(t, cloud.Route.RuleSet[0].Tag, "geosite-cn")
	rules := opts.Route.Rules
	i := slices.IndexFunc(rules, func(r O.Rule) bool { return r.DefaultOptions.ClashMode == AutoSelectTag })
	require.Greater(t, i, 1)
	fallback := rules[i-1]
	require.Equal(t, "direct", fallback.LogicalOptions.RouteOptions.Outbound)
	assert.True(t, slices.ContainsFunc(rules[:i-1], func(r O.Rule) bool { return slices.Contains(r.DefaultOptions.RuleSet, "geosite-cn") }))
	assert.True(t, slices.ContainsFunc(rules[:i-1], func(r O.Rule) bool {
		return slices.Contains(r.DefaultOptions.IPCIDR, "101.91.37.37/32") && r.DefaultOptions.RouteOptions.Outbound == AutoSelectTag
	}), "Cloud proxy exceptions must precede GeoIP")
	for _, action := range []string{C.RuleActionTypeSniff, C.RuleActionTypeHijackDNS} {
		assert.True(t, slices.ContainsFunc(rules[:i-1], func(r O.Rule) bool { return r.DefaultOptions.Action == action }), action)
	}
	rs := opts.Route.RuleSet[len(opts.Route.RuleSet)-1]
	require.Contains(t, rs.Tag, "geoip-cn-fallback")
	assert.Equal(t, "https://example.org/ips.srs", rs.RemoteOptions.URL)

	fixture := O.PlainRuleSet{Rules: []O.HeadlessRule{{
		Type: C.RuleTypeDefault, DefaultOptions: O.DefaultHeadlessRule{IPCIDR: []string{"101.91.37.36/31", "175.6.84.111/32", "240e::/16"}},
	}}}
	var data bytes.Buffer
	require.NoError(t, srs.Write(&data, fixture, C.RuleSetVersionCurrent))
	download := &ruleSetDownload{data: data.Bytes()}
	ctx := service.ContextWithDefaultRegistry(t.Context())
	service.MustRegister[adapter.HTTPClientManager](ctx, download)
	service.MustRegister[adapter.DNSRouter](ctx, stubDNSRouter{})
	logger := log.NewNOPFactory().Logger()
	cache := cachefile.New(ctx, logger, *opts.Experimental.CacheFile)
	require.NoError(t, cache.Start(adapter.StartStateInitialize))
	t.Cleanup(func() { assert.NoError(t, cache.Close()) })
	service.MustRegister[adapter.CacheFile](ctx, cache)
	modes, err := newClashModeManager(ctx, logger, AutoSelectTag)
	require.NoError(t, err)
	set, err := R.NewRuleSet(ctx, logger, "geoip-cn-fallback", rs)
	require.NoError(t, err)
	require.NoError(t, set.StartContext(ctx, new(adapter.HTTPStartContext)))
	t.Cleanup(func() { assert.NoError(t, set.Close()) })
	assert.Equal(t, "proxyless", download.detour)
	require.Zero(t, download.requests.Load(), "no network during tunnel startup")
	service.MustRegister[adapter.Router](ctx, &mockRouter{ruleSet: set})
	rule, err := R.NewRule(ctx, logger, fallback, true)
	require.NoError(t, err)
	require.NoError(t, rule.Start())
	t.Cleanup(func() { assert.NoError(t, rule.Close()) })
	matches := func(inbound, network, dest, domain string) bool {
		return rule.Match(&adapter.InboundContext{Inbound: inbound, Network: network, Destination: M.ParseSocksaddr(dest), Domain: domain})
	}
	assert.False(t, matches(inboundTag, "tcp", "101.91.37.36:8080", ""), "no match until the list is available")
	updater := R.NewRuleSetUpdater(ctx, []adapter.RuleSet{set})
	updater.Start()
	t.Cleanup(func() { assert.NoError(t, updater.Close()) })
	require.Eventually(t, func() bool { return matches(inboundTag, "tcp", "101.91.37.36:8080", "") }, 2*time.Second, 10*time.Millisecond)
	assert.True(t, matches(inboundTag, "tcp", "101.91.37.37:443", ""), "the earlier Cloud proxy exception overlaps the GeoIP list")
	assert.True(t, matches(inboundTag, "udp", "175.6.84.111:10851", ""))
	assert.False(t, matches(inboundTag, "tcp", "101.91.37.36:443", "google.cn"))
	assert.False(t, matches(inboundTag, "tcp", "101.91.37.36:443", "example.com"))
	assert.False(t, matches(inboundTag, "tcp", "google.com.cn:443", ""))
	assert.False(t, matches(inboundTag, "tcp", "203.0.113.1:443", ""))
	assert.False(t, matches(inboundTag, "tcp", "[240e::1]:443", ""))
	assert.False(t, matches(inboundTag, "icmp", "101.91.37.36", ""))
	assert.False(t, matches("other", "tcp", "101.91.37.36:8080", ""))
	require.Eventually(t, func() bool { return cache.LoadRuleSet("geoip-cn-fallback") != nil }, 2*time.Second, 10*time.Millisecond)
	restored, err := R.NewRuleSet(ctx, logger, "geoip-cn-fallback", rs)
	require.NoError(t, err)
	require.NoError(t, restored.StartContext(ctx, new(adapter.HTTPStartContext)))
	t.Cleanup(func() { assert.NoError(t, restored.Close()) })
	assert.True(t, restored.Match(&adapter.InboundContext{Destination: M.ParseSocksaddr("101.91.37.36:8080")}), "reconnect should use the cached list immediately")
	assert.EqualValues(t, 1, download.requests.Load())

	_, err = modes.SetMode(ManualSelectTag)
	require.NoError(t, err)
	assert.False(t, matches(inboundTag, "tcp", "101.91.37.36:8080", ""))
}

type ruleSetDownload struct {
	adapter.HTTPClientManager
	detour   string
	data     []byte
	requests atomic.Int32
}

func (d *ruleSetDownload) ResolveTransport(_ context.Context, _ logger.ContextLogger, opts O.HTTPClientOptions) (adapter.HTTPTransport, error) {
	d.detour = opts.Detour
	return d, nil
}

func (d *ruleSetDownload) DefaultTransport() adapter.HTTPTransport { return d }
func (d *ruleSetDownload) CloseIdleConnections()                   {}
func (d *ruleSetDownload) Reset()                                  {}
func (d *ruleSetDownload) RoundTrip(*http.Request) (*http.Response, error) {
	d.requests.Add(1)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(d.data))}, nil
}

func TestChinaIPFallbackDisabled(t *testing.T) {
	cloud, _ := testBoxOptions(t)
	cloud.Route = chinaRoute()
	opts, _, err := buildOptions(BoxOptions{BasePath: t.TempDir(), Options: cloud})
	require.NoError(t, err)
	assert.Contains(t, opts.Route.RuleSet, cloud.Route.RuleSet[0])
	for _, rs := range opts.Route.RuleSet {
		assert.NotContains(t, rs.Tag, "geoip-cn-fallback")
	}
	assert.Contains(t, cloud.Route.RuleSet[1].Tag, "geoip-cn-fallback")
}

func TestChinaIPFallbackRequiresCloudList(t *testing.T) {
	for name, change := range map[string]func(*O.RouteOptions){
		"old Cloud":   func(r *O.RouteOptions) { r.RuleSet = r.RuleSet[:1] },
		"duplicate":   func(r *O.RouteOptions) { r.RuleSet = append(r.RuleSet, r.RuleSet[1]) },
		"missing URL": func(r *O.RouteOptions) { r.RuleSet[1].RemoteOptions.URL = "" },
		"local":       func(r *O.RouteOptions) { r.RuleSet[1].Type = C.RuleSetTypeLocal },
		"source":      func(r *O.RouteOptions) { r.RuleSet[1].Format = C.RuleSetFormatSource },
		"alias":       func(r *O.RouteOptions) { r.RuleSet[1].Tag = append(r.RuleSet[1].Tag, "other") },
	} {
		t.Run(name, func(t *testing.T) {
			route := chinaRoute()
			change(route)
			configureChinaIPFallback(route, t.TempDir(), true)
			assert.Len(t, route.Rules, 1)
			assert.Equal(t, chinaRoute().RuleSet[:1], route.RuleSet)
		})
	}
}

func TestChinaIPFallbackWithoutSeedPath(t *testing.T) {
	for _, dir := range []string{"", filepath.Join(t.TempDir(), "missing")} {
		route := chinaRoute()
		configureChinaIPFallback(route, dir, true)
		assert.Len(t, route.RuleSet, 1)
		assert.Len(t, route.Rules, 1)
	}
}

func TestChinaIPFallbackReusesSeed(t *testing.T) {
	dir := t.TempDir()
	build := func() string {
		t.Helper()
		route := chinaRoute()
		configureChinaIPFallback(route, dir, true)
		require.Len(t, route.RuleSet, 2)
		return route.RuleSet[1].RemoteOptions.InitialPath
	}
	path := build()
	before, err := os.Stat(path)
	require.NoError(t, err)
	after, err := os.Stat(build())
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after))
	require.NoError(t, os.WriteFile(path, make([]byte, before.Size()), 0o600))
	data, err := os.ReadFile(build())
	require.NoError(t, err)
	seed, err := srs.Read(bytes.NewReader(data), true)
	require.NoError(t, err)
	assert.Empty(t, seed.Options.Rules)
}
