//go:build novpn

package vpn

import (
	"sync"
	"testing"
	"time"

	O "github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/internal/testutil"
	rlog "github.com/getlantern/radiance/log"
)

func TestConnectAfterDisconnectTimeout(t *testing.T) {
	defer testutil.LockBypassPort()()
	t.Setenv("RADIANCE_SOCKS_ADDRESS", "127.0.0.1:0")
	dir := t.TempDir()
	opts := BoxOptions{
		BasePath: dir, InitialServer: "test",
		Options: O.Options{Outbounds: []O.Outbound{{
			Type: "block", Tag: "test", Options: &O.StubOptions{},
		}}},
	}
	c := NewVPNClient(dir, rlog.NoOpLogger(), nil)
	defer c.Disconnect()
	require.NoError(t, c.Connect(t.Context(), opts))
	tun := c.acquireOutbounds()
	require.NotNil(t, tun)
	release := sync.OnceFunc(tun.outboundOps.Done)
	defer release()
	tun.closeTimeout = 50 * time.Millisecond
	require.ErrorContains(t, c.Disconnect(), "timeout waiting for tunnel to close")
	require.FileExists(t, cacheFilePath(dir))
	require.ErrorContains(t, c.Connect(t.Context(), opts), "previous tunnel is still closing")

	restart, err := c.ClearTunnelCache(dir)
	require.NoError(t, err)
	require.False(t, restart)
	require.FileExists(t, cacheFilePath(dir))
	require.FileExists(t, cacheClearMarkerPath(dir))

	release()
	require.Eventually(t, func() bool { return !c.closing.Load() }, 5*time.Second, time.Millisecond)
	require.NoError(t, c.Connect(t.Context(), opts))
	require.NoFileExists(t, cacheClearMarkerPath(dir))
	require.Equal(t, Connected, c.Status())
}
