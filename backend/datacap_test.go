package backend

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/account"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/datacap"
	"github.com/getlantern/radiance/events"
	"github.com/getlantern/radiance/vpn"
)

func newDataCapTestBackend(t *testing.T) (*LocalBackend, *atomic.Int32) {
	t.Helper()
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	require.NoError(t, settings.Set(settings.UserIDKey, int64(1)))
	require.NoError(t, settings.Set(settings.UserLevelKey, "free"))
	var reads atomic.Int32
	read := func(context.Context) (*datacap.Info, error) {
		reads.Add(1)
		used := "0"
		if settings.GetInt64(settings.UserIDKey) == 2 {
			used = "800000000"
		}
		return &datacap.Info{Enabled: true, Usage: &datacap.Usage{BytesAllotted: "1000000000", BytesUsed: used}}, nil
	}
	e := datacap.New(readDataCap(read))
	t.Cleanup(e.Close)
	return &LocalBackend{ctx: t.Context(), dataCap: e, dataCapAccount: currentDataCapAccount()}, &reads
}

func waitDataCap(t *testing.T, r *LocalBackend, enabled bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		info, err := r.DataCapInfo(t.Context())
		return err == nil && info.Enabled == enabled
	}, 3*time.Second, time.Millisecond)
}

func TestDataCapFollowsVPNAndAccount(t *testing.T) {
	r, reads := newDataCapTestBackend(t)
	r.startDataCapListeners()
	waitDataCap(t, r, true)
	require.Equal(t, int32(1), reads.Load())
	events.Emit(vpn.StatusUpdateEvent{Status: vpn.Connected})
	require.Eventually(t, func() bool {
		r.dataCap.Add(1)
		info, err := r.DataCapInfo(t.Context())
		return err == nil && info.Usage.BytesUsed != "0"
	}, 3*time.Second, time.Millisecond)
	require.Equal(t, int32(1), reads.Load())
	require.NoError(t, settings.Set(settings.EmailKey, "a@example.com"))
	r.refreshDataCapIfChanged()
	_, err := r.DataCapInfo(t.Context())
	require.NoError(t, err)
	for _, patch := range []settings.Settings{
		{settings.UserIDKey: int64(2)}, {settings.UserLevelKey: "pro"}, {settings.UserLevelKey: "free"},
	} {
		require.NoError(t, settings.Patch(patch))
		events.Emit(account.UserChangeEvent{})
		waitForSwitchedAccount(t, r)
	}
	require.Equal(t, int32(3), reads.Load())
}

func waitForSwitchedAccount(t *testing.T, r *LocalBackend) {
	t.Helper()
	if settings.IsPro() {
		waitDataCap(t, r, false)
		return
	}
	require.Eventually(t, func() bool {
		info, err := r.DataCapInfo(t.Context())
		return err == nil && info.Enabled && info.Usage.BytesUsed == "800000000"
	}, 3*time.Second, time.Millisecond)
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
	r, reads := newDataCapTestBackend(t)
	require.NoError(t, settings.Set(settings.UserIDKey, int64(2)))
	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Connected })
	require.Equal(t, currentDataCapAccount(), r.dataCapAccount)
	waitDataCap(t, r, true)
	r.dataCap.Add(500)
	info, err := r.DataCapInfo(t.Context())
	require.NoError(t, err)
	require.Equal(t, "800000500", info.Usage.BytesUsed)
	require.Equal(t, int32(1), reads.Load())
}

func TestPatchSettingsAccountChangeRefreshesDataCap(t *testing.T) {
	r, reads := newDataCapTestBackend(t)
	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Disconnected })
	waitDataCap(t, r, true)
	for _, patch := range []settings.Settings{{settings.UserIDKey: int64(2)}, {settings.UserLevelKey: "pro"}, {settings.UserLevelKey: "free"}} {
		require.NoError(t, r.PatchSettings(patch))
		waitForSwitchedAccount(t, r)
	}
	require.Equal(t, int32(3), reads.Load())
}

func TestVPNConnectionEnablesTrafficReadings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial vpn.VPNStatus
		event   vpn.VPNStatus
		want    int32
	}{
		{"connected before start", vpn.Connected, "", 2},
		{"connected after start", vpn.Disconnected, vpn.Connected, 2},
		{"disconnected after start", vpn.Connected, vpn.Disconnected, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, reads := newDataCapTestBackend(t)
				r.startDataCapListenersWith(func() vpn.VPNStatus { return tc.initial })
				if tc.event != "" {
					events.Emit(vpn.StatusUpdateEvent{Status: tc.event})
				}
				synctest.Wait()
				require.Equal(t, int32(1), reads.Load())
				time.Sleep(time.Minute)
				r.dataCap.Sample()
				r.dataCap.Add(100_000_000)
				synctest.Wait()
				require.Equal(t, tc.want, reads.Load())
			})
		})
	}
}

func TestDataCapFollowsAccountSavedByAnotherProcess(t *testing.T) {
	r, _ := newDataCapTestBackend(t)
	require.NoError(t, settings.Set(settings.UserLevelKey, "pro"))
	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Disconnected })
	waitDataCap(t, r, false)

	// The level changes with no event and no key in the patch.
	require.NoError(t, settings.Set(settings.UserLevelKey, "free"))
	require.NoError(t, r.PatchSettings(settings.Settings{settings.AutoConnectKey: true}))
	waitDataCap(t, r, true)
}

func TestLogoutTakesOneBaseline(t *testing.T) {
	r, reads := newDataCapTestBackend(t)
	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Disconnected })
	waitDataCap(t, r, true)

	require.NoError(t, settings.Set(settings.UserIDKey, int64(0)))
	r.refreshDataCapIfChanged()
	info, err := r.DataCapInfo(t.Context())
	require.NoError(t, err)
	require.Equal(t, "0", info.Usage.BytesUsed)
	require.NoError(t, settings.Set(settings.UserIDKey, int64(2)))
	r.refreshDataCapIfChanged()
	waitForSwitchedAccount(t, r)
	require.Equal(t, int32(2), reads.Load())
}

func TestDataCapFollowsAccountOnVPNStatus(t *testing.T) {
	r, _ := newDataCapTestBackend(t)
	require.NoError(t, settings.Set(settings.UserLevelKey, "pro"))
	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Disconnected })
	waitDataCap(t, r, false)
	require.NoError(t, settings.Set(settings.UserLevelKey, "free"))
	events.Emit(vpn.StatusUpdateEvent{Status: vpn.Connected})
	waitDataCap(t, r, true)
}

func TestProLogoutRestoresTheCap(t *testing.T) {
	r, _ := newDataCapTestBackend(t)
	require.NoError(t, settings.Set(settings.UserLevelKey, "pro"))
	r.startDataCapListenersWith(func() vpn.VPNStatus { return vpn.Disconnected })
	waitDataCap(t, r, false)
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: int64(0), settings.UserLevelKey: ""}))
	r.refreshDataCapIfChanged()
	waitDataCap(t, r, true)
}
