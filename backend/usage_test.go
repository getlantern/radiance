package backend

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/servers"
	"github.com/getlantern/radiance/vpn"
)

func TestServerOrigin(t *testing.T) {
	t.Setenv("RADIANCE_COUNTRY", "US")
	dataDir := t.TempDir()
	writeCachedConfig(t, dataDir, cachedConfig())
	r := newCachedConfigBackend(t, dataDir)
	r.applyCurrentConfig()
	require.NoError(t, r.AddServers(servers.ServerList{Servers: []*servers.Server{{
		Tag: "user-out", Type: "shadowsocks", Options: option.Outbound{
			Tag: "user-out", Type: "shadowsocks", Options: &option.ShadowsocksOutboundOptions{},
		},
	}}}))

	lantern, known := r.srvManager.ServerOrigin("user-out")
	assert.False(t, lantern)
	assert.True(t, known)
	lantern, known = r.srvManager.ServerOrigin("cached-out")
	assert.True(t, lantern)
	assert.True(t, known)
	lantern, known = r.srvManager.ServerOrigin("unknown")
	assert.False(t, lantern)
	assert.False(t, known)
}

func TestUsageStatsWithoutStore(t *testing.T) {
	r := &LocalBackend{}
	u, err := r.UsageStats()
	require.NoError(t, err)
	assert.Zero(t, u)
	assert.NoError(t, r.ResetUsageStats())

	path := filepath.Join(t.TempDir(), "usage-stats.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"lifetime":{"direct":{"up":1,"down":2}}}`), 0o600))
	r.UseUsageStatsForTest(vpn.NewUsageStats(path))
	u, err = r.UsageStats()
	require.NoError(t, err)
	assert.Equal(t, int64(2), u.Lifetime.Direct.Down)
	require.NoError(t, r.ResetUsageStats())
	u, err = r.UsageStats()
	require.NoError(t, err)
	assert.Zero(t, u.Lifetime)
}
