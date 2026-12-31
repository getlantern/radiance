//go:build !novpn

package vpn

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	sbox "github.com/sagernet/sing-box"
	A "github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/protocol/block"
	tun "github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"

	"github.com/getlantern/radiance/common"
)

func TestBaseRoutingRulesForeignSource(t *testing.T) {
	rules := baseRoutingRules()
	if common.IsWindows() {
		require.NotEmpty(t, rules)
		assert.Equal(t, tunForeignSourceRule(), rules[0], "the foreign-source rule must precede sniffing and DNS hijacking")
		return
	}
	for _, rule := range rules {
		assert.NotEqual(t, tunForeignSourceRule(), rule, "the foreign-source rule is Windows-only")
	}
}

func TestBuildOptionsForeignSourceDNS(t *testing.T) {
	options, _ := testBoxOptions(t)
	opts, _, err := buildOptions(BoxOptions{BasePath: t.TempDir(), Options: options})
	require.NoError(t, err)
	if common.IsWindows() {
		require.NotEmpty(t, opts.DNS.Rules)
		assert.Equal(t, tunForeignSourceDNSRule(), opts.DNS.Rules[0], "the foreign-source DNS rule must precede every DNS rule")
		return
	}
	for _, rule := range opts.DNS.Rules {
		assert.NotEqual(t, tunForeignSourceDNSRule(), rule, "the foreign-source DNS rule is Windows-only")
	}
}

func TestTunForeignSourceDNSRule(t *testing.T) {
	noError := O.DNSRCode(dns.RcodeSuccess)
	instance, err := sbox.New(sbox.Options{Context: box.Context(context.Background()), Options: O.Options{
		Log: &O.LogOptions{Disabled: true},
		DNS: &O.DNSOptions{RawDNSOptions: O.RawDNSOptions{Rules: []O.DNSRule{
			tunForeignSourceDNSRule(),
			{Type: C.RuleTypeDefault, DefaultOptions: O.DefaultDNSRule{
				RawDefaultDNSRule: O.RawDefaultDNSRule{QueryType: []O.DNSQueryType{O.DNSQueryType(dns.TypeA)}},
				DNSRuleAction: O.DNSRuleAction{
					Action:            C.RuleActionTypePredefined,
					PredefinedOptions: O.DNSRouteActionPredefined{Rcode: &noError},
				},
			}},
		}}},
	}})
	require.NoError(t, err)
	require.NoError(t, instance.Start())
	t.Cleanup(func() { instance.Close() })

	tests := []struct {
		name    string
		inbound string
		source  string
		want    int
	}{
		{"physical IPv4 source", inboundTag, "192.168.3.24:137", dns.RcodeRefused},
		{"physical IPv6 source", inboundTag, "[240e:38a::1]:5353", dns.RcodeRefused},
		{"TUN IPv4 source", inboundTag, "10.10.1.1:50079", dns.RcodeSuccess},
		{"TUN IPv6 source", inboundTag, "[fdfe:dcba:9876::1]:50080", dns.RcodeSuccess},
		{"other inbound", tunnelProxyInboundTag, "192.168.3.24:137", dns.RcodeSuccess},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := new(dns.Msg)
			query.SetQuestion("example.com.", dns.TypeA)
			payload, err := query.Pack()
			require.NoError(t, err)
			replies := make(dnsReplyRecorder, 1)
			instance.Router().HijackDNSPacket(t.Context(), payload, replies, A.InboundContext{
				Inbound:     tt.inbound,
				InboundType: C.TypeTun,
				Network:     N.NetworkUDP,
				Protocol:    C.ProtocolDNS,
				Source:      M.ParseSocksaddr(tt.source),
				Destination: M.ParseSocksaddr("10.10.1.2:53"),
			})
			select {
			case reply := <-replies:
				assert.Equal(t, dns.RcodeToString[tt.want], dns.RcodeToString[reply.Rcode])
			case <-time.After(5 * time.Second):
				t.Fatal("no DNS reply")
			}
		})
	}
}

// dnsReplyRecorder is a packet writer that decodes each DNS reply written to it.
type dnsReplyRecorder chan *dns.Msg

func (r dnsReplyRecorder) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	defer buffer.Release()
	var reply dns.Msg
	if err := reply.Unpack(buffer.Bytes()); err != nil {
		return err
	}
	r <- &reply
	return nil
}

// outboundRecorder records the outbound each routed connection matched.
type outboundRecorder struct {
	mu   sync.Mutex
	tags map[string]string
}

func (r *outboundRecorder) RoutedConnection(_ context.Context, conn net.Conn, metadata A.InboundContext, _ A.Rule, outbound A.Outbound) net.Conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tags[metadata.Source.String()] = outbound.Tag()
	return conn
}

func (r *outboundRecorder) RoutedPacketConnection(_ context.Context, conn N.PacketConn, _ A.InboundContext, _ A.Rule, _ A.Outbound) N.PacketConn {
	return conn
}

func (r *outboundRecorder) RoutedFlow(context.Context, A.InboundContext, A.Rule, A.Outbound) tun.FlowTracker {
	return nil
}

func (r *outboundRecorder) tag(source M.Socksaddr) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tags[source.String()]
}

func TestTunForeignSourceRuleRouting(t *testing.T) {
	const allowedTag = "allowed"
	options := O.Options{
		Log: &O.LogOptions{Disabled: true},
		Outbounds: []O.Outbound{
			{Type: C.TypeBlock, Tag: blockOutboundTag, Options: &O.StubOptions{}},
			{Type: C.TypeBlock, Tag: allowedTag, Options: &O.StubOptions{}},
		},
		Route: &O.RouteOptions{Rules: []O.Rule{
			tunForeignSourceRule(),
			{Type: C.RuleTypeDefault, DefaultOptions: O.DefaultRule{RuleAction: O.RuleAction{
				Action:       C.RuleActionTypeRoute,
				RouteOptions: O.RouteActionOptions{Outbound: allowedTag},
			}}},
		}},
		Experimental: &O.ExperimentalOptions{
			CacheFile: &O.CacheFileOptions{Enabled: true, Path: filepath.Join(t.TempDir(), "cache.db")},
		},
	}
	tn := &tunnel{dataPath: t.TempDir(), initialMode: AutoSelectTag}
	t.Cleanup(func() { assert.NoError(t, tn.close()) })
	require.NoError(t, tn.init(t.Context(), options, nil))
	require.NoError(t, tn.boxInstance.Start())

	recorder := &outboundRecorder{tags: make(map[string]string)}
	var reported []M.Socksaddr
	tracker := &selfCaptureDiagnostics{
		now:    time.Now,
		report: func(metadata A.InboundContext, _ int) { reported = append(reported, metadata.Source) },
	}
	tn.boxInstance.Router().AppendTracker(recorder)
	tn.boxInstance.Router().AppendTracker(tracker)

	tests := []struct {
		name    string
		inbound string
		source  string
		want    string
	}{
		{"physical IPv4 source", inboundTag, "192.168.3.24:56765", blockOutboundTag},
		{"physical IPv6 source", inboundTag, "[240e:38a::1]:7928", blockOutboundTag},
		{"TUN IPv4 source", inboundTag, "10.10.1.1:50079", allowedTag},
		{"TUN IPv6 source", inboundTag, "[fdfe:dcba:9876::1]:50080", allowedTag},
		{"other inbound", tunnelProxyInboundTag, "192.168.3.24:56766", allowedTag},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, server := net.Pipe()
			t.Cleanup(func() { client.Close() })
			source := M.ParseSocksaddr(tt.source)
			closed := make(chan struct{})
			tn.boxInstance.Router().RouteConnectionEx(t.Context(), server, A.InboundContext{
				Inbound:     tt.inbound,
				InboundType: C.TypeTun,
				Network:     N.NetworkTCP,
				Source:      source,
				Destination: M.ParseSocksaddr("203.0.113.7:443"),
			}, func(error) { close(closed) })
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("connection was not closed")
			}
			assert.Equal(t, tt.want, recorder.tag(source))
		})
	}
	assert.Equal(t, []M.Socksaddr{M.ParseSocksaddr("192.168.3.24:56765")}, reported,
		"only the first foreign source is reported within the interval")
	assert.Equal(t, 2, tracker.total)
}

func TestSelfCaptureDiagnosticsRateLimit(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var blocked []int
	tracker := &selfCaptureDiagnostics{
		now:    func() time.Time { return now },
		report: func(_ A.InboundContext, n int) { blocked = append(blocked, n) },
	}
	blockOutbound, err := block.New(t.Context(), nil, nil, blockOutboundTag, O.StubOptions{})
	require.NoError(t, err)
	otherOutbound, err := block.New(t.Context(), nil, nil, "other", O.StubOptions{})
	require.NoError(t, err)
	foreign := A.InboundContext{Inbound: inboundTag, Source: M.ParseSocksaddr("192.168.3.24:1")}

	tracker.observe(foreign, otherOutbound)
	assert.False(t, tracker.blocked(), "nothing blocked yet")
	tracker.observe(foreign, blockOutbound)
	assert.True(t, tracker.blocked())
	tracker.observe(foreign, blockOutbound)
	tracker.observe(A.InboundContext{Inbound: inboundTag, Source: M.ParseSocksaddr("10.10.1.1:1")}, blockOutbound)
	tracker.observe(A.InboundContext{Inbound: tunnelProxyInboundTag, Source: M.ParseSocksaddr("192.168.3.24:2")}, blockOutbound)
	tracker.observe(foreign, otherOutbound)
	tracker.observe(foreign, nil)
	assert.Equal(t, []int{1}, blocked, "the first blocked foreign flow is reported at once")

	now = now.Add(selfCaptureReportInterval - time.Second)
	tracker.observe(foreign, blockOutbound)
	assert.Equal(t, []int{1}, blocked, "flows within the interval wait for the next report")

	now = now.Add(time.Second)
	tracker.observe(foreign, blockOutbound)
	assert.Equal(t, []int{1, 3}, blocked, "the next report counts every flow since the last")
	assert.Equal(t, 4, tracker.total)
	assert.Zero(t, tracker.pending)
	assert.NoError(t, tracker.Close())
}

// lockedBuffer is a bytes.Buffer safe for the report and the snapshot goroutine
// it starts to write concurrently.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestReportSelfCapture(t *testing.T) {
	var out lockedBuffer
	logger := slog.New(slog.NewTextHandler(&out, nil))

	report := func(source string) string {
		start := len(out.String())
		reportSelfCapture(logger, nil, A.InboundContext{
			Network:     N.NetworkTCP,
			Source:      M.ParseSocksaddr(source),
			Destination: M.ParseSocksaddr("203.0.113.7:443"),
		}, 3)
		for line := range strings.Lines(out.String()[start:]) {
			if strings.Contains(line, "blocked a connection") {
				return line
			}
		}
		return ""
	}

	local := report("127.0.0.1:9")
	assert.Contains(t, local, "blocked a connection from a source outside the TUN")
	assert.Contains(t, local, "network=tcp destination_port=443 blocked=3 owner=unknown")
	assert.Contains(t, local, "source_interface_index=")
	assert.NotContains(t, local, "203.0.113.7")

	notLocal := report("192.0.2.1:9")
	assert.Contains(t, notLocal, "source_interface=none")
	assert.NotContains(t, notLocal, "192.0.2.1")
}

func TestSnapshotPrefix(t *testing.T) {
	for prefix, want := range map[string]string{
		"0.0.0.0/0":         "0.0.0.0/0",
		"128.0.0.0/1":       "128.0.0.0/1",
		"10.0.0.0/8":        "10.0.0.0/8",
		"10.10.1.0/30":      "10.10.1.0/30",
		"192.168.3.0/24":    "192.168.3.0/24",
		"203.0.113.0/24":    "[ipv4]/24",
		"104.105.95.182/32": "[ipv4]/32",
		"::/0":              "::/0",
		"240e:38a::/64":     "[ipv6]/64",
	} {
		assert.Equal(t, want, snapshotPrefix(netip.MustParsePrefix(prefix)), prefix)
	}
}
