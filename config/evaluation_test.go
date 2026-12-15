package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/getlantern/radiance/internal/evalconfig"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/internal"
	"github.com/stretchr/testify/require"
)

func TestGrantValidatorRequiresSuccessfulHandoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("private evaluation state requires Unix file modes")
	}
	settings.Reset()
	t.Cleanup(settings.Reset)
	dir := filepath.Join(t.TempDir(), ".lantern")
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, settings.InitSettings(dir))
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 123, settings.DeviceIDKey: "device", settings.TokenKey: "secret"}))
	const origin = "https://api.iantem.io"
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now().Unix()
	token, err := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"sub": "overlay-client:" + strings.Repeat("a", 64), "iss": origin, "jti": uuid.NewString(),
		"aud": "overlay-runner", "iat": now, "exp": now + 3600, "country": "NL", "runner_type": "client",
	}).SignedString(key)
	require.NoError(t, err)
	body := fmt.Sprintf(`{"options":{"services":[{"type":"outbound-eval","tag":"overlay-eval",
		"token":%q,"control_outbound_tag":"direct","max_response_bytes":262144,"max_assignment_bytes":8388608,
		"acquire_url":"%[2]sassignments:request","attest_url":"%[2]sexit-attestations","submit_url":"%[2]sreports:submit"}]}}`, token, origin+"/v1/overlays/runner/")
	validators := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		validators <- r.Header.Get("If-None-Match")
		w.Header().Set("ETag", `"grant"`)
		switch len(validators) {
		case 1:
			// A logout while the response is in transit invalidates this handoff.
			_ = settings.Set(settings.TokenKey, "")
		case 3:
			w.Header().Set("X-Lantern-Eval-Retain", "1")
			fallthrough
		case 4:
			_, _ = w.Write([]byte(`{"options":{}}`))
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	ch := NewConfigHandler(t.Context(), Options{DataPath: dir})
	defer ch.Stop()
	f := newFetcher("en", nil, server.Client()).(*fetcher)
	f.baseURL = server.URL
	f.hasGlobalIPv6 = func() bool { return false }
	ch.ftr = f
	require.NoError(t, ch.fetchConfig())
	require.NoError(t, settings.Set(settings.TokenKey, "secret"))
	for _, want := range []bool{true, true, false} {
		require.NoError(t, ch.fetchConfig())
		o, _, _ := evalconfig.Load(dir)
		require.Equal(t, want, o.Token == token)
	}
	for _, want := range []string{"", "", `"grant"`, ""} {
		require.Equal(t, want, <-validators)
	}
}

func TestEvaluationConfigPrivacy(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	dir := t.TempDir()
	require.NoError(t, settings.InitSettings(dir))
	const canary = "PRIVATE-EVAL-CANARY-91"
	const wire = `{"country":"NL","options":{"services":[{"type":"outbound-eval","tag":"overlay-eval","token":"` + canary + `"}],"outbounds":[{"type":"direct","tag":"unrelated"}]}}`
	cfg, eval, err := decodeConfig([]byte(wire))
	require.NoError(t, err)
	require.NotNil(t, eval)
	require.Equal(t, canary, eval.Token)
	require.Empty(t, cfg.Options.Services)
	require.Empty(t, cfg.Options.RawMessage)
	require.Equal(t, "unrelated", cfg.Options.Outbounds[0].Tag)
	for _, name := range []string{internal.ConfigFileName, internal.ConfigInvalidFileName, internal.DebugBoxOptionsFileName, "config_raw.json"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(wire), 0600))
	}
	ch := NewConfigHandler(t.Context(), Options{DataPath: dir})
	defer ch.Stop()
	debug := filepath.Join(dir, internal.DebugBoxOptionsFileName)
	require.NoFileExists(t, debug)
	flat := `{"services":[{"type":"outbound-eval","token":"` + canary + `"}]}`
	for _, dump := range []string{flat, flat[:len(flat)-2]} {
		require.NoError(t, os.WriteFile(debug, []byte(dump), 0600))
		NewConfigHandler(t.Context(), Options{DataPath: dir}).Stop()
		require.NoFileExists(t, debug)
	}
	require.NoError(t, os.WriteFile(debug, []byte(`{"outbounds":[{"tag":"outbound-eval"}]}`), 0600))
	reopened := NewConfigHandler(t.Context(), Options{DataPath: dir})
	reopened.Stop()
	require.FileExists(t, debug)
	cached, err := ch.GetConfig()
	require.NoError(t, err)
	require.Empty(t, cached.Options.Services)
	require.Empty(t, cached.Options.RawMessage)
	f := &MockFetcher{response: []byte(wire)}
	ch.ftr = f
	require.NoError(t, ch.fetchConfig())
	f.response = []byte(`{"options":{"services":[{"type":"outbound-eval","token":"` + canary + `","poll_interval":"bad"}],"outbounds":[{"type":"direct","tag":"usable"}]}}`)
	require.NoError(t, ch.fetchConfig())
	for _, raw := range []string{string(f.response), `{"ConfigResponse":` + string(f.response) + `}`} {
		path := filepath.Join(dir, internal.ConfigFileName)
		require.NoError(t, os.WriteFile(path, []byte(raw), 0600))
		recovered, err := load(path)
		require.NoError(t, err)
		require.NotNil(t, recovered)
		require.Len(t, recovered.Options.Outbounds, 1)
		require.Equal(t, "usable", recovered.Options.Outbounds[0].Tag)
	}
	current, err := ch.GetConfig()
	require.NoError(t, err)
	require.Equal(t, "usable", current.Options.Outbounds[0].Tag)
	f.response = []byte(`{"options":{"services":[{"type":"outbound-eval","token":"` + canary + `"`)
	err = ch.fetchConfig()
	require.Error(t, err)
	require.NotContains(t, err.Error(), canary)
	latest, err := ch.GetConfig()
	require.NoError(t, err)
	require.Same(t, current, latest)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		if !entry.IsDir() {
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			require.NoError(t, err)
			require.NotContains(t, string(data), canary, entry.Name())
		}
	}
}
