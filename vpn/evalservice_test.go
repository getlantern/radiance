package vpn

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/getlantern/radiance/common/atomicfile"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/events"
	"github.com/getlantern/radiance/internal"
	"github.com/getlantern/radiance/internal/evalconfig"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/service"

	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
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

func initEvalTunnel(t *testing.T, dataPath string) *tunnel {
	t.Helper()
	tun := newEvalTunnel(t, dataPath)
	require.NoError(t, tun.connect(t.Context()))
	return tun
}

func newEvalTunnel(t *testing.T, dataPath string) *tunnel {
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
	tun := &tunnel{dataPath: dataPath, initialMode: ManualSelectTag}
	t.Cleanup(func() {
		if tun.boxInstance != nil {
			assert.NoError(t, tun.close())
		}
	})
	require.NoError(t, tun.init(t.Context(), options, nil))
	return tun
}

func evalGrant(t *testing.T, expires time.Time) *lbO.OutboundEvalServiceOptions {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	const origin = "https://api.iantem.io"
	const base = origin + "/v1/overlays/runner/"
	token, err := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"sub": "overlay-client:" + strings.Repeat("a", 64), "jti": uuid.NewString(), "aud": []string{"overlay-runner"}, "iss": origin, "iat": expires.Add(-time.Hour).Unix(), "exp": expires.Unix(), "country": "NL", "runner_type": "client"}).SignedString(key)
	require.NoError(t, err)
	return &lbO.OutboundEvalServiceOptions{AcquireURL: base + "assignments:request", AttestURL: base + "exit-attestations", SubmitURL: base + "reports:submit", Token: token, ControlOutboundTag: "direct", MaxResponseBytes: 1 << 20, MaxAssignmentBytes: 32 << 20}
}

func TestEvaluationSharedHandoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("private evaluation state requires Unix file modes")
	}
	dir := filepath.Join(t.TempDir(), ".lantern")
	require.NoError(t, os.Mkdir(dir, 0700))
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(dir))
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 123, settings.DeviceIDKey: "phone", settings.TokenKey: "secret", settings.CountryCodeKey: "NL"}))
	legacy := filepath.Join(dir, evalconfig.StateFile)
	const history = `{"request_key":"unfinished"}`
	require.NoError(t, os.WriteFile(legacy, []byte(history), 0600))
	grant := evalGrant(t, time.Now().Add(time.Hour))
	require.True(t, evalconfig.Save(t.Context(), dir, evalconfig.Session(), grant))
	_, _, state := evalconfig.Load(dir)
	require.NoFileExists(t, legacy)
	data, err := os.ReadFile(state)
	require.NoError(t, err)
	require.JSONEq(t, history, string(data))
	require.NoError(t, os.WriteFile(state, []byte("{}"), 0600))

	tun := newEvalTunnel(t, dir)
	require.NoError(t, tun.boxInstance.Start())
	tun.startEvaluation(true)
	manager := service.FromContext[adapter.ServiceManager](tun.ctx)
	wait := func(active bool) {
		t.Helper()
		require.Eventually(t, func() bool {
			_, ok := manager.Get(evalconfig.Tag)
			return ok == active
		}, 5*time.Second, 10*time.Millisecond)
	}
	wait(true)
	// Recover from an unavailable settings reader without another event.
	settings.Reset()
	events.Emit(evalconfig.Changed{})
	wait(false)
	require.NoError(t, settings.InitSettings(dir))
	wait(true)
	path := filepath.Join(dir, "settings.json")
	snapshot, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, atomicfile.WriteFile(path, []byte("{"), 0600))
	wait(false)
	require.NoError(t, atomicfile.WriteFile(path, snapshot, 0600))
	wait(true)
	require.NoError(t, os.Remove(path))
	wait(false)
	require.NoError(t, atomicfile.WriteFile(path, snapshot, 0600))
	wait(true)
	path = filepath.Join(filepath.Dir(state), evalconfig.GrantFile)
	snapshot, err = os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	wait(false)
	require.NoError(t, atomicfile.WriteFile(path, snapshot, 0600))
	wait(true)
}

func TestLogoutInvalidatesGrantAcrossAnonymousLogin(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	dir := filepath.Join(t.TempDir(), ".lantern")
	require.NoError(t, settings.InitSettings(dir))
	login := settings.Settings{settings.UserIDKey: 123, settings.DeviceIDKey: "phone", settings.TokenKey: "secret"}
	require.NoError(t, settings.Patch(login))
	before := evalconfig.Session()
	grant := evalGrant(t, time.Now().Add(time.Hour))
	require.True(t, evalconfig.Save(t.Context(), dir, before, grant))
	// Leave the ciphertext in place as if cleanup were blocked on the writer.
	require.NoError(t, settings.ClearAccount(settings.UserIDKey, settings.TokenKey))
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 456, settings.TokenKey: "anon"}))
	require.NoError(t, settings.Patch(login))
	require.NoError(t, settings.Reload())
	o, _, _ := evalconfig.Load(dir)
	require.Empty(t, o.Token)
	require.False(t, evalconfig.Save(t.Context(), dir, before, grant))
	require.True(t, evalconfig.Save(t.Context(), dir, evalconfig.Session(), grant))
}

func TestTunnelEvalLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("private evaluation state requires Unix file modes")
	}
	dir := filepath.Join(t.TempDir(), ".lantern")
	require.NoError(t, os.Mkdir(dir, 0700))
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(dir))
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 123, settings.DeviceIDKey: "phone", settings.TokenKey: "secret", settings.CountryCodeKey: "nl"}))
	tun := initEvalTunnel(t, dir)
	manager := service.FromContext[adapter.ServiceManager](tun.ctx)
	get := func() adapter.Service { s, _ := manager.Get(evalconfig.Tag); return s }
	wait := func(check func() bool) { require.Eventually(t, check, 4*time.Second, 10*time.Millisecond) }
	save := func(o *lbO.OutboundEvalServiceOptions) { evalconfig.Save(t.Context(), dir, evalconfig.Session(), o) }
	require.Nil(t, get())
	o := evalGrant(t, time.Now().Add(time.Hour))
	save(o)
	wait(func() bool { return get() != nil })
	first := get()
	local, _, state := evalconfig.Load(dir)
	require.Equal(t, int64(256<<10), local.MaxResponseBytes)
	require.Equal(t, int64(8<<20), local.MaxAssignmentBytes)
	wait(func() bool { data, _ := os.ReadFile(state); return strings.Contains(string(data), "request_key") })
	data, err := os.ReadFile(state)
	require.NoError(t, err)
	require.NotContains(t, string(data), o.Token)
	saved, err := os.ReadFile(filepath.Join(filepath.Dir(state), evalconfig.GrantFile))
	require.NoError(t, err)
	require.NotContains(t, string(saved), o.Token)
	save(o)
	require.Never(t, func() bool { return get() != first }, 100*time.Millisecond, time.Millisecond)
	o.MaxResponseBytes = 128 << 10
	save(o)
	wait(func() bool { s := get(); return s != nil && s != first })
	first = get()
	other := evalGrant(t, time.Now().Add(time.Hour))
	save(other)
	wait(func() bool { s := get(); return s != nil && s != first })
	require.Len(t, manager.Services(), 1)
	refresh := make(chan struct{}, 1)
	sub := events.Subscribe(func(evalconfig.Refresh) {
		select {
		case refresh <- struct{}{}:
		default:
		}
	})
	defer sub.Unsubscribe()
	for _, cc := range []string{"", "RU", "NL"} {
		require.NoError(t, settings.Set(settings.CountryCodeKey, cc))
		events.Emit(evalconfig.Changed{})
		wait(func() bool { return (get() != nil) == (cc == "NL") })
		if cc == "RU" {
			wait(func() bool { return len(refresh) > 0 })
		}
	}
	save(nil)
	wait(func() bool { return get() == nil })
	save(other)
	wait(func() bool { return get() != nil })
	require.NoError(t, tun.close())
	tun = initEvalTunnel(t, dir)
	manager = service.FromContext[adapter.ServiceManager](tun.ctx)
	wait(func() bool { return get() != nil })
	bad := *other
	bad.AcquireURL = "https://other.invalid/"
	save(&bad)
	wait(func() bool { return get() == nil })
	save(evalGrant(t, time.Now().Add(2*time.Second)))
	wait(func() bool { return get() != nil })
	wait(func() bool { return get() == nil })
	save(other)
	wait(func() bool { return get() != nil })
	require.NoError(t, tun.close())
	snapshot, err := os.ReadFile(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(state, []byte("{"), 0600))
	_, _, path := evalconfig.Load(dir)
	require.Empty(t, path)
	save(nil)
	require.NoError(t, os.Remove(state))
	require.False(t, evalconfig.Save(t.Context(), dir, evalconfig.Session(), other))
	_, _, path = evalconfig.Load(dir)
	require.Empty(t, path)
	require.NoError(t, os.WriteFile(state, snapshot, 0600))
	save(other)
	tun = initEvalTunnel(t, dir)
	manager = service.FromContext[adapter.ServiceManager](tun.ctx)
	wait(func() bool { return get() != nil })
	require.NoError(t, settings.Set(settings.TokenKey, ""))
	events.Emit(evalconfig.Changed{})
	wait(func() bool { return get() == nil })
	require.FileExists(t, state)
	require.NotNil(t, tun.boxInstance)
}
