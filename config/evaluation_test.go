package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/internal"
	"github.com/stretchr/testify/require"
)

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
	cached, err := ch.GetConfig()
	require.NoError(t, err)
	require.Empty(t, cached.Options.Services)
	require.Empty(t, cached.Options.RawMessage)
	f := &MockFetcher{response: []byte(wire)}
	ch.ftr = f
	require.NoError(t, ch.fetchConfig())
	f.response = []byte(`{"options":{"services":[{"type":"outbound-eval","token":"` + canary + `","poll_interval":"bad"}],"outbounds":[{"type":"direct","tag":"usable"}]}}`)
	require.NoError(t, ch.fetchConfig())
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
