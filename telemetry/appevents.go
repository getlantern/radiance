package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"runtime"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/getlantern/common"
	semconv "github.com/getlantern/semconv"

	rcommon "github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/config"
)

const (
	appEventServiceName     = "lantern-client"
	appEventTracerName      = "github.com/getlantern/lantern"
	appEventNameMaxLen      = 64
	appEventShutdownTimeout = 5 * time.Second
)

// AppEventsFeature is the config feature flag that, with an OTEL endpoint, enables app events
// regardless of telemetry consent and otel.traces.
const AppEventsFeature = "otel.purchase_events"

var (
	// No digits, so a name can't carry a numeric ID.
	appEventNamePattern = regexp.MustCompile(`^[a-z][a-z_]*(\.[a-z][a-z_]*)*$`)

	// Nil while app events are off.
	appEventProvider atomic.Pointer[sdktrace.TracerProvider]

	// What the running pipeline was built from. Guarded by initMutex.
	appEventSource appEventSettings
)

type appEventSettings struct {
	country string
	otel    common.OTEL
}

// ErrInvalidAppEvent means an [AppEvent] has a malformed name; a retry fails the same way.
var ErrInvalidAppEvent = errors.New("invalid app event")

// AppEvent is one step a user took in the client UI, such as viewing the paywall.
//
// Name is dotted lowercase words (letters and _), at most 64 bytes. Attributes are exported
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
	// Rounded so an event can't be matched by time to the device-identified spans of the same flow.
	ts := time.Now().Truncate(time.Minute)
	// New root: a parent span would tie the event to the caller's device-identified trace.
	_, span := provider.Tracer(appEventTracerName).Start(context.Background(), e.Name,
		trace.WithNewRoot(), trace.WithTimestamp(ts), trace.WithAttributes(attrs...))
	span.End(trace.WithTimestamp(ts))
	return nil
}

// AppEventsRunning reports whether the app event pipeline is running.
func AppEventsRunning() bool {
	return appEventProvider.Load() != nil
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

// SetupAppEvents starts the app event pipeline for cfg without checking [AppEventsFeature] or
// cfg's endpoint. It keeps the running pipeline while cfg's country and OTEL settings are
// unchanged; a failed rebuild leaves none.
func SetupAppEvents(cfg config.Config) {
	initMutex.Lock()
	defer initMutex.Unlock()
	source := appEventSettings{country: cfg.Country, otel: cfg.OTEL}
	if appEventProvider.Load() != nil && reflect.DeepEqual(source, appEventSource) {
		return
	}
	res := appEventResource(Attributes{
		AppVersion: rcommon.GetVersion(),
		Platform:   rcommon.Platform,
		OSName:     runtime.GOOS,
		GeoCountry: cfg.Country,
	})
	next, _, err := newTracerProvider(context.Background(), res, cfg.OTEL, sdktrace.AlwaysSample())
	if err != nil {
		slog.Error("Failed to initialize app events", "error", err)
		next = nil
	} else {
		appEventSource = source
		slog.Info("App events initialized")
	}
	// Swapped in before the old pipeline drains, so events recorded meanwhile aren't dropped.
	if err := shutdownAppEventProvider(appEventProvider.Swap(next)); err != nil {
		slog.Warn("Failed to shutdown app event pipeline", "error", err)
	}
}

// StopAppEvents flushes and stops the app event pipeline, giving the flush at most 5 seconds.
// It blocks while any other telemetry setup or teardown is in progress.
func StopAppEvents() error {
	initMutex.Lock()
	defer initMutex.Unlock()
	return shutdownAppEventProvider(appEventProvider.Swap(nil))
}

func shutdownAppEventProvider(provider *sdktrace.TracerProvider) error {
	if provider == nil {
		return nil
	}
	// Not a caller's context: Shutdown gives up on an expired one and can't be retried, which
	// would leave the exporter running.
	ctx, cancel := context.WithTimeout(context.Background(), appEventShutdownTimeout)
	defer cancel()
	return provider.Shutdown(ctx)
}
