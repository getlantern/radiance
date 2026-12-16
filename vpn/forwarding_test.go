//go:build !novpn

package vpn

import (
	"errors"
	"maps"
	"sync"
	"testing"

	"github.com/sagernet/sing/common/control"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testLUID, ethernetLUID = 7, 9

var (
	testIPv4     = forwardingKey{luid: testLUID}
	testIPv6     = forwardingKey{luid: testLUID, ipv6: true}
	ethernetIPv4 = forwardingKey{luid: ethernetLUID}
	wifi         = &control.Interface{Index: 18, Name: "Wi-Fi"}
	ethernet     = &control.Interface{Index: 5, Name: "Ethernet"}
)

// fakeForwarding holds forwarding per key; a missing key is a family the
// interface doesn't have.
type fakeForwarding struct {
	mu       sync.Mutex
	state    map[forwardingKey]bool
	setErr   error
	restores map[forwardingKey]int
}

func newFakeForwarding(state map[forwardingKey]bool) *fakeForwarding {
	return &fakeForwarding{state: state, restores: make(map[forwardingKey]int)}
}

func (f *fakeForwarding) luid(index int) (uint64, error) {
	switch index {
	case wifi.Index:
		return testLUID, nil
	case ethernet.Index:
		return ethernetLUID, nil
	}
	return 0, errors.New("no such interface")
}

func (f *fakeForwarding) forwarding(key forwardingKey) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	enabled, ok := f.state[key]
	if !ok {
		return false, errors.New("no such family")
	}
	return enabled, nil
}

func (f *fakeForwarding) setForwarding(key forwardingKey, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	f.state[key] = enabled
	if enabled {
		f.restores[key]++
	}
	return nil
}

// set changes forwarding the way another component on the host would.
func (f *fakeForwarding) set(key forwardingKey, enabled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state[key] = enabled
}

func (f *fakeForwarding) snapshot() map[forwardingKey]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.state)
}

func TestForwardingGuard(t *testing.T) {
	tests := []struct {
		name    string
		initial map[forwardingKey]bool
		during  map[forwardingKey]bool
	}{
		{
			name:    "both families enabled",
			initial: map[forwardingKey]bool{testIPv4: true, testIPv6: true},
			during:  map[forwardingKey]bool{testIPv4: false, testIPv6: false},
		},
		{
			name:    "only IPv6 enabled",
			initial: map[forwardingKey]bool{testIPv4: false, testIPv6: true},
			during:  map[forwardingKey]bool{testIPv4: false, testIPv6: false},
		},
		{
			name:    "both families disabled",
			initial: map[forwardingKey]bool{testIPv4: false, testIPv6: false},
			during:  map[forwardingKey]bool{testIPv4: false, testIPv6: false},
		},
		{
			name:    "no IPv6",
			initial: map[forwardingKey]bool{testIPv4: true},
			during:  map[forwardingKey]bool{testIPv4: false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := newFakeForwarding(maps.Clone(tt.initial))
			guard := newForwardingGuard(ops)
			guard.disableForwarding(wifi, 0)
			assert.Equal(t, tt.during, ops.snapshot())
			require.NoError(t, guard.Close())
			assert.Equal(t, tt.initial, ops.snapshot(), "close restores only what the guard disabled")
		})
	}
}

func TestForwardingGuardReenabledMidSession(t *testing.T) {
	ops := newFakeForwarding(map[forwardingKey]bool{testIPv4: true, testIPv6: false})
	guard := newForwardingGuard(ops)
	guard.disableForwarding(wifi, 0)
	ops.set(testIPv4, true)
	guard.disableForwarding(wifi, 0)
	assert.False(t, ops.snapshot()[testIPv4], "re-enabled forwarding is disabled again")

	require.NoError(t, guard.Close())
	assert.Equal(t, map[forwardingKey]bool{testIPv4: true, testIPv6: false}, ops.snapshot())
	assert.Equal(t, 1, ops.restores[testIPv4])
}

func TestForwardingGuardDefaultInterfaceChange(t *testing.T) {
	ops := newFakeForwarding(map[forwardingKey]bool{testIPv4: true, ethernetIPv4: true})
	guard := newForwardingGuard(ops)
	guard.disableForwarding(wifi, 0)
	guard.disableForwarding(ethernet, 0)
	assert.Equal(t, map[forwardingKey]bool{testIPv4: false, ethernetIPv4: false}, ops.snapshot())
	require.NoError(t, guard.Close())
	assert.Equal(t, map[forwardingKey]bool{testIPv4: true, ethernetIPv4: true}, ops.snapshot(),
		"close restores every interface that was the default")
}

func TestForwardingGuardSkipsFailures(t *testing.T) {
	t.Run("no default interface", func(t *testing.T) {
		ops := newFakeForwarding(map[forwardingKey]bool{testIPv4: true})
		guard := newForwardingGuard(ops)
		guard.disableForwarding(nil, 0)
		guard.disableForwarding(&control.Interface{Index: 3, Name: "gone"}, 0)
		require.NoError(t, guard.Close())
		assert.Equal(t, map[forwardingKey]bool{testIPv4: true}, ops.snapshot())
	})
	t.Run("disable fails", func(t *testing.T) {
		ops := newFakeForwarding(map[forwardingKey]bool{testIPv4: true})
		ops.setErr = errors.New("access denied")
		guard := newForwardingGuard(ops)
		guard.disableForwarding(wifi, 0)
		ops.setErr = nil
		require.NoError(t, guard.Close())
		assert.Empty(t, ops.restores, "close restores nothing the guard failed to disable")
	})
	t.Run("interface removed before close", func(t *testing.T) {
		ops := newFakeForwarding(map[forwardingKey]bool{testIPv4: true})
		guard := newForwardingGuard(ops)
		guard.disableForwarding(wifi, 0)
		ops.mu.Lock()
		delete(ops.state, testIPv4)
		ops.mu.Unlock()
		require.NoError(t, guard.Close())
		assert.Empty(t, ops.snapshot(), "close doesn't write to a removed interface")
	})
}

func TestForwardingGuardClose(t *testing.T) {
	t.Run("unregisters before restoring", func(t *testing.T) {
		ops := newFakeForwarding(map[forwardingKey]bool{testIPv4: true})
		guard := newForwardingGuard(ops)
		var unregistered int
		unregister := func() {
			unregistered++
			assert.False(t, ops.snapshot()[testIPv4], "forwarding restored before callbacks were unregistered")
		}
		guard.unregister = []func(){unregister, unregister}
		guard.disableForwarding(wifi, 0)
		require.NoError(t, guard.Close())
		assert.Equal(t, 2, unregistered)
	})
	t.Run("callback after close", func(t *testing.T) {
		ops := newFakeForwarding(map[forwardingKey]bool{testIPv4: false})
		guard := newForwardingGuard(ops)
		require.NoError(t, guard.Close())
		ops.set(testIPv4, true)
		guard.disableForwarding(wifi, 0)
		assert.True(t, ops.snapshot()[testIPv4], "a late callback must not disable forwarding")
	})
	t.Run("racing callbacks", func(t *testing.T) {
		ops := newFakeForwarding(map[forwardingKey]bool{testIPv4: true, testIPv6: true})
		guard := newForwardingGuard(ops)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				<-start
				for range 100 {
					ops.set(testIPv4, true)
					guard.disableForwarding(wifi, 0)
				}
			})
		}
		close(start)
		require.NoError(t, guard.Close())
		wg.Wait()
		guard.disableForwarding(wifi, 0)
		assert.Equal(t, map[forwardingKey]bool{testIPv4: true, testIPv6: true}, ops.snapshot(),
			"close restores what callbacks before it disabled, and callbacks after it change nothing")
	})
}
