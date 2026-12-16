package hostaccess

import (
	"context"
	"fmt"
	"runtime"
	"testing"

	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/experimental/libbox"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
)

func newCheckedBox(t *testing.T, options option.Options) (*sbox.Box, context.Context, error) {
	t.Helper()
	ctx := Context(context.Background())
	options.Log = &option.LogOptions{Disabled: true}
	instance, err := sbox.New(sbox.Options{Context: ctx, Options: options})
	if err == nil {
		t.Cleanup(func() { instance.Close() })
	}
	return instance, ctx, err
}

func TestContextDeniesConfiguredOptions(t *testing.T) {
	denied := map[string]option.Options{
		"outbound": {Outbounds: []option.Outbound{{Type: C.TypeTor, Tag: "tor", Options: &option.TorOutboundOptions{}}}},
		"endpoint": {Endpoints: []option.Endpoint{{Type: C.TypeOpenVPNClient, Tag: "ovpn", Options: &option.OpenVPNClientEndpointOptions{}}}},
		"dns server": {DNS: &option.DNSOptions{RawDNSOptions: option.RawDNSOptions{
			Servers: []option.DNSServerOptions{{Type: C.DNSTypeOpenVPN, Tag: "ovpn-dns"}},
		}}},
		"service": {Services: []option.Service{{Type: C.TypeSSMAPI, Tag: "ssm", Options: &option.SSMAPIServiceOptions{}}}},
		"certificate provider": {CertificateProviders: []option.CertificateProvider{{
			Type: C.TypeCloudflareOriginCA, Tag: "origin-ca", Options: &option.CloudflareOriginCACertificateProviderOptions{},
		}}},
	}
	for name, options := range denied {
		_, _, err := newCheckedBox(t, options)
		assert.ErrorIs(t, err, ErrDenied, name)
	}
}

func TestContextDeniesRuntimeCreate(t *testing.T) {
	instance, ctx, err := newCheckedBox(t, option.Options{})
	require.NoError(t, err)
	logger := log.NewNOPFactory().NewLogger("test")

	err = instance.Outbound().Create(ctx, instance.Router(), logger, "tor", C.TypeTor, &option.TorOutboundOptions{})
	assert.ErrorIs(t, err, ErrDenied)
	err = instance.Endpoint().Create(ctx, instance.Router(), logger, "ovpn", C.TypeOpenVPNClient, &option.OpenVPNClientEndpointOptions{})
	assert.ErrorIs(t, err, ErrDenied)

	_, err = service.FromContext[adapter.CertificateProviderRegistry](ctx).Create(ctx, logger, "", C.TypeACME, &option.ACMECertificateProviderOptions{})
	assert.ErrorIs(t, err, ErrDenied, "inline certificate providers are created through the registry")

	require.NoError(t, instance.Outbound().Create(ctx, instance.Router(), logger, "direct", C.TypeDirect, &option.DirectOutboundOptions{}))
	_, found := instance.Outbound().Outbound("direct")
	assert.True(t, found)
}

func TestContextWrapsOnce(t *testing.T) {
	ctx := Context(Context(context.Background()))
	r, ok := service.FromContext[adapter.OutboundRegistry](ctx).(outboundRegistry)
	require.True(t, ok)
	_, nested := common.Cast[outboundRegistry](r.OutboundRegistry)
	assert.False(t, nested)
}

type stubLocalDNSTransport struct{}

func (stubLocalDNSTransport) Raw() bool                                            { return true }
func (stubLocalDNSTransport) Lookup(*libbox.ExchangeContext, string, string) error { return nil }
func (stubLocalDNSTransport) Exchange(*libbox.ExchangeContext, []byte) error       { return nil }

type stubPlatform struct{}

func (stubPlatform) LocalDNSTransport() libbox.LocalDNSTransport { return stubLocalDNSTransport{} }

func TestContextWithDNSTransport(t *testing.T) {
	ctx := ContextWithDNSTransport(context.Background(), stubPlatform{})
	registry := service.FromContext[adapter.DNSTransportRegistry](ctx)
	_, wrapped := registry.(dnsTransportRegistry)
	require.True(t, wrapped)
	logger := log.NewNOPFactory().NewLogger("test")

	transport, err := registry.CreateDNSTransport(ctx, logger, "system", C.DNSTypeLocal, &option.LocalDNSServerOptions{})
	require.NoError(t, err)
	assert.Equal(t, "*libbox.platformTransport", fmt.Sprintf("%T", transport))

	_, err = registry.CreateDNSTransport(ctx, logger, "ovpn-dns", C.DNSTypeOpenVPN, &option.OpenVPNDNSServerOptions{})
	assert.ErrorIs(t, err, ErrDenied)
}

type recordingOutboundRegistry struct {
	adapter.OutboundRegistry
	options any
}

func (r *recordingOutboundRegistry) CreateOutbound(_ context.Context, _ adapter.Router, _ log.ContextLogger, _, _ string, options any) (adapter.Outbound, error) {
	r.options = options
	return nil, nil
}

type recordingEndpointRegistry struct {
	adapter.EndpointRegistry
	options any
}

func (r *recordingEndpointRegistry) Create(_ context.Context, _ adapter.Router, _ log.ContextLogger, _, _ string, options any) (adapter.Endpoint, error) {
	r.options = options
	return nil, nil
}

func TestRegistriesVerifyTLS(t *testing.T) {
	insecure := func() *option.OutboundTLSOptions {
		return &option.OutboundTLSOptions{Enabled: true, ServerName: "example.com", Insecure: true}
	}
	logger := log.NewNOPFactory().NewLogger("test")

	outbounds := &recordingOutboundRegistry{}
	trojan := &option.TrojanOutboundOptions{OutboundTLSOptionsContainer: option.OutboundTLSOptionsContainer{TLS: insecure()}}
	_, err := outboundRegistry{outbounds}.CreateOutbound(context.Background(), nil, logger, "trojan", C.TypeTrojan, trojan)
	require.NoError(t, err)
	created, ok := outbounds.options.(*option.TrojanOutboundOptions)
	require.True(t, ok)
	assert.False(t, created.TLS.Insecure)
	assert.True(t, trojan.TLS.Insecure, "the caller's options are left alone")

	endpoints := &recordingEndpointRegistry{}
	_, err = endpointRegistry{endpoints}.Create(context.Background(), nil, logger, "trojan", C.TypeTrojan, &option.TrojanOutboundOptions{
		OutboundTLSOptionsContainer: option.OutboundTLSOptionsContainer{TLS: insecure()},
	})
	require.NoError(t, err)
	created, ok = endpoints.options.(*option.TrojanOutboundOptions)
	require.True(t, ok)
	assert.False(t, created.TLS.Insecure)
}

type recordingServiceRegistry struct {
	adapter.ServiceRegistry
	options any
}

func (r *recordingServiceRegistry) Create(_ context.Context, _ log.ContextLogger, _, _ string, options any) (adapter.Service, error) {
	r.options = options
	return nil, nil
}

func TestServiceRegistrySetsEvalStatePath(t *testing.T) {
	logger := log.NewNOPFactory().NewLogger("test")
	fromServer := &lbO.OutboundEvalServiceOptions{Token: "token"}
	if runtime.GOOS == "ios" {
		services := &recordingServiceRegistry{}
		_, err := serviceRegistry{services}.Create(context.Background(), logger, "eval", lbC.TypeOutboundEval, fromServer)
		require.ErrorIs(t, err, ErrDenied)
		require.Nil(t, services.options)
		return
	}
	statePath := func(ctx context.Context) string {
		t.Helper()
		services := &recordingServiceRegistry{}
		_, err := serviceRegistry{services}.Create(ctx, logger, "eval", lbC.TypeOutboundEval, fromServer)
		require.NoError(t, err)
		created, ok := services.options.(*lbO.OutboundEvalServiceOptions)
		require.True(t, ok)
		assert.Equal(t, "token", created.Token)
		return created.StatePath
	}

	assert.Empty(t, statePath(context.Background()), "a box whose context names no path keeps no state")
	assert.Equal(t, "/data/eval-state", statePath(WithEvalStatePath(context.Background(), "/data/eval-state")))
	assert.Empty(t, fromServer.StatePath, "the caller's options are left alone")
}
