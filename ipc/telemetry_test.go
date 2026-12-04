package ipc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/getlantern/radiance/backend"
	"github.com/getlantern/radiance/telemetry"
)

func TestTelemetryEventEndpoint(t *testing.T) {
	api := newLocalAPI(&backend.LocalBackend{}, false)

	w := serveHelper(t, api, http.MethodPost, telemetryEventEndpoint, telemetry.AppEvent{
		Name:       "funnel.plan_selected",
		Attributes: map[string]string{"payment.plan": "1y-usd"},
	})
	assert.Equal(t, http.StatusOK, w.Code, "a valid event is accepted while app events are disabled")

	w = serveHelper(t, api, http.MethodPost, telemetryEventEndpoint, telemetry.AppEvent{
		Name:       "funnel.plan_selected",
		Attributes: map[string]string{"email": "a@example.com"},
	})
	assert.Equal(t, http.StatusOK, w.Code, "a disabled recorder does not validate")

	w = serveHelper(t, api, http.MethodGet, telemetryEventEndpoint, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
}

func TestTelemetryEventLeavesNoDeviceIdentifiedSpan(t *testing.T) {
	mem := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(mem))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prevTP); _ = tp.Shutdown(context.Background()) })

	api := newLocalAPI(&backend.LocalBackend{}, false)
	c := newClient()
	c.http.Transport = localTransport{api: api}
	require.NoError(t, c.RecordAppEvent(context.Background(), telemetry.AppEvent{Name: "funnel.paywall_viewed"}))
	assert.Empty(t, mem.GetSpans())

	ctx, span := tp.Tracer("caller").Start(context.Background(), "caller")
	r := httptest.NewRequest(http.MethodPost, telemetryEventEndpoint, strings.NewReader(`{"name":"funnel.paywall_viewed"}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, r)
	span.End()
	require.Equal(t, http.StatusOK, rec.Code)

	spans := mem.GetSpans()
	require.Len(t, spans, 1)
	assert.Empty(t, spans[0].Attributes, "the caller's span is not annotated with the route")
}
