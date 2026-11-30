//go:build android && !novpn

package vpn

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/bypass"
	"github.com/getlantern/radiance/internal/localproxy"
)

// The emulator driver runs one fixture per Android profile. Each process has
// its own app UID, data directory and published endpoints, and shares loopback.
func TestAndroidPrivateSpaceFixture(t *testing.T) {
	profile := os.Getenv("LANTERN_FIXTURE_PROFILE")
	if profile == "" {
		t.Skip("requires the Android Private Space emulator driver")
	}
	dir := os.Getenv("LANTERN_FIXTURE_DIR")
	require.Contains(t, []string{"owner", "private"}, profile)
	require.True(t, filepath.IsAbs(dir))
	require.True(t, localproxy.InstanceScoped)
	require.Equal(t, localproxy.Endpoints{}, localproxy.Current())

	if os.Getenv("LANTERN_FIXTURE_RESERVE") == "1" {
		for _, addr := range []string{"127.0.0.1:14985", "127.0.0.1:14986"} {
			ln, err := net.Listen("tcp4", addr)
			require.NoError(t, err)
			t.Cleanup(func() { ln.Close() })
		}
	}

	marker := func(route string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, profile+"/"+route)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	direct := marker("direct")
	selected := marker("tunnel").Listener.Addr().(*net.TCPAddr).AddrPort()
	fallback := O.Rule{Type: C.RuleTypeDefault, DefaultOptions: O.DefaultRule{
		RuleAction: O.RuleAction{Action: C.RuleActionTypeRoute, RouteOptions: O.RouteActionOptions{
			Outbound: "direct", RawRouteOptionsActionOptions: O.RawRouteOptionsActionOptions{OverridePort: selected.Port()},
		}},
	}}
	// Use the production Android inbounds, omitting the TUN device. Each
	// selected route has a profile-specific destination to expose cross-wiring.
	tun := startLocalProxyBox(t, baseInbounds()[1:], append(bypassRoutingRules(), fallback))
	require.NoError(t, tun.localProxiesStarted(localproxy.InstanceScoped))
	endpoints := localproxy.Current()
	for _, addr := range []netip.AddrPort{endpoints.Bypass, endpoints.Tunnel} {
		require.Equal(t, netip.MustParseAddr("127.0.0.1"), addr.Addr())
		require.NotZero(t, addr.Port())
		require.NotContains(t, []uint16{14985, 14986}, addr.Port())
	}

	request := func(transport *http.Transport, route string) {
		t.Helper()
		transport.DisableKeepAlives = true
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		resp, err := client.Get(direct.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, profile+"/"+route, string(body))
	}
	via := func(addr netip.AddrPort) *http.Transport {
		return &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: addr.String()})}
	}
	probe := func() {
		t.Helper()
		require.Equal(t, endpoints, localproxy.Current())
		request(via(endpoints.Bypass), "direct")
		request(via(endpoints.Tunnel), "tunnel")
		request(&http.Transport{DialContext: bypass.DialContext}, "direct")
	}
	probe()
	ready := filepath.Join(dir, "ready")
	state := fmt.Sprintf("%d %d %d\n", os.Getuid(), endpoints.Bypass.Port(), endpoints.Tunnel.Port())
	require.NoError(t, os.WriteFile(ready+".tmp", []byte(state), 0600))
	require.NoError(t, os.Rename(ready+".tmp", ready))

	signaled := func(name string) bool {
		t.Helper()
		_, err := os.Stat(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	deadline := time.After(3 * time.Minute)
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for the emulator driver")
		case <-ticker.C:
			for _, phase := range []string{"concurrent", "survived"} {
				if signaled(phase) && !signaled(phase+".ok") {
					probe()
					require.NoError(t, os.WriteFile(filepath.Join(dir, phase+".ok"), []byte("ok"), 0600))
				}
			}
			if signaled("stop") {
				require.NoError(t, tun.close())
				require.Equal(t, localproxy.Endpoints{}, localproxy.Current())
				return
			}
		}
	}
}
