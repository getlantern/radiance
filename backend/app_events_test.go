package backend

import (
	"testing"

	"github.com/getlantern/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/config"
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
