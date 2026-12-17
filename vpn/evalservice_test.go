//go:build !ios

package vpn

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/ntp"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/service/outboundeval"
	"github.com/getlantern/radiance/internal"
)

func connectEvalTunnel(t *testing.T, client *VPNClient, dir, country, directTag string) adapter.ServiceManager {
	t.Helper()
	options := O.Options{
		Log: &O.LogOptions{Disabled: true},
		Outbounds: []O.Outbound{
			{Type: C.TypeDirect, Tag: directTag, Options: &O.DirectOutboundOptions{}},
			{Type: lbC.TypeMutableSelector, Tag: ManualSelectTag, Options: &lbO.MutableSelectorOutboundOptions{
				Outbounds: []string{directTag},
			}},
			{Type: lbC.TypeMutableAutoSelect, Tag: AutoSelectTag, Options: &lbO.MutableAutoSelectOutboundOptions{
				Outbounds: []string{directTag},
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
		Experimental: &O.ExperimentalOptions{
			CacheFile: &O.CacheFileOptions{Enabled: true, Path: filepath.Join(t.TempDir(), "cache.db")},
		},
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	require.NoError(t, client.start(t.Context(), BoxOptions{BasePath: dir, CountryCode: country}, options, ManualSelectTag, false))
	return service.FromContext[adapter.ServiceManager](client.tunnel.ctx)
}

func evalGrant(t *testing.T, expires time.Time) *lbO.OutboundEvalServiceOptions {
	t.Helper()
	const base = "https://api.iantem.io/v1/overlays/runner/"
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"exp": expires.Unix(), "country": "NL",
	}).SignedString([]byte("test"))
	require.NoError(t, err)
	return &lbO.OutboundEvalServiceOptions{
		AcquireURL: base + "assignments:request", AttestURL: base + "exit-attestations", SubmitURL: base + "reports:submit",
		Token: token, ControlOutboundTag: "direct", MaxResponseBytes: 1 << 20, MaxAssignmentBytes: 32 << 20,
	}
}

type recordedEvaluation struct {
	grant *outboundeval.Grant
}

func (r *recordedEvaluation) Update(g *outboundeval.Grant) error {
	r.grant = g
	return nil
}

func TestEvaluationGrantUpdates(t *testing.T) {
	t.Setenv("RADIANCE_ENV", "prod")
	synctest.Test(t, func(t *testing.T) {
		rec := &recordedEvaluation{}
		client := &VPNClient{tunnel: &tunnel{eval: rec}}
		country := " nl "
		current := func() string { return country }
		client.SetEvaluationCountry(current)
		expires := time.Now().Add(time.Hour)
		o := evalGrant(t, expires)
		client.SetEvaluation(o)
		require.NotNil(t, rec.grant)
		require.Equal(t, o.Token, rec.grant.Token)
		require.Equal(t, "NL", rec.grant.CountryCode)
		require.True(t, expires.Equal(rec.grant.ExpiresAt))
		require.Equal(t, int64(256<<10), rec.grant.MaxResponseBytes)
		require.Equal(t, int64(8<<20), rec.grant.MaxAssignmentBytes)

		o.MaxResponseBytes = 128 << 10
		client.SetEvaluation(o)
		require.Equal(t, o.MaxResponseBytes, rec.grant.MaxResponseBytes)
		country = "  "
		require.False(t, client.SetEvaluationCountry(current))
		require.Nil(t, rec.grant)
		country = "RU"
		require.True(t, client.SetEvaluationCountry(current))
		require.Nil(t, rec.grant)
		country = "NL"
		require.False(t, client.SetEvaluationCountry(current))
		require.NotNil(t, rec.grant)

		client.SetEvaluation(nil)
		require.Nil(t, rec.grant)
		client.SetEvaluationCountry(current)
		require.Nil(t, rec.grant)
		for _, mutate := range []func(*lbO.OutboundEvalServiceOptions){
			func(b *lbO.OutboundEvalServiceOptions) { b.AcquireURL = "https://other.invalid/" },
			func(b *lbO.OutboundEvalServiceOptions) { b.AttestURL = "https://other.invalid/" },
			func(b *lbO.OutboundEvalServiceOptions) { b.SubmitURL = "https://other.invalid/" },
			func(b *lbO.OutboundEvalServiceOptions) { b.ControlOutboundTag = "proxy" },
			func(b *lbO.OutboundEvalServiceOptions) { b.MaxResponseBytes = 0 },
			func(b *lbO.OutboundEvalServiceOptions) { b.MaxAssignmentBytes = -1 },
			func(b *lbO.OutboundEvalServiceOptions) { b.Token = "invalid" },
		} {
			client.SetEvaluation(o)
			require.NotNil(t, rec.grant)
			bad := *o
			mutate(&bad)
			client.SetEvaluation(&bad)
			require.Nil(t, rec.grant)
		}

		client.SetEvaluation(o)
		time.Sleep(time.Hour)
		client.SetEvaluationCountry(current)
		require.Nil(t, rec.grant)
		country = "RU"
		require.False(t, client.SetEvaluationCountry(current))
	})
}

func TestEvaluationAfterFailedPlatformRestart(t *testing.T) {
	t.Setenv("RADIANCE_ENV", "prod")
	dir := t.TempDir()
	client := NewVPNClient(dir, nil, nil)
	manager := connectEvalTunnel(t, client, dir, "NL", "direct")
	old := client.tunnel
	t.Cleanup(func() { require.NoError(t, old.close()) })
	client.SetEvaluation(evalGrant(t, time.Now().Add(time.Hour)))
	require.NotNil(t, old.eval)
	client.platformIfce = &stubPlatform{restartErr: os.ErrInvalid}
	require.ErrorIs(t, client.Restart(BoxOptions{}), os.ErrInvalid)
	require.ErrorContains(t, client.Connect(t.Context(), BoxOptions{BasePath: dir}), "no outbounds")
	_, exists := manager.Get(internal.EvalServiceTag)
	require.False(t, exists)
	require.ErrorIs(t, old.eval.Update(nil), os.ErrClosed)
	require.NotNil(t, client.evaluation.grant)
}

func TestEvaluationRetriesInitialization(t *testing.T) {
	t.Setenv("RADIANCE_ENV", "prod")
	dir := t.TempDir()
	client := NewVPNClient(dir, nil, nil)
	t.Cleanup(func() { require.NoError(t, client.Disconnect()) })
	client.SetEvaluation(evalGrant(t, time.Now().Add(time.Hour)))
	manager := connectEvalTunnel(t, client, dir, "NL", "other")
	tun := client.tunnel
	require.Nil(t, tun.eval)
	router := service.FromContext[adapter.Router](tun.ctx)
	require.NoError(t, tun.outboundMgr.Create(tun.ctx, router, tun.logFactory.NewLogger("direct"), "direct", C.TypeDirect, &O.DirectOutboundOptions{}))
	require.False(t, client.SetEvaluationCountry(func() string { return "NL" }))
	svc, exists := manager.Get(internal.EvalServiceTag)
	require.True(t, exists)
	require.Same(t, svc, client.tunnel.eval)
}

type evalSystemTime struct{}

func (evalSystemTime) TimeFunc() func() time.Time { return time.Now }

func TestTunnelEvalLifecycle(t *testing.T) {
	t.Setenv("RADIANCE_ENV", "prod")
	if runtime.GOOS == "windows" {
		t.Skip("private evaluation state requires Unix file modes")
	}
	dir := t.TempDir()
	client := NewVPNClient(dir, nil, nil)
	t.Cleanup(func() { require.NoError(t, client.Disconnect()) })
	country := "RU"
	current := func() string {
		// Install the clock before evaluation starts so grant replacement never waits for network NTP.
		if tun := client.tunnel; tun != nil && tun.eval == nil {
			service.MustRegister[ntp.TimeService](tun.ctx, evalSystemTime{})
		}
		return country
	}
	client.SetEvaluationCountry(current)
	country = " nl "
	manager := connectEvalTunnel(t, client, dir, "RU", "direct")
	get := func() adapter.Service { s, _ := manager.Get(internal.EvalServiceTag); return s }
	first := get()
	require.NotNil(t, first)
	path := filepath.Join(dir, internal.EvalStateFileName)
	waitForProgress := func(count int) {
		t.Helper()
		require.Eventually(t, func() bool {
			data, _ := os.ReadFile(path)
			return strings.Count(string(data), "request_key") == count
		}, 4*time.Second, 10*time.Millisecond)
	}
	require.NoFileExists(t, path)
	o := evalGrant(t, time.Now().Add(time.Hour))
	client.SetEvaluation(o)
	waitForProgress(1)
	client.SetEvaluation(o)
	require.Same(t, first, get())
	o.MaxResponseBytes = 128 << 10
	client.SetEvaluation(o)
	require.Same(t, first, get())
	other := evalGrant(t, time.Now().Add(30*time.Minute))
	client.SetEvaluation(other)
	waitForProgress(2)
	require.Same(t, first, get())
	require.Len(t, manager.Services(), 1)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), o.Token)
	require.NotContains(t, string(data), other.Token)
	country = "RU"
	require.True(t, client.SetEvaluationCountry(current))
	client.SetEvaluation(evalGrant(t, time.Now().Add(15*time.Minute)))
	require.Same(t, first, get())

	require.NoError(t, client.Disconnect())
	require.ErrorIs(t, first.(evaluationUpdater).Update(nil), os.ErrClosed)
	require.True(t, client.SetEvaluationCountry(current))
	waitForProgress(2)
	country = "NL"
	manager = connectEvalTunnel(t, client, dir, "RU", "direct")
	second := get()
	require.NotNil(t, second)
	require.NotSame(t, first, second)
	waitForProgress(3)
	client.SetEvaluation(nil)
	require.Same(t, second, get())
	client.SetEvaluation(evalGrant(t, time.Now().Add(-time.Minute)))
	require.Same(t, second, get())
	client.SetEvaluation(evalGrant(t, time.Now().Add(10*time.Minute)))
	waitForProgress(4)
	require.Same(t, second, get())
	require.Equal(t, Connected, client.Status())
}
