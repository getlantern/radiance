package backend

import (
	"context"
	"path/filepath"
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
	r := &LocalBackend{ctx: ctx, dataCap: datacap.New(read, filepath.Join(t.TempDir(), "datacap-warnings.json")), dataCapAccount: currentDataCapAccount()}
	r.startDataCapListeners()
	defer r.dataCap.Close()
	readsReach := func(n int32) {
		t.Helper()
		require.Eventually(t, func() bool { return reads.Load() == n }, 3*time.Second, time.Millisecond)
	}
	events.Emit(vpn.StatusUpdateEvent{Status: vpn.Connected})
	readsReach(1)
	require.Eventually(t, func() bool { _, ok := r.dataCap.Info(); return ok }, 3*time.Second, time.Millisecond, "the reading is applied")
	r.dataCap.Add(500)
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

	// A reconnect within a minute of the last reading takes none.
	events.Emit(vpn.StatusUpdateEvent{Status: vpn.Disconnected})
	events.Emit(vpn.StatusUpdateEvent{Status: vpn.Connected})
	require.Never(t, func() bool { return reads.Load() != 3 }, 100*time.Millisecond, time.Millisecond)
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

func TestDataCapSeedsConnectedVPN(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var reads atomic.Int32
	read := func(context.Context) (*datacap.Info, error) {
		reads.Add(1)
		return &datacap.Info{}, nil
	}
	r := &LocalBackend{ctx: ctx, dataCap: datacap.New(read, filepath.Join(t.TempDir(), "datacap-warnings.json"))}
	defer r.dataCap.Close()

	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Connected })
	require.Eventually(t, func() bool { return reads.Load() == 1 }, 3*time.Second, time.Millisecond,
		"a tunnel that connected before the listeners started takes the connect reading")
}

func TestDataCapRefreshesForAccountChangedBeforeStart(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	require.NoError(t, settings.Set(settings.UserIDKey, int64(1)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var reads atomic.Int32
	read := func(context.Context) (*datacap.Info, error) {
		reads.Add(1)
		return &datacap.Info{}, nil
	}
	r := &LocalBackend{ctx: ctx, dataCap: datacap.New(read, filepath.Join(t.TempDir(), "datacap-warnings.json")), dataCapAccount: currentDataCapAccount()}
	defer r.dataCap.Close()
	_, err := r.DataCapInfo(ctx)
	require.NoError(t, err)

	// The user changes, as over IPC, before Start registers the listeners.
	require.NoError(t, settings.Set(settings.UserIDKey, int64(2)))
	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Disconnected })
	_, err = r.DataCapInfo(ctx)
	require.NoError(t, err)
	require.Equal(t, int32(2), reads.Load(), "the first account's reading isn't kept")
}

func TestDataCapAccountChangeBeforeStartTakesOneConnectReading(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	require.NoError(t, settings.Set(settings.UserIDKey, int64(1)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var reads atomic.Int32
	release := make(chan struct{})
	read := func(ctx context.Context) (*datacap.Info, error) {
		reads.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return &datacap.Info{}, nil
	}
	r := &LocalBackend{ctx: ctx, dataCap: datacap.New(read, filepath.Join(t.TempDir(), "datacap-warnings.json")), dataCapAccount: currentDataCapAccount()}
	defer r.dataCap.Close()
	defer close(release)

	require.NoError(t, settings.Set(settings.UserIDKey, int64(2)))
	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Connected })
	require.Eventually(t, func() bool { return reads.Load() == 1 }, 3*time.Second, time.Millisecond, "the connect reading")
	require.Never(t, func() bool { return reads.Load() > 1 }, 100*time.Millisecond, time.Millisecond, "one connect reading, not one replaced by a refresh")
}
