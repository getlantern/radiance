//go:build !windows

package datacap

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common/fileperm"
)

// A backend with a restrictive umask, as the root network extension may run
// with, still leaves the file and its lock open to the other backend.
func TestWarningsSharedUnderARestrictiveUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	path := filepath.Join(t.TempDir(), "datacap-warnings.json")
	_, err := warningFile(path).save(warningRecord{AllotmentEnd: endKey(time.Now().Format(time.RFC3339)), Acked: LevelHalf})
	require.NoError(t, err)

	for _, p := range []string{path, path + ".lock"} {
		info, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, fileperm.File, info.Mode().Perm(), p)
	}
}
