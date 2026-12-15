//go:build linux

package evalconfig

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common/atomicfile"
	"github.com/getlantern/radiance/common/fileperm"
	"github.com/getlantern/radiance/common/settings"
)

func TestSharedWithdrawal(t *testing.T) {
	base := t.TempDir()
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(base))
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 123, settings.DeviceIDKey: "device", settings.TokenKey: "old"}))
	old := Session()
	require.NoError(t, os.MkdirAll(directory(base), 0700))
	grant := filepath.Join(directory(base), GrantFile)
	require.NoError(t, os.WriteFile(grant, []byte("current"), 0600))

	// A second process changes accounts while the first request is in flight.
	path := filepath.Join(base, "settings.json")
	require.NoError(t, os.Remove(path))
	require.False(t, save(t.Context(), base, old, nil, true))
	require.NoError(t, atomicfile.WriteFile(path, []byte(`{"user_id":456,"device_id":"device","token":"new"}`), 0600))
	require.False(t, save(t.Context(), base, old, nil, true))
	require.FileExists(t, grant)

	lock := flock.New(filepath.Join(base, GrantFile+".lock"))
	require.NoError(t, lock.Lock())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan bool, 1)
	go func() { done <- save(ctx, base, RequestSession("456", "device", "new"), nil, true) }()
	select {
	case saved := <-done:
		require.False(t, saved)
		require.FileExists(t, grant)
	case <-time.After(time.Second):
		_ = lock.Unlock()
		t.Fatal("cancellation did not interrupt the contended lock")
	}

	released := make(chan error, 1)
	time.AfterFunc(100*time.Millisecond, func() { released <- lock.Unlock() })
	require.True(t, save(t.Context(), base, RequestSession("456", "device", "new"), nil, true))
	require.NoError(t, <-released)
	require.NoFileExists(t, grant)

	require.NoError(t, os.WriteFile(grant, []byte("current"), 0600))
	require.NoError(t, settings.Clear(settings.UserIDKey, settings.TokenKey))
	require.False(t, save(t.Context(), base, old, nil, true))
	require.FileExists(t, grant)
	require.True(t, save(t.Context(), base, [32]byte{}, nil, true))
	require.NoFileExists(t, grant)
}

func TestEvalHandoffSurvivesAtomicReplacement(t *testing.T) {
	base := filepath.Join(t.TempDir(), ".lantern")
	require.NoError(t, os.Mkdir(base, 0700))
	watcher, err := Watch(base)
	require.NoError(t, err)
	defer watcher.Close()
	path := filepath.Join(directory(base), GrantFile)
	wait := func(op fsnotify.Op) {
		t.Helper()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for {
			select {
			case event := <-watcher.Events:
				if event.Name == path && event.Has(op) {
					return
				}
			case err := <-watcher.Errors:
				t.Fatal(err)
			case <-timer.C:
				t.Fatalf("no handoff event for %s", op)
			}
		}
	}
	for _, data := range []string{"first", "second"} {
		require.NoError(t, atomicfile.WriteFile(path, []byte(data), fileperm.Private))
		wait(fsnotify.Create)
	}
	require.NoError(t, os.Remove(path))
	wait(fsnotify.Remove)
}
