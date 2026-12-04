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

// Gates app events, which ignore telemetry consent and otel.traces.
const appEventsFeature = "otel.purchase_events"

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

// UpdateAppEvents applies cfg to the app event pipeline without touching the rest of telemetry.
func UpdateAppEvents(cfg config.Config) {
	initMutex.Lock()
	defer initMutex.Unlock()
	setupAppEvents(cfg)
}

// setupAppEvents keeps the running pipeline while flag, country and OTEL are unchanged; a failed
// rebuild leaves none.
func setupAppEvents(cfg config.Config) {
	var next *sdktrace.TracerProvider
	if cfg.Features[appEventsFeature] && cfg.OTEL.Endpoint != "" {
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
		ctx, cancel := context.WithTimeout(context.Background(), appEventShutdownTimeout)
		defer cancel()
		provider, _, err := newTracerProvider(ctx, res, cfg.OTEL, sdktrace.AlwaysSample())
		if err != nil {
			slog.Error("Failed to initialize app events", "error", err)
		} else {
			next, appEventSource = provider, source
			slog.Info("App events initialized")
		}
	}
	// Swapped in before the old pipeline drains, so events recorded meanwhile aren't dropped.
	if err := shutdownAppEventProvider(appEventProvider.Swap(next)); err != nil {
		slog.Warn("Failed to shutdown app event pipeline", "error", err)
	}
}

func shutdownAppEvents() error {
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
