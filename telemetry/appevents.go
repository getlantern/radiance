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

// The only switch for app events: they ignore the telemetry consent setting and the otel.traces
// feature.
// TODO: replace with the getlantern/common constant once the flag exists there; this name is a
// placeholder that no served config sets, so app events stay off until then.
const appEventsFeature = "otel.purchase_events"

var (
	// No digits, so a name can't carry a numeric ID.
	appEventNamePattern = regexp.MustCompile(`^[a-z][a-z_]*(\.[a-z][a-z_]*)*$`)

	// appEventProvider is nil while app events are disabled.
	appEventProvider atomic.Pointer[sdktrace.TracerProvider]
)

// ErrInvalidAppEvent means an [AppEvent] was rejected for its name; sending the same event again
// fails the same way.
var ErrInvalidAppEvent = errors.New("invalid app event")

// AppEvent is one step a user took in the client UI, such as viewing the paywall.
//
// Name is lowercase dotted words without digits, e.g. "funnel.plan_selected", of at most 64
// bytes. Attributes are exported as the client sent them, so the client must send only values
// many users share.
type AppEvent struct {
	Name       string            `json:"name"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

func (e AppEvent) spanAttributes() ([]attribute.KeyValue, error) {
	if len(e.Name) > appEventNameMaxLen || !appEventNamePattern.MatchString(e.Name) {
		return nil, fmt.Errorf("%w: malformed name", ErrInvalidAppEvent)
	}
	attrs := make([]attribute.KeyValue, 0, len(e.Attributes))
	for k, v := range e.Attributes {
		attrs = append(attrs, attribute.String(k, v))
	}
	return attrs, nil
}

// RecordAppEvent exports e, whatever the trace sample rate, as the root span of its own trace
// through a separate pipeline whose resource omits the device ID. While the config leaves app
// events off it drops e unvalidated and returns nil; otherwise it returns an error
// wrapping [ErrInvalidAppEvent] for a malformed e. It never waits on the network.
func RecordAppEvent(e AppEvent) error {
	provider := appEventProvider.Load()
	if provider == nil {
		return nil
	}
	attrs, err := e.spanAttributes()
	if err != nil {
		return err
	}
	// A new root on a background context: a parent span would tie the event to the
	// device-identified trace of whatever called this.
	_, span := provider.Tracer(appEventTracerName).Start(context.Background(), e.Name,
		trace.WithNewRoot(), trace.WithAttributes(attrs...))
	span.End()
	return nil
}

// appEventResource leaves out the device ID and anything else that could single out a device.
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

// setupAppEvents starts the app event pipeline when its feature flag is on. When the flag is off
// it shuts down a running pipeline and sets nothing up, so later events are dropped.
func setupAppEvents(attributes Attributes, cfg config.Config) {
	ctx, cancel := context.WithTimeout(context.Background(), appEventShutdownTimeout)
	defer cancel()
	if err := shutdownAppEvents(ctx); err != nil {
		slog.Warn("Failed to shutdown app event pipeline", "error", err)
	}

	val, ok := cfg.Features[appEventsFeature]
	appEventsEnabled := ok && val
	if !appEventsEnabled || cfg.OTEL.Endpoint == "" {
		slog.Debug("App events disabled or no otel endpoint, skipping app event initialization")
		return
	}

	// Always sampled: an event is exported whatever the trace sample rate.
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
