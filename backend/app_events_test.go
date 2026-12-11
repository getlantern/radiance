package backend

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getlantern/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/config"
	"github.com/getlantern/radiance/events"
	"github.com/getlantern/radiance/telemetry"
)

func TestAppEventsNeedAnEndpointAndOnlyTheirOwnFeature(t *testing.T) {
	on := config.Config{
		OTEL:     common.OTEL{Endpoint: "collector.test:443"},
		Features: map[string]bool{telemetry.AppEventsFeature: true, common.TRACES: false},
	}
	assert.True(t, appEventsEnabled(on), "otel.traces does not gate app events")

	noEndpoint := on
	noEndpoint.OTEL.Endpoint = ""
	assert.False(t, appEventsEnabled(noEndpoint))

	assert.False(t, appEventsEnabled(config.Config{OTEL: on.OTEL}), "a missing flag means off")
}

func TestAppEventsFollowCurrentConfigUntilClose(t *testing.T) {
	require.NoError(t, telemetry.StopAppEvents())
	t.Cleanup(func() { _ = telemetry.StopAppEvents() })
	var starts atomic.Int32
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.MessageKey && a.Value.String() == "App events initialized" {
				starts.Add(1)
			}
			return a
		},
	})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	cfg := cachedConfig()
	cfg.Features = map[string]bool{telemetry.AppEventsFeature: true}
	cfg.OTEL.Endpoint = "127.0.0.1:1"
	r := proxylessBackend(t, t.TempDir(), cfg)
	r.ctx, r.cancel = context.WithCancel(r.ctx)
	t.Cleanup(r.Close)
	r.startAppEvents()
	require.EqualValues(t, 1, starts.Load())

	require.NoError(t, telemetry.StopAppEvents())
	events.Emit(config.NewConfigEvent{New: cachedConfig()})
	require.Eventually(t, func() bool { return starts.Load() == 2 }, 2*time.Second, 10*time.Millisecond,
		"the current config enables app events even though the delayed notification does not")

	r.Close()
	r.applyAppEvents()
	require.EqualValues(t, 2, starts.Load(), "a late callback must not restart the closed backend's pipeline")
}

func deviceTracingRunning() bool {
	_, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	return ok
}

func TestDeviceTelemetryFollowsConsent(t *testing.T) {
	cfg := cachedConfig()
	cfg.OTEL = common.OTEL{Endpoint: "collector.test:443"}
	cfg.Features = map[string]bool{common.TRACES: true, telemetry.AppEventsFeature: true}
	r := proxylessBackend(t, t.TempDir(), cfg)
	t.Cleanup(r.stopTelemetry)

	require.NoError(t, r.PatchSettings(settings.Settings{settings.TelemetryKey: true}))
	require.True(t, deviceTracingRunning())

	require.NoError(t, r.PatchSettings(settings.Settings{settings.TelemetryKey: false}))
	assert.False(t, deviceTracingRunning())
}
