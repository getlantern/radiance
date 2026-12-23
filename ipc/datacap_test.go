package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/datacap"
	"github.com/getlantern/radiance/events"
)

func dataCapEstimator(t *testing.T, end string) (*datacap.Estimator, func(int64)) {
	settings.Reset()
	require.NoError(t, settings.InitSettings(t.TempDir()))
	t.Cleanup(settings.Reset)
	var used atomic.Int64
	used.Store(850000)
	read := func(context.Context) (*datacap.Info, error) {
		return &datacap.Info{Enabled: true, Usage: &datacap.Usage{
			BytesAllotted:    "1000000",
			BytesUsed:        strconv.FormatInt(used.Load(), 10),
			AllotmentEndTime: end,
		}}, nil
	}
	e := datacap.New(read)
	t.Cleanup(e.Close)
	// A late baseline event would duplicate the initial stream frame.
	applied := make(chan struct{}, 1)
	sub := events.Subscribe(func(datacap.InfoEvent) {
		select {
		case applied <- struct{}{}:
		default:
		}
	})
	defer sub.Unsubscribe()
	e.SetConnected(true)
	e.Add(1)
	select {
	case <-applied:
	case <-time.After(5 * time.Second):
		t.Fatal("no reading applied")
	}
	return e, used.Store
}

func dataCapAPI(e *datacap.Estimator) *localapi {
	read := func(context.Context) (*datacap.Info, error) { return e.Info() }
	return &localapi{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == accountDataCapStreamEndpoint {
			streamDataCap(w, r, read)
			return
		}
		info, err := e.Info()
		writeDataCapInfo(w, info, err)
	})}
}

func TestDataCapStreamSnapshotAndRefresh(t *testing.T) {
	e, setUsed := dataCapEstimator(t, time.Now().Add(time.Hour).Format(time.RFC3339))
	stream := openStreamHandler(t, dataCapAPI(e), accountDataCapStreamEndpoint)
	var info datacap.Info
	require.NoError(t, json.Unmarshal([]byte(readFrame(t, stream)), &info))
	require.Equal(t, "850000", info.Usage.BytesUsed)
	setUsed(1000000)
	e.Refresh()
	require.NoError(t, json.Unmarshal([]byte(readFrame(t, stream)), &info))
	require.True(t, info.Exhausted)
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

func TestDataCapInfoTellsUnavailableFromUncapped(t *testing.T) {
	settings.Reset()
	require.NoError(t, settings.InitSettings(t.TempDir()))
	t.Cleanup(settings.Reset)
	var reads atomic.Int32
	var uncapped atomic.Bool
	read := func(context.Context) (*datacap.Info, error) {
		reads.Add(1)
		if !uncapped.Load() {
			return nil, errors.New("unreachable")
		}
		return &datacap.Info{}, nil
	}
	e := datacap.New(read)
	t.Cleanup(e.Close)
	api := dataCapAPI(e)
	c := newClient()
	c.http.Transport = localTransport{api: api}

	_, err := c.DataCapInfo(context.Background())
	require.ErrorIs(t, err, datacap.ErrUnavailable, "no reading")
	w := serveHelper(t, api, http.MethodGet, accountDataCapEndpoint, nil)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	require.Zero(t, reads.Load())
	e.SetConnected(true)
	e.Add(1)
	require.Eventually(t, func() bool { return reads.Load() == 1 }, 3*time.Second, time.Millisecond)
	uncapped.Store(true)
	e.Refresh()
	require.Eventually(t, func() bool {
		_, err := e.Info()
		return err == nil
	}, 3*time.Second, time.Millisecond)
	info, err := c.DataCapInfo(context.Background())
	require.NoError(t, err)
	assert.False(t, info.Enabled, "a confirmed uncapped reading")
	assert.Equal(t, int32(2), reads.Load(), "requests never start readings")
}

func TestDataCapInfoReportsADaemonThatIsNotReady(t *testing.T) {
	c := newClient()
	c.http.Transport = localTransport{api: newLocalAPI(nil, false)}
	_, err := c.DataCapInfo(context.Background())
	require.Error(t, err)
	assert.NotErrorIs(t, err, datacap.ErrUnavailable)
}

func TestDataCapStreamSkipsUnavailableSnapshot(t *testing.T) {
	e := datacap.New(func(context.Context) (*datacap.Info, error) { return &datacap.Info{}, nil })
	t.Cleanup(e.Close)
	stream := openStreamHandler(t, dataCapAPI(e), accountDataCapStreamEndpoint)
	e.Start()
	require.JSONEq(t, `{"enabled":false}`, readFrame(t, stream))
}
