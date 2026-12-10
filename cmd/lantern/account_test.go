package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/account"
)

func TestPrintPasswordLoginResult(t *testing.T) {
	output, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = output
	t.Cleanup(func() {
		os.Stdout = stdout
		output.Close()
	})

	t.Run("device limit", func(t *testing.T) {
		err := printPasswordLoginResult(&account.UserData{Success: false})
		require.ErrorContains(t, err, "device limit reached")
		printed, err := os.ReadFile(output.Name())
		require.NoError(t, err)
		require.Empty(t, printed)
	})

	t.Run("signed in", func(t *testing.T) {
		err := printPasswordLoginResult(&account.UserData{Success: true, LegacyToken: "test-token"})
		require.NoError(t, err)
		printed, err := os.ReadFile(output.Name())
		require.NoError(t, err)
		require.Contains(t, string(printed), "Logged in successfully.")
		require.Contains(t, string(printed), `"success": true`)
		require.NotContains(t, string(printed), "test-token")
	})
}
