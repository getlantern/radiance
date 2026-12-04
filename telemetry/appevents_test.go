package telemetry

import (
	"context"
	"strings"
	"testing"

	"github.com/getlantern/common"
	semconv "github.com/getlantern/semconv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/getlantern/radiance/config"
)

func eventsOn() config.Config {
	return config.Config{
		OTEL:     common.OTEL{Endpoint: "collector.test:443"},
		Features: map[string]bool{appEventsFeature: true},
	}
}

func recordInMemory(t *testing.T, a Attributes) *tracetest.InMemoryExporter {
	t.Helper()
	mem := tracetest.NewInMemoryExporter()
	appEventProvider.Store(sdktrace.NewTracerProvider(sdktrace.WithSyncer(mem), sdktrace.WithResource(appEventResource(a))))
	t.Cleanup(func() { _ = shutdownAppEvents() })
	return mem
}

func TestRecordAppEventExportsAnAnonymousRootSpan(t *testing.T) {
	mem := recordInMemory(t, Attributes{
		AppVersion: "10.0.3",
		DeviceID:   "device-1234",
		GeoCountry: "IR",
		Platform:   "android",
		OSName:     "android",
		OSVersion:  "Android 15",
		Timezone:   "Asia/Tehran",
	})

	require.NoError(t, RecordAppEvent(AppEvent{
		Name:       "funnel.purchase_failed",
		Attributes: map[string]string{"payment.plan": "1y-usd", "payment.provider": "stripe", "plans": "3"},
	}))

	spans := mem.GetSpans()
	require.Len(t, spans, 1)
	span := spans[0]
	assert.Equal(t, "funnel.purchase_failed", span.Name)
	assert.False(t, span.Parent.IsValid(), "an event starts its own trace")
	assert.ElementsMatch(t, []attribute.KeyValue{
		attribute.String("payment.plan", "1y-usd"),
		attribute.String("payment.provider", "stripe"),
		attribute.String("plans", "3"),
	}, span.Attributes)

	res := span.Resource.Set()
	for key, want := range map[attribute.Key]string{
		semconv.ServiceNameKey:       "lantern-client",
		semconv.ServiceVersionKey:    "10.0.3",
		semconv.GeoCountryISOCodeKey: "IR",
		semconv.ClientPlatformKey:    "android",
	} {
		got, ok := res.Value(key)
		assert.True(t, ok, "missing %s", key)
		assert.Equal(t, want, got.AsString(), key)
	}
	for _, kv := range res.ToSlice() {
		assert.NotEqual(t, semconv.ClientDeviceIDKey, kv.Key)
		for _, identifying := range []string{"device-1234", "Android 15", "Asia/Tehran"} {
			assert.NotEqual(t, identifying, kv.Value.Emit(), kv.Key)
		}
	}
}

func TestRecordAppEventRejectsMalformedNames(t *testing.T) {
	mem := recordInMemory(t, Attributes{})

	for name, e := range map[string]AppEvent{
		"empty name":       {},
		"uppercase name":   {Name: "Funnel.Viewed"},
		"name with spaces": {Name: "paywall viewed"},
		"long name":        {Name: strings.Repeat("a", appEventNameMaxLen+1)},
		"name with digits": {Name: "funnel.u12345"},
	} {
		assert.ErrorIs(t, RecordAppEvent(e), ErrInvalidAppEvent, name)
	}
	assert.Empty(t, mem.GetSpans())
}

func TestRecordAppEventDropsEventsWhileDisabled(t *testing.T) {
	require.NoError(t, shutdownAppEvents())
	require.NoError(t, RecordAppEvent(AppEvent{Name: "funnel.viewed"}))
	require.ErrorIs(t, RecordAppEvent(AppEvent{Name: "Not Valid"}), ErrInvalidAppEvent, "a disabled recorder still validates")
}

func appEventsRunning() bool {
	return appEventProvider.Load() != nil
}

func TestSetupAppEventsNeedsAnEndpointAndOnlyItsOwnFeature(t *testing.T) {
	t.Cleanup(func() { _ = shutdownAppEvents() })

	setupAppEvents(eventsOn())
	assert.True(t, appEventsRunning())

	tracesOff := eventsOn()
	tracesOff.Features[common.TRACES] = false
	setupAppEvents(tracesOff)
	assert.True(t, appEventsRunning(), "otel.traces does not gate app events")

	noEndpoint := eventsOn()
	noEndpoint.OTEL.Endpoint = ""
	setupAppEvents(noEndpoint)
	assert.False(t, appEventsRunning())

	setupAppEvents(config.Config{OTEL: eventsOn().OTEL})
	assert.False(t, appEventsRunning(), "a missing flag means off")
}

func TestSetupAppEventsShutsDownWhenTheFlagTurnsOff(t *testing.T) {
	mem := recordInMemory(t, Attributes{})

	off := eventsOn()
	off.Features[appEventsFeature] = false
	setupAppEvents(off)

	assert.False(t, appEventsRunning())
	require.NoError(t, RecordAppEvent(AppEvent{Name: "funnel.viewed"}))
	assert.Empty(t, mem.GetSpans())
}

func TestSetupAppEventsRebuildsOnlyWhenItsInputsChange(t *testing.T) {
	t.Cleanup(func() { _ = shutdownAppEvents() })

	setupAppEvents(eventsOn())
	first := appEventProvider.Load()
	require.NotNil(t, first)

	otherFlag := eventsOn()
	otherFlag.Features[common.GCP] = true
	setupAppEvents(otherFlag)
	assert.Same(t, first, appEventProvider.Load(), "an unrelated flag keeps the pipeline")

	moved := eventsOn()
	moved.Country = "IR"
	setupAppEvents(moved)
	second := appEventProvider.Load()
	require.NotNil(t, second)
	assert.NotSame(t, first, second, "a new country rebuilds the resource")
}

func TestCloseContextShutsDownAppEventsOnAnExpiredContext(t *testing.T) {
	mem := recordInMemory(t, Attributes{})
	provider := appEventProvider.Load()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = CloseContext(ctx)

	assert.False(t, appEventsRunning())
	_, span := provider.Tracer("test").Start(context.Background(), "after_close")
	span.End()
	assert.Empty(t, mem.GetSpans(), "the provider's processors were shut down")
}
