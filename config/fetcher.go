package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"time"

	C "github.com/getlantern/common"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/net/http/httpguts"

	"github.com/getlantern/glamour"
	"github.com/getlantern/kindling"
	"github.com/getlantern/lantern-box/protocol"

	"github.com/getlantern/radiance/account"
	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/env"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/internal/hostaccess"
	"github.com/getlantern/radiance/internal/proxylessprobe"
	"github.com/getlantern/radiance/log"
	"github.com/getlantern/radiance/traces"
)

const (
	tracerName = "github.com/getlantern/radiance/config"
	// Older clients advertise CapabilityOutboundEvaluation but can't replace
	// or withdraw a grant on a running tunnel.
	capabilityOutboundEvaluationPrivate = "outbound_evaluation_private_v1"
)

// configVersion identifies the last successfully parsed response for one account.
type configVersion struct {
	userID       int64
	etag         string
	lastModified time.Time
}

type fetchedConfig struct {
	configVersion
	raw              []byte
	retainEvaluation bool
}

// Fetcher retrieves the response body and metadata without interpreting the config.
type Fetcher interface {
	// A nil response changes nothing. A response with a nil body clears
	// the validators but retains the last good config.
	fetchConfig(ctx context.Context, preferred common.PreferredLocation, wgPublicKey string, previous configVersion) (*fetchedConfig, error)
}

// fetcher is responsible for fetching the configuration from the server.
type fetcher struct {
	locale     string
	baseURL    string
	apiClient  *account.Client
	httpClient *http.Client
	probes     *proxylessprobe.Store

	hasGlobalIPv6 func() bool
}

// newFetcher creates a new fetcher with the given http client.
func newFetcher(locale string, apiClient *account.Client, httpClient *http.Client) Fetcher {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: common.DefaultHTTPTimeout}
	}
	return &fetcher{
		locale:     locale,
		baseURL:    common.GetBaseURL(),
		apiClient:  apiClient,
		httpClient: httpClient,
		probes:     proxylessprobe.Default,

		hasGlobalIPv6: common.HasGlobalIPv6,
	}
}

func (f *fetcher) fetchConfig(ctx context.Context, preferred common.PreferredLocation, wgPublicKey string, previous configVersion) (*fetchedConfig, error) {
	ctx, span := otel.Tracer(tracerName).Start(ctx, "config_fetcher.fetchConfig")
	defer span.End()
	// If we don't have a user ID or token, create a new user.
	if err := f.ensureUser(ctx); err != nil {
		return nil, fmt.Errorf("error creating user: %w", err)
	}
	capabilities := []string{
		// We merge server-declared infra outbounds but keep them out of the selection groups.
		C.CapabilityNonSelectableOutbounds,
		// lantern-box's Unbounded outbound accepts a "tuning" option.
		C.CapabilityUnboundedTuning,
		// lantern-box v0.0.219+ outline outbound accepts the server's smart-dialer config.
		C.CapabilityOutlineSmartDialer,
		// lantern-box v0.0.240+ takes only obfuscated direct exits and accepts pool_allowlist.
		C.CapabilityUnboundedDirectExitObfs,
		// sing-box-minimal v1.14.2-lantern.4+ with the utls-metacubex fork honors ech.outer_server_name.
		C.CapabilityECHOuterServerName,
		// lantern-box v0.0.273+ has the glamour outbound, which servers dial
		// through by detour (servers.Server.Detours); the server assigns a
		// spec only up to the level this glamour build compiles.
		glamour.Capability,
		// Cloud only sends the GeoIP list to clients that guard it by mode and hostname.
		"cn_geoip_fallback_v1",
	}
	if !common.IsIOS() {
		capabilities = append(capabilities, C.CapabilityOutboundEvaluation, capabilityOutboundEvaluationPrivate,
			// The prober's HTTP/3 client doesn't fit iOS's network extension memory limit.
			C.CapabilityProxylessProbeGroups, C.CapabilityProxylessProbeControlNetwork,
			C.CapabilityProxylessProbeAddressHost, C.CapabilityProxylessProbeQUICStep)
	}
	if f.hasGlobalIPv6() {
		capabilities = append(capabilities, C.CapabilityIPv6)
	}
	userID := settings.GetInt64(settings.UserIDKey)
	if previous.userID != userID {
		previous = configVersion{}
	}
	confReq := C.ConfigRequest{
		SingboxVersion: singVersion(),
		Platform:       common.Platform,
		AppName:        common.Name,
		DeviceID:       settings.GetString(settings.DeviceIDKey),
		UserID:         fmt.Sprintf("%d", userID),
		ProToken:       settings.GetString(settings.TokenKey),
		WGPublicKey:    wgPublicKey,
		Backend:        C.SINGBOX,
		Locale:         f.locale,
		Protocols:      supportedProtocols(),
		Capabilities:   capabilities,
		// Kept until a response confirms the server received them.
		ProxylessProbeResults: f.probes.Results(time.Now()),
	}
	if preferred.Country != "" {
		confReq.PreferredLocation = &preferred
	}
	buf, err := json.Marshal(&confReq)
	if err != nil {
		return nil, fmt.Errorf("marshal config request: %w", err)
	}
	addPayloadToSpan(ctx, confReq)

	slog.Debug(
		"sending config request",
		"platform", confReq.Platform,
		"locale", confReq.Locale,
		"protocol_count", len(confReq.Protocols),
		"capability_count", len(confReq.Capabilities),
	)
	requestedAt := time.Now().UTC()
	body, headers, err := f.send(ctx, bytes.NewReader(buf), previous)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	f.probes.Delivered(confReq.ProxylessProbeResults)
	if userID != settings.GetInt64(settings.UserIDKey) || confReq.ProToken != settings.GetString(settings.TokenKey) {
		return nil, nil
	}
	noStore := httpguts.HeaderValuesContainsToken(headers.Values("Cache-Control"), "no-store")
	if body == nil && !noStore {
		return nil, nil
	}
	result := &fetchedConfig{
		configVersion:    configVersion{userID: userID},
		raw:              body,
		retainEvaluation: headers.Get("X-Lantern-Eval-Retain") == "1",
	}
	// Cloud marks live grants and pauses no-store. Their body alone isn't
	// sufficient to revalidate the state of the running VPN.
	if noStore {
		return result, nil
	}
	result.etag = headers.Get("ETag")
	result.lastModified, err = http.ParseTime(headers.Get("Last-Modified"))
	if err != nil {
		// Older servers don't send Last-Modified. Don't miss a change that
		// happened while the response was in flight.
		result.lastModified = requestedAt
	}
	return result, nil
}

func addPayloadToSpan(ctx context.Context, req C.ConfigRequest) {
	span := trace.SpanFromContext(ctx)
	// IDs, account tokens, device IDs, and WireGuard keys do not belong in
	// traces, even in abbreviated form. The remaining fields are enough to
	// diagnose client compatibility and request-shaping problems.
	req.UserID = ""
	req.ProToken = ""
	req.DeviceID = ""
	req.WGPublicKey = ""
	req.ProxylessProbeResults = nil

	b, _ := json.Marshal(req)
	span.SetAttributes(attribute.String("http.request.body", string(b)))
}

func (f *fetcher) ensureUser(ctx context.Context) error {
	ctx, span := otel.Tracer(tracerName).Start(ctx, "config_fetcher.ensureUser")
	defer span.End()
	if settings.GetInt64(settings.UserIDKey) == 0 || settings.GetString(settings.TokenKey) == "" {
		if f.apiClient == nil {
			slog.Error("API client is nil, cannot create new user")
			span.RecordError(errors.New("API client is nil"))
			return errors.New("API client is nil")
		}
		_, err := f.apiClient.NewUser(ctx)
		if err != nil {
			slog.Error("Failed to create new user", "error", err)
			span.RecordError(err)
			return fmt.Errorf("failed to create new user: %w", err)
		} else {
			slog.Info("Created new user")
		}
	}
	return nil
}

// send sends a request to the server with the given body and returns the response.
func (f *fetcher) send(ctx context.Context, body io.Reader, previous configVersion) ([]byte, http.Header, error) {
	ctx, span := otel.Tracer(tracerName).Start(ctx, "config_fetcher.send")
	defer span.End()
	req, err := common.NewRequestWithHeaders(ctx, http.MethodPost, f.baseURL+"/config-new", body)
	if err != nil {
		return nil, nil, fmt.Errorf("could not create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	// Mark this POST as idempotent so Kindling's raceTransport can try
	// another transport on a network error or 5xx. Otherwise one failing
	// fronting CDN can block the whole fetch. A retry is safe because
	// Cloud reuses a matching evaluation grant rather than issuing another.
	req.Header.Set(kindling.IdempotentHeader, "1")

	if val := env.GetString(env.Country); val != "" {
		slog.Info("Setting x-lantern-client-country header", "country", val)
		req.Header.Set("x-lantern-client-country", val)
	}
	if val := settings.GetString(settings.FeatureOverridesKey); val != "" {
		slog.Info("Setting X-Lantern-Feature-Override header", "features", val)
		req.Header.Set("X-Lantern-Feature-Override", val)
	}

	// The first fetch has no validators, so it requests the full config.
	if !previous.lastModified.IsZero() {
		req.Header.Set("If-Modified-Since", previous.lastModified.UTC().Format(http.TimeFormat))
	}
	if previous.etag != "" {
		req.Header.Set("If-None-Match", previous.etag)
	}

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, nil, traces.RecordError(ctx, fmt.Errorf("could not send request: %w", err))
	}
	defer resp.Body.Close()

	// Note that Go's HTTP library should automatically have decompressed the response here.
	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, traces.RecordError(ctx, fmt.Errorf("could not read response body: %w", err))
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
		slog.Log(ctx, log.LevelTrace, "received config", "bytes", len(buf))
		return buf, resp.Header, nil
	case http.StatusNotModified:
		slog.Debug("Config is not modified")
		return nil, resp.Header, nil
	case http.StatusNoContent:
		return nil, resp.Header, nil
	default:
		return nil, nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
}

// singVersion returns the version of the sing-box module.
func singVersion() string {
	// First look for the sagernet/sing-box module version, and if it's not found, look for the getlantern/sing-box module version.
	singVersion, err := moduleVersion("github.com/sagernet/sing-box", "github.com/getlantern/sing-box")
	if err != nil {
		singVersion = "unknown"
	}
	slog.Debug("sing-box version", "version", singVersion)
	return singVersion
}

func moduleVersion(modulePath ...string) (string, error) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", fmt.Errorf("could not read build info")
	}

	for _, mod := range info.Deps {
		if slices.Contains(modulePath, mod.Path) {
			return mod.Version, nil
		}
	}

	return "", fmt.Errorf("module %s not found", modulePath)
}

func supportedProtocols() []string {
	return slices.DeleteFunc(slices.Clone(protocol.SupportedProtocols()), func(p string) bool {
		return !hostaccess.TypeAllowed(p)
	})
}
