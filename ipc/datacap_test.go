package ipc

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/backend"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/datacap"
)

// dataCapBackend returns a backend whose estimator has taken a reading of
// 85% of a 1,000,000-byte allotment ending at end, and the estimator's meter.
func dataCapBackend(t *testing.T, end string) (*backend.LocalBackend, *datacap.Meter) {
	settings.Reset()
	require.NoError(t, settings.InitSettings(t.TempDir()))
	t.Cleanup(settings.Reset)
	read := func(context.Context) (*datacap.Info, error) {
		return &datacap.Info{Enabled: true, Usage: &datacap.Usage{
			BytesAllotted:    "1000000",
			BytesUsed:        "850000",
			AllotmentEndTime: end,
		}}, nil
	}
	m := datacap.NewMeter()
	e := datacap.New(m, read)
	t.Cleanup(e.Close)
	e.SetConnected(true)
	require.Eventually(t, func() bool { info, ok := e.Info(); return ok && info.PendingWarning != 0 }, 5*time.Second, 10*time.Millisecond)
	b := &backend.LocalBackend{}
	b.UseDataCapForTest(e)
	return b, m
}

func TestDataCapStreamCarriesWarnings(t *testing.T) {
	end := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	b, m := dataCapBackend(t, end)

	var info datacap.Info
	stream := openStream(t, b, accountDataCapStreamEndpoint)
	require.NoError(t, json.Unmarshal([]byte(readFrame(t, stream)), &info))
	assert.Equal(t, datacap.LevelHigh, info.PendingWarning)

	m.Add(200_000)
	require.NoError(t, json.Unmarshal([]byte(readFrame(t, stream)), &info))
	assert.Equal(t, datacap.LevelFull, info.PendingWarning, "a later warning reaches an open stream")

	c := newClient()
	c.http.Transport = localTransport{api: newLocalAPI(b, false)}
	assert.Error(t, c.AckDataCapWarning(context.Background(), 70, end), "not a warning level")
	require.NoError(t, c.AckDataCapWarning(context.Background(), datacap.LevelFull, end))
	got, ok := b.DataCapEstimate()
	require.True(t, ok)
	assert.Zero(t, got.PendingWarning, "acknowledged")
}

func TestDataCapStreamSendsEstimate(t *testing.T) {
	b, _ := dataCapBackend(t, time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339))
	var info datacap.Info
	require.NoError(t, json.Unmarshal([]byte(readFrame(t, openStream(t, b, accountDataCapStreamEndpoint))), &info))
	require.NotNil(t, info.Usage)
	assert.True(t, info.Enabled)
	assert.Equal(t, strconv.Itoa(850000), info.Usage.BytesUsed)
}

func TestDataCapAckInvalidArguments(t *testing.T) {
	b, _ := dataCapBackend(t, time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339))
	w := serveHelper(t, newLocalAPI(b, false), http.MethodPost, accountDataCapWarningAckEndpoint, DataCapWarningAck{Level: 1})
	assert.Equal(t, http.StatusBadRequest, w.Code)
	w = serveHelper(t, newLocalAPI(b, false), http.MethodPost, accountDataCapWarningAckEndpoint, DataCapWarningAck{Level: datacap.LevelHalf})
	assert.Equal(t, http.StatusBadRequest, w.Code, "no allotment end")
}

func TestDataCapInfoCarriesPendingWarning(t *testing.T) {
	end := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	b, _ := dataCapBackend(t, end)
	c := newClient()
	c.http.Transport = localTransport{api: newLocalAPI(b, false)}

	info, err := c.DataCapInfo(context.Background())
	require.NoError(t, err)
	assert.Equal(t, datacap.LevelHigh, info.PendingWarning)

	require.NoError(t, c.AckDataCapWarning(context.Background(), datacap.LevelHigh, end))
	info, err = c.DataCapInfo(context.Background())
	require.NoError(t, err)
	assert.Zero(t, info.PendingWarning, "acknowledged")
}

func TestDataCapStreamRunsWhileDisconnected(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newClient()
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != accountDataCapStreamEndpoint {
			// The VPN status never arrives, as if it never connected.
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"enabled\":true}\n\n")),
			Header:     make(http.Header),
		}, nil
	})
	got := make(chan datacap.Info, 1)
	go func() {
		_ = c.DataCapStream(ctx, func(info datacap.Info) {
			select {
			case got <- info:
			default:
			}
		})
	}()
	select {
	case info := <-got:
		assert.True(t, info.Enabled)
	case <-time.After(5 * time.Second):
		t.Fatal("no estimate before the VPN connected")
	}
}
