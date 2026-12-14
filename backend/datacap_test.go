package backend

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/account"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/datacap"
	"github.com/getlantern/radiance/events"
	"github.com/getlantern/radiance/vpn"
)

func TestDataCapFollowsVPNAndAccount(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	require.NoError(t, settings.Set(settings.UserIDKey, int64(1)))
	require.NoError(t, settings.Set(settings.UserLevelKey, "free"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var reads atomic.Int32
	end := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	read := func(context.Context) (*datacap.Info, error) {
		reads.Add(1)
		return &datacap.Info{Enabled: true, Usage: &datacap.Usage{
			BytesAllotted: "1000000000", BytesUsed: "0", AllotmentEndTime: end,
		}}, nil
	}
	meter := datacap.NewMeter()
	r := &LocalBackend{ctx: ctx, dataCap: datacap.New(meter, read)}
	r.startDataCapListeners()
	defer r.dataCap.Close()
	readsReach := func(n int32) {
		t.Helper()
		require.Eventually(t, func() bool { return reads.Load() == n }, 3*time.Second, time.Millisecond)
	}
	events.Emit(vpn.StatusUpdateEvent{Status: vpn.Connected})
	readsReach(1)
	meter.Add(500)
	info, err := r.DataCapInfo(ctx)
	require.NoError(t, err)
	require.Equal(t, "500", info.Usage.BytesUsed, "DataCapInfo includes local bytes")

	require.NoError(t, settings.Set(settings.EmailKey, "a@example.com"))
	events.Emit(account.UserChangeEvent{})
	require.Never(t, func() bool { return reads.Load() != 1 }, 100*time.Millisecond, time.Millisecond)

	require.NoError(t, settings.Set(settings.UserLevelKey, "pro"))
	events.Emit(account.UserChangeEvent{})
	readsReach(2)

	require.NoError(t, settings.Set(settings.UserIDKey, int64(2)))
	events.Emit(account.UserChangeEvent{})
	readsReach(3)

	// A reconnect takes a connect reading.
	events.Emit(vpn.StatusUpdateEvent{Status: vpn.Disconnected})
	events.Emit(vpn.StatusUpdateEvent{Status: vpn.Connected})
	readsReach(4)
}

func TestProUserMakesNoDataCapRequest(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	var reads atomic.Int32
	read := readDataCap(func(context.Context) (*datacap.Info, error) {
		reads.Add(1)
		return &datacap.Info{Enabled: true}, nil
	})

	require.NoError(t, settings.Set(settings.UserLevelKey, "pro"))
	info, err := read(t.Context())
	require.NoError(t, err)
	require.False(t, info.Enabled)
	require.Zero(t, reads.Load())

	require.NoError(t, settings.Set(settings.UserLevelKey, "free"))
	info, err = read(t.Context())
	require.NoError(t, err)
	require.True(t, info.Enabled)
	require.Equal(t, int32(1), reads.Load())
}
