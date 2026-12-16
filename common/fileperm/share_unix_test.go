//go:build !windows

package fileperm

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func otherMode() os.FileMode {
	if File == 0o600 {
		return 0o640
	}
	return 0o600
}

// A FIFO in the file's place neither blocks the repair nor changes mode.
func TestShareLeavesAFIFOAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-stats.json")
	require.NoError(t, syscall.Mkfifo(path, uint32(otherMode())))
	require.NoError(t, os.Chmod(path, otherMode()))

	done := make(chan struct{})
	go func() {
		Share(path, false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the repair blocked on a FIFO")
	}
	info, err := os.Lstat(path)
	require.NoError(t, err)
	assert.Equal(t, otherMode(), info.Mode().Perm())
}

// A file another user owns keeps its mode, so root never widens it.
func TestShareLeavesAnotherUsersFileAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-stats.json")
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	require.NoError(t, os.Chmod(path, otherMode()))
	euid := shareEUID
	shareEUID = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { shareEUID = euid })

	Share(path, false)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, otherMode(), info.Mode().Perm())
}
