package vpn

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/radiance/internal"
)

func evalService(tag, token string) O.Service {
	return O.Service{Type: lbC.TypeOutboundEval, Tag: tag, Options: &lbO.OutboundEvalServiceOptions{Token: token}}
}

func TestBuildOptionsExcludesEval(t *testing.T) {
	dir := t.TempDir()
	options, _ := testBoxOptions(t)
	options.Services = append(options.Services, evalService("overlay-eval", "canary-credential"))
	opts, _, err := buildOptions(BoxOptions{BasePath: dir, Options: options})
	require.NoError(t, err)
	require.Empty(t, opts.Services)
	data, err := os.ReadFile(filepath.Join(dir, internal.DebugBoxOptionsFileName))
	require.NoError(t, err)
	require.NotContains(t, string(data), "canary-credential")
	require.NotEmpty(t, options.Services)
}

func connectEvalTunnel(t *testing.T, client *VPNClient, dir, country string) adapter.ServiceManager {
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

func TestTunnelEvalLifecycle(t *testing.T) {
	t.Setenv("RADIANCE_ENV", "prod")
	if runtime.GOOS == "windows" {
		t.Skip("private evaluation state requires Unix file modes")
	}
	dir := t.TempDir()
	client := NewVPNClient(dir, nil, nil)
	t.Cleanup(func() { require.NoError(t, client.Disconnect()) })
	country := "RU"
	current := func() string { return country }
	client.SetEvaluationCountry(current)
	o := evalGrant(t, time.Now().Add(time.Hour))
	client.SetEvaluation(o)
	country = " nl "
	manager := connectEvalTunnel(t, client, dir, "RU")
	get := func() adapter.Service { s, _ := manager.Get(internal.EvalServiceTag); return s }
	first := get()
	require.NotNil(t, first)
	opts, _ := evaluationOptions(o)
	require.Equal(t, int64(256<<10), opts.MaxResponseBytes)
	require.Equal(t, int64(8<<20), opts.MaxAssignmentBytes)
	path := filepath.Join(dir, internal.EvalStateFileName)
	require.Eventually(t, func() bool {
		data, _ := os.ReadFile(path)
		return strings.Contains(string(data), "request_key") && !strings.Contains(string(data), o.Token)
	}, 4*time.Second, 10*time.Millisecond)

	client.SetEvaluation(o)
	require.Same(t, first, get())
	o.MaxResponseBytes = 128 << 10
	client.SetEvaluation(o)
	require.NotSame(t, first, get())
	first = get()
	other := evalGrant(t, time.Now().Add(30*time.Minute))
	client.SetEvaluation(other)
	require.NotSame(t, first, get())
	require.Len(t, manager.Services(), 1)
	country = "  "
	require.False(t, client.SetEvaluationCountry(current))
	require.Nil(t, get())
	country = "RU"
	require.True(t, client.SetEvaluationCountry(current))
	require.Nil(t, get())
	country = " nl "
	require.False(t, client.SetEvaluationCountry(current))
	require.NotNil(t, get())

	require.NoError(t, client.Disconnect())
	country = "RU"
	require.True(t, client.SetEvaluationCountry(current))
	country = "NL"
	manager = connectEvalTunnel(t, client, dir, "RU")
	require.NotNil(t, get())
	client.SetEvaluation(nil)
	require.Nil(t, get())
	client.SetEvaluation(other)
	require.NotNil(t, get())
	bad := *other
	bad.AcquireURL = "https://other.invalid/"
	client.SetEvaluation(&bad)
	require.Nil(t, get())
	client.SetEvaluation(evalGrant(t, time.Now().Add(-time.Minute)))
	require.Nil(t, get())
	client.SetEvaluation(evalGrant(t, time.Now().Add(2*time.Second)))
	require.NotNil(t, get())
	require.Eventually(t, func() bool { return get() == nil }, 4*time.Second, 10*time.Millisecond)
	require.Equal(t, Connected, client.Status())
	require.FileExists(t, path)
}
