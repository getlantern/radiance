package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/account"
	"github.com/getlantern/radiance/datacap"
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

func TestPrintDataUsage(t *testing.T) {
	usage := func(end time.Time) *datacap.Info {
		return &datacap.Info{Enabled: true, Usage: &datacap.Usage{
			BytesAllotted: "100", BytesUsed: "90", AllotmentEndTime: end.Format(time.RFC3339),
		}}
	}
	var out bytes.Buffer
	require.NoError(t, printDataUsage(&out, nil, fmt.Errorf("read: %w", datacap.ErrUnavailable)))
	require.Contains(t, out.String(), "unavailable")
	require.Error(t, printDataUsage(&out, nil, errors.New("not ready")))

	out.Reset()
	require.NoError(t, printDataUsage(&out, usage(time.Now().Add(time.Hour)), nil))
	require.Contains(t, out.String(), "Data used:")

	out.Reset()
	reset := usage(time.Now())
	reset.Usage.AllotmentEndTime = ""
	reset.Usage.BytesUsed = "0"
	require.NoError(t, printDataUsage(&out, reset, nil))
	require.Contains(t, out.String(), "Data used: 0.00 MB")
	require.NotContains(t, out.String(), "Resets at:")

	out.Reset()
	require.NoError(t, printDataUsage(&out, usage(time.Now().Add(-time.Hour)), nil))
	require.Contains(t, out.String(), "last allotment ended")
	require.NotContains(t, out.String(), "Data used:")
}
