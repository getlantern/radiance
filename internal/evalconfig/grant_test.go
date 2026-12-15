//go:build linux

package evalconfig

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common/atomicfile"
	"github.com/getlantern/radiance/common/fileperm"
)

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
