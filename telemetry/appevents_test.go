package telemetry

import (
	"context"
	"strings"
	"testing"
	"time"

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
	return config.Config{OTEL: common.OTEL{Endpoint: "collector.test:443"}}
}

func recordInMemory(t *testing.T, a Attributes) *tracetest.InMemoryExporter {
	t.Helper()
	mem := tracetest.NewInMemoryExporter()
	appEventProvider.Store(sdktrace.NewTracerProvider(sdktrace.WithSyncer(mem), sdktrace.WithResource(appEventResource(a))))
	t.Cleanup(func() { _ = StopAppEvents() })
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
	assert.Equal(t, span.StartTime, span.StartTime.Truncate(time.Minute), "the start time is rounded")
	assert.Equal(t, span.StartTime, span.EndTime, "the end time is rounded the same way")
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
	require.NoError(t, StopAppEvents())
	require.NoError(t, RecordAppEvent(AppEvent{Name: "funnel.viewed"}))
	require.ErrorIs(t, RecordAppEvent(AppEvent{Name: "Not Valid"}), ErrInvalidAppEvent, "a disabled recorder still validates")
}

func TestSetupAppEventsRebuildsOnlyWhenItsInputsChange(t *testing.T) {
	t.Cleanup(func() { _ = StopAppEvents() })

	SetupAppEvents(eventsOn())
	first := appEventProvider.Load()
	require.NotNil(t, first)

	otherFlag := eventsOn()
	otherFlag.Features = map[string]bool{common.GCP: true}
	SetupAppEvents(otherFlag)
	assert.Same(t, first, appEventProvider.Load(), "an unrelated flag keeps the pipeline")

	moved := eventsOn()
	moved.Country = "IR"
	SetupAppEvents(moved)
	second := appEventProvider.Load()
	require.NotNil(t, second)
	assert.NotSame(t, first, second, "a new country rebuilds the resource")
}

func TestCloseContextLeavesAppEventsRunning(t *testing.T) {
	mem := recordInMemory(t, Attributes{})

	require.NoError(t, CloseContext(context.Background()))

	require.NoError(t, RecordAppEvent(AppEvent{Name: "funnel.viewed"}))
	assert.Len(t, mem.GetSpans(), 1)
}

type shutdownRecorder struct {
	*tracetest.InMemoryExporter
	shutdownCtxErrs []error
}

func (r *shutdownRecorder) Shutdown(ctx context.Context) error {
	r.shutdownCtxErrs = append(r.shutdownCtxErrs, ctx.Err())
	return nil
}

func TestStopAppEventsDrainsQueuedEvents(t *testing.T) {
	rec := &shutdownRecorder{InMemoryExporter: tracetest.NewInMemoryExporter()}
	appEventProvider.Store(sdktrace.NewTracerProvider(sdktrace.WithBatcher(rec,
		sdktrace.WithBatchTimeout(time.Hour), sdktrace.WithMaxExportBatchSize(32))))
	t.Cleanup(func() { _ = StopAppEvents() })

	require.NoError(t, RecordAppEvent(AppEvent{Name: "funnel.viewed"}))
	require.Empty(t, rec.GetSpans())

	require.NoError(t, StopAppEvents())

	assert.Nil(t, appEventProvider.Load())
	assert.Equal(t, []error{nil}, rec.shutdownCtxErrs, "the exporter is shut down once, on a live context")
	spans := rec.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "funnel.viewed", spans[0].Name)
	require.NoError(t, RecordAppEvent(AppEvent{Name: "funnel.viewed"}), "a stopped recorder drops events")
	assert.Len(t, rec.GetSpans(), 1)
}
