package vpn

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getlantern/radiance/common/env"
	"github.com/getlantern/radiance/peer"
	"github.com/getlantern/samizdat"
	"github.com/sagernet/sing-box/experimental/libbox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// monitorPlatform is a platform whose default interface monitor takes one listener, as
// Android's does.
type monitorPlatform struct {
	libbox.PlatformInterface

	mu       sync.Mutex
	listener libbox.InterfaceUpdateListener
	starts   int
	closes   int
	startErr error
}

func (p *monitorPlatform) StartDefaultInterfaceMonitor(l libbox.InterfaceUpdateListener) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts++
	if p.startErr != nil {
		return p.startErr
	}
	p.listener = l
	return nil
}

func (p *monitorPlatform) CloseDefaultInterfaceMonitor(libbox.InterfaceUpdateListener) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closes++
	p.listener = nil
	return nil
}

func (p *monitorPlatform) update(name string, index int32) {
	p.mu.Lock()
	l := p.listener
	p.mu.Unlock()
	if l != nil {
		l.UpdateDefaultInterface(name, index, false, false)
	}
}

func (p *monitorPlatform) counts() (starts, closes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts, p.closes
}

type recordingListener struct {
	mu      sync.Mutex
	updates []string
	paths   []string
	// onUpdate, if set, runs on each update, outside mu.
	onUpdate func()
}

func (l *recordingListener) UpdateDefaultInterface(name string, _ int32, _, _ bool) {
	l.mu.Lock()
	l.updates = append(l.updates, name)
	l.mu.Unlock()
	if l.onUpdate != nil {
		l.onUpdate()
	}
}

func (l *recordingListener) UpdateNetworkPath(path string) {
	l.mu.Lock()
	l.paths = append(l.paths, path)
	l.mu.Unlock()
}

func (l *recordingListener) got() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.updates...)
}

func TestSharedPlatformNil(t *testing.T) {
	assert.Nil(t, newSharedPlatform(nil))
	var p PlatformInterface
	assert.Nil(t, NewVPNClient(t.TempDir(), nil, p).BoxPlatform())
}

func TestSharedPlatformFansOut(t *testing.T) {
	under := &monitorPlatform{}
	s := newSharedPlatform(under)
	a, b := &recordingListener{}, &recordingListener{}

	require.NoError(t, s.StartDefaultInterfaceMonitor(a))
	under.update("wlan0", 1)
	require.NoError(t, s.StartDefaultInterfaceMonitor(b))
	starts, _ := under.counts()
	assert.Equal(t, 1, starts, "the platform's monitor starts once")
	assert.Equal(t, []string{"wlan0"}, b.got(), "a late listener gets the latest update")

	under.update("rmnet0", 2)
	assert.Equal(t, []string{"wlan0", "rmnet0"}, a.got())
	assert.Equal(t, []string{"wlan0", "rmnet0"}, b.got())

	under.listener.UpdateNetworkPath("satisfied")
	assert.Equal(t, []string{"satisfied"}, a.paths)
	assert.Equal(t, []string{"satisfied"}, b.paths)

	require.NoError(t, s.CloseDefaultInterfaceMonitor(a))
	_, closes := under.counts()
	assert.Equal(t, 0, closes, "the platform's monitor stays up while a listener remains")
	under.update("wlan0", 1)
	assert.Equal(t, []string{"wlan0", "rmnet0"}, a.got(), "a closed listener gets no updates")
	assert.Equal(t, []string{"wlan0", "rmnet0", "wlan0"}, b.got())

	require.NoError(t, s.CloseDefaultInterfaceMonitor(b))
	require.NoError(t, s.CloseDefaultInterfaceMonitor(b), "closing twice is a no-op")
	starts, closes = under.counts()
	assert.Equal(t, 1, starts)
	assert.Equal(t, 1, closes, "the last listener closes the platform's monitor once")

	// A fresh start doesn't replay an update from before the monitor closed.
	c := &recordingListener{}
	require.NoError(t, s.StartDefaultInterfaceMonitor(c))
	assert.Empty(t, c.got())
	starts, _ = under.counts()
	assert.Equal(t, 2, starts)
}

func TestSharedPlatformDropsUpdatesAfterTheLastClose(t *testing.T) {
	under := &monitorPlatform{}
	s := newSharedPlatform(under)
	a := &recordingListener{}
	require.NoError(t, s.StartDefaultInterfaceMonitor(a))
	fanOut := under.listener
	require.NoError(t, s.CloseDefaultInterfaceMonitor(a))
	// An update the platform sent as the monitor closed.
	fanOut.UpdateDefaultInterface("stale0", 9, false, false)

	b, c := &recordingListener{}, &recordingListener{}
	require.NoError(t, s.StartDefaultInterfaceMonitor(b))
	require.NoError(t, s.StartDefaultInterfaceMonitor(c))
	assert.Empty(t, b.got())
	assert.Empty(t, c.got(), "no listener gets an interface from before the monitor restarted")
	under.update("wlan0", 1)
	assert.Equal(t, []string{"wlan0"}, c.got())
}

func TestSharedPlatformStartError(t *testing.T) {
	under := &monitorPlatform{startErr: errors.New("netlink banned")}
	s := newSharedPlatform(under)
	a := &recordingListener{}
	require.Error(t, s.StartDefaultInterfaceMonitor(a))
	under.startErr = nil
	require.NoError(t, s.StartDefaultInterfaceMonitor(a))
	starts, _ := under.counts()
	assert.Equal(t, 2, starts, "a failed start is retried by the next listener")
	under.update("wlan0", 1)
	assert.Equal(t, []string{"wlan0"}, a.got())
}

func TestSharedPlatformListenerReentry(t *testing.T) {
	under := &monitorPlatform{}
	s := newSharedPlatform(under)
	a, b := &recordingListener{}, &recordingListener{}
	a.onUpdate = func() {
		// A box starting its monitor, and another closing one, from an update.
		_ = s.StartDefaultInterfaceMonitor(b)
		_ = s.CloseDefaultInterfaceMonitor(a)
	}
	require.NoError(t, s.StartDefaultInterfaceMonitor(a))
	done := make(chan struct{})
	go func() {
		under.update("wlan0", 1)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("an update that re-enters the shared platform deadlocked")
	}
	assert.Equal(t, []string{"wlan0"}, a.got())
	assert.Equal(t, []string{"wlan0"}, b.got(), "the new listener gets the latest update")
	starts, closes := under.counts()
	assert.Equal(t, 1, starts)
	assert.Equal(t, 0, closes)
}

func TestVPNClientSharesBoxPlatform(t *testing.T) {
	prev := sharePlatformMonitor
	t.Cleanup(func() { sharePlatformMonitor = prev })

	sharePlatformMonitor = func() bool { return false }
	platform := &fakeVPNPlatform{}
	c := NewVPNClient(t.TempDir(), nil, platform)
	assert.Same(t, platform, c.boxPlatform, "off Android the tunnel runs on the platform itself")
	assert.Nil(t, c.BoxPlatform(), "and shares nothing")

	sharePlatformMonitor = func() bool { return true }
	c = NewVPNClient(t.TempDir(), nil, platform)
	p := c.BoxPlatform()
	require.NotNil(t, p)
	assert.Same(t, p, c.BoxPlatform(), "one shared platform per client")
	assert.Same(t, c.shared, c.boxPlatform, "the tunnel runs on the shared platform")
}

type peerMonitorPlatform struct {
	monitorCapturePlatform
	network   net.Interface
	protected atomic.Int32
}

type peerInterfaceIterator struct{ next *libbox.NetworkInterface }

func (i *peerInterfaceIterator) HasNext() bool { return i.next != nil }
func (i *peerInterfaceIterator) Next() *libbox.NetworkInterface {
	n := i.next
	i.next = nil
	return n
}

func (p *peerMonitorPlatform) GetInterfaces() (libbox.NetworkInterfaceIterator, error) {
	return &peerInterfaceIterator{next: &libbox.NetworkInterface{
		Name: p.network.Name, Index: int32(p.network.Index), MTU: int32(p.network.MTU),
		Flags: int32(net.FlagUp), Type: libbox.InterfaceTypeWIFI,
	}}, nil
}

func (p *peerMonitorPlatform) StartDefaultInterfaceMonitor(l libbox.InterfaceUpdateListener) error {
	if err := p.monitorCapturePlatform.StartDefaultInterfaceMonitor(l); err != nil {
		return err
	}
	l.UpdateDefaultInterface(p.network.Name, int32(p.network.Index), false, false)
	return nil
}

func (*peerMonitorPlatform) ReadWIFIState() *libbox.WIFIState { return nil }
func (*peerMonitorPlatform) ClearDNSCache()                   {}

func (*peerMonitorPlatform) UsePlatformAutoDetectInterfaceControl() bool { return true }
func (p *peerMonitorPlatform) AutoDetectInterfaceControl(fd int32) error {
	if fd < 0 {
		return errors.New("invalid socket")
	}
	p.protected.Add(1)
	return nil
}

func TestPeerAndTunnelShareAndroidMonitor(t *testing.T) {
	prev := sharePlatformMonitor
	t.Cleanup(func() { sharePlatformMonitor = prev })
	sharePlatformMonitor = func() bool { return true }
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	native := &peerMonitorPlatform{}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 && iface.Flags&net.FlagUp != 0 {
			native.network = iface
			break
		}
	}
	require.NotEmpty(t, native.network.Name)
	vpn := NewVPNClient(t.TempDir(), nil, native)

	mux := http.NewServeMux()
	checkTraffic := registerMonitorTestPeer(t, mux)
	for _, path := range []string{"/peer/verify", "/peer/deregister"} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	}
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	client, err := peer.NewClient(peer.Config{
		API:         peer.NewAPI(api.Client(), api.URL, "test-device"),
		BoxPlatform: vpn.BoxPlatform(),
	})
	require.NoError(t, err)
	require.NoError(t, client.Start(t.Context()))
	t.Cleanup(func() {
		require.NoError(t, client.Stop(context.WithoutCancel(t.Context())))
		assert.EqualValues(t, 1, native.starts.Load())
		assert.EqualValues(t, 1, native.closes.Load())
	})
	require.EqualValues(t, 1, native.starts.Load())
	checkTraffic(t)
	t.Run("tunnel connects and disconnects while sharing", func(t *testing.T) {
		_, forwarder := platformTunnel(t, vpn, &native.monitorCapturePlatform)
		tunnelMonitor := vpn.tunnel.boxInstance.Network().InterfaceMonitor().(libbox.InterfaceUpdateListener)
		require.True(t, vpn.shared.forwardsTo(forwarder, tunnelMonitor))
		require.EqualValues(t, 1, native.starts.Load())
		require.Zero(t, native.closes.Load())
		checkTraffic(t)
		forwarder.UpdateDefaultInterface("", -1, false, false)
		forwarder.UpdateDefaultInterface(native.network.Name, int32(native.network.Index), true, false)
		checkTraffic(t)
	})
	require.Zero(t, native.closes.Load())
	checkTraffic(t)
	require.Positive(t, native.protected.Load())
}

func registerMonitorTestPeer(t *testing.T, mux *http.ServeMux) func(*testing.T) {
	t.Helper()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	t.Cleanup(origin.Close)
	fixture, err := os.ReadFile("testdata/peer-monitor.json.tmpl")
	require.NoError(t, err)
	privateKey, publicKey, err := samizdat.GenerateKeyPair()
	require.NoError(t, err)
	shortID, err := samizdat.GenerateShortID()
	require.NoError(t, err)
	cert := origin.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	peerAddress := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	t.Setenv(env.PeerExternalPort.String(), strconv.Itoa(port))
	config := fmt.Sprintf(string(fixture), port, privateKey, shortID, certPEM, keyPEM, origin.Listener.Addr())
	require.NoError(t, listener.Close())
	mux.HandleFunc("POST /peer/register", func(w http.ResponseWriter, r *http.Request) {
		var req peer.RegisterRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) || !assert.EqualValues(t, port, req.InternalPort) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(peer.RegisterResponse{RouteID: "test-route", ServerConfig: config}))
	})
	return func(t *testing.T) {
		t.Helper()
		consumer, err := samizdat.NewClient(samizdat.ClientConfig{
			ServerAddr: peerAddress,
			ServerName: "example.com",
			PublicKey:  publicKey,
			ShortID:    shortID,
		})
		require.NoError(t, err)
		defer consumer.Close()
		transport := origin.Client().Transport.(*http.Transport).Clone()
		transport.DialContext = consumer.DialContext
		defer transport.CloseIdleConnections()
		httpClient := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		res, err := httpClient.Get(origin.URL + "/through-peer")
		require.NoError(t, err)
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, res.StatusCode)
		require.Equal(t, "/through-peer", string(body))
	}
}

func TestSharedPlatformIgnoresARetiredForwarder(t *testing.T) {
	under := &monitorPlatform{}
	s := newSharedPlatform(under)
	a := &recordingListener{}
	require.NoError(t, s.StartDefaultInterfaceMonitor(a))
	old := under.listener
	require.NoError(t, s.CloseDefaultInterfaceMonitor(a))

	b, c := &recordingListener{}, &recordingListener{}
	require.NoError(t, s.StartDefaultInterfaceMonitor(b))
	assert.NotSame(t, old, under.listener, "each platform start gets its own forwarder")
	// An update the platform queued for the closed monitor.
	old.UpdateDefaultInterface("stale0", 9, false, false)
	old.UpdateNetworkPath("stale")
	require.NoError(t, s.StartDefaultInterfaceMonitor(c))
	assert.Empty(t, b.got())
	assert.Empty(t, b.paths)
	assert.Empty(t, c.got(), "nor is the stale update cached for a later listener")

	under.update("wlan0", 1)
	assert.Equal(t, []string{"wlan0"}, b.got())
	assert.Equal(t, []string{"wlan0"}, c.got())
}

type fakeVPNPlatform struct{ libbox.PlatformInterface }

func (fakeVPNPlatform) RestartService() error { return nil }
func (fakeVPNPlatform) PostServiceClose()     {}
