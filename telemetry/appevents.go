package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	semconv "github.com/getlantern/semconv"

	"github.com/getlantern/radiance/config"
)

const (
	appEventServiceName     = "lantern-client"
	appEventTracerName      = "github.com/getlantern/lantern"
	appEventNameMaxLen      = 64
	appEventShutdownTimeout = 5 * time.Second
)

// Gates app events, which ignore telemetry consent and otel.traces.
const appEventsFeature = "otel.purchase_events"

var (
	// No digits, so a name can't carry a numeric ID.
	appEventNamePattern = regexp.MustCompile(`^[a-z][a-z_]*(\.[a-z][a-z_]*)*$`)

	// nil while app events are disabled.
	appEventProvider atomic.Pointer[sdktrace.TracerProvider]
)

// ErrInvalidAppEvent means an [AppEvent] has a malformed name; a retry fails the same way.
var ErrInvalidAppEvent = errors.New("invalid app event")

// AppEvent is one step a user took in the client UI, such as viewing the paywall.
//
// Name is lowercase dotted words without digits, at most 64 bytes. Attributes are exported
// unvalidated, so they must hold only values many users share.
type AppEvent struct {
	Name       string            `json:"name"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// RecordAppEvent exports e as an always-sampled root span that carries no device ID. It fails
// with [ErrInvalidAppEvent] for a malformed name, drops e while app events are off, and never
// waits on the network.
func RecordAppEvent(e AppEvent) error {
	if len(e.Name) > appEventNameMaxLen || !appEventNamePattern.MatchString(e.Name) {
		return fmt.Errorf("%w: malformed name", ErrInvalidAppEvent)
	}
	provider := appEventProvider.Load()
	if provider == nil {
		return nil
	}
	attrs := make([]attribute.KeyValue, 0, len(e.Attributes))
	for k, v := range e.Attributes {
		attrs = append(attrs, attribute.String(k, v))
	}
	// New root: a parent span would tie the event to the caller's device-identified trace.
	_, span := provider.Tracer(appEventTracerName).Start(context.Background(), e.Name,
		trace.WithNewRoot(), trace.WithAttributes(attrs...))
	span.End()
	return nil
}

// appEventResource omits the device ID and anything else that could single out a device.
func appEventResource(a Attributes) *resource.Resource {
	return resource.NewSchemaless(
		semconv.ServiceNameKey.String(appEventServiceName),
		semconv.ServiceVersionKey.String(a.AppVersion),
		semconv.DeploymentEnvironmentNameKey.String(deploymentEnvironment()),
		semconv.OSNameKey.String(a.OSName),
		semconv.GeoCountryISOCodeKey.String(a.GeoCountry),
		semconv.ClientPlatformKey.String(a.Platform),
	)
}

// setupAppEvents replaces any running pipeline, leaving none when the flag or OTEL endpoint is
// unset.
func setupAppEvents(attributes Attributes, cfg config.Config) {
	ctx, cancel := context.WithTimeout(context.Background(), appEventShutdownTimeout)
	defer cancel()
	if err := shutdownAppEvents(ctx); err != nil {
		slog.Warn("Failed to shutdown app event pipeline", "error", err)
	}

	if !cfg.Features[appEventsFeature] || cfg.OTEL.Endpoint == "" {
		slog.Debug("App events disabled or no otel endpoint, skipping app event initialization")
		return
	}

	provider, _, err := newTracerProvider(ctx, appEventResource(attributes), cfg.OTEL, sdktrace.AlwaysSample())
	if err != nil {
		slog.Error("Failed to initialize app events", "error", err)
		return
	}
	appEventProvider.Store(provider)
	slog.Info("App events initialized")
}

func shutdownAppEvents(ctx context.Context) error {
	if provider := appEventProvider.Swap(nil); provider != nil {
		return provider.Shutdown(ctx)
	}
	return nil
}
