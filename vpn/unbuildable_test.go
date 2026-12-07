package vpn

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	box "github.com/getlantern/lantern-box"
	lbA "github.com/getlantern/lantern-box/adapter"
	sbox "github.com/sagernet/sing-box"
	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/filemanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shadowsocksServer(tag, method string) O.Outbound {
	return O.Outbound{
		Type: C.TypeShadowsocks,
		Tag:  tag,
		Options: &O.ShadowsocksOutboundOptions{
			ServerOptions: O.ServerOptions{Server: "192.0.2.1", ServerPort: 443},
			Method:        method,
			Password:      "password",
		},
	}
}

// constructOutbounds builds a box from options' outbounds alone, which is where
// sing-box reports an outbound that fails to construct.
func constructOutbounds(t *testing.T, options O.Options) error {
	t.Helper()
	ctx := service.ContextWith[filemanager.Manager](box.BaseContext(), nil)
	instance, err := sbox.New(sbox.Options{
		Context: ctx,
		Options: O.Options{Log: &O.LogOptions{Disabled: true}, Outbounds: options.Outbounds},
	})
	if err == nil {
		instance.Close()
	}
	return err
}

func serverTags(bo BoxOptions) []string {
	var tags []string
	for _, o := range bo.Options.Outbounds {
		tags = append(tags, o.Tag)
	}
	return tags
}

func TestWithoutUnbuildableServerDropsEachBadServer(t *testing.T) {
	bo := BoxOptions{
		BasePath: t.TempDir(),
		Options: O.Options{Outbounds: []O.Outbound{
			shadowsocksServer("good-1", "chacha20-ietf-poly1305"),
			shadowsocksServer("bad-1", "no-such-cipher"),
			shadowsocksServer("good-2", "aes-128-gcm"),
			shadowsocksServer("bad-2", "also-not-a-cipher"),
		}},
	}
	var dropped int
	for {
		options, _, err := buildOptions(bo)
		require.NoError(t, err)
		next, ok := withoutUnbuildableServer(bo, options, constructOutbounds(t, options))
		if !ok {
			break
		}
		dropped++
		require.LessOrEqual(t, dropped, 2, "dropped a server that constructs")
		bo = next
	}
	assert.Equal(t, 2, dropped)
	assert.Equal(t, []string{"good-1", "good-2"}, serverTags(bo))
	options, _, err := buildOptions(bo)
	require.NoError(t, err)
	require.NoError(t, constructOutbounds(t, options), "what is left constructs")
}

func TestWithoutUnbuildableServerOnlyDropsServers(t *testing.T) {
	bo := BoxOptions{
		BasePath: t.TempDir(),
		Options:  O.Options{Outbounds: []O.Outbound{shadowsocksServer("good-1", "chacha20-ietf-poly1305")}},
	}
	options, _, err := buildOptions(bo)
	require.NoError(t, err)

	_, ok := withoutUnbuildableServer(bo, options, nil)
	assert.False(t, ok, "no error")
	_, ok = withoutUnbuildableServer(bo, options, errors.New("start tun: permission denied"))
	assert.False(t, ok, "an error that names no outbound")

	group := slices.IndexFunc(options.Outbounds, func(o O.Outbound) bool { return o.Tag == AutoSelectTag })
	require.GreaterOrEqual(t, group, 0)
	_, ok = withoutUnbuildableServer(bo, options, fmt.Errorf("create box instance: initialize outbound[%d]: boom", group))
	assert.False(t, ok, "a group the client built is never dropped")
	_, ok = withoutUnbuildableServer(bo, options, fmt.Errorf("initialize outbound[%d]: boom", len(options.Outbounds)))
	assert.False(t, ok, "an index past the end")

	server := slices.IndexFunc(options.Outbounds, func(o O.Outbound) bool { return o.Tag == "good-1" })
	next, ok := withoutUnbuildableServer(bo, options, fmt.Errorf("initialize outbound[%d]: boom", server))
	assert.True(t, ok)
	assert.Empty(t, serverTags(next))
	assert.Equal(t, []string{"good-1"}, serverTags(bo), "the caller's options are left alone")
}

func TestWithoutUnbuildableServerKeepsASelectedServer(t *testing.T) {
	bo := BoxOptions{
		BasePath:      t.TempDir(),
		InitialServer: "bad-1",
		Options: O.Options{Outbounds: []O.Outbound{
			shadowsocksServer("good-1", "chacha20-ietf-poly1305"),
			shadowsocksServer("bad-1", "no-such-cipher"),
		}},
	}
	options, mode, err := buildOptions(bo)
	require.NoError(t, err)
	require.Equal(t, ManualSelectTag, mode)
	buildErr := constructOutbounds(t, options)
	require.Error(t, buildErr)
	_, ok := withoutUnbuildableServer(bo, options, buildErr)
	assert.False(t, ok, "the selected server is never swapped for another behind the user's back")
	_, _, _, ok = unbuildableServer(bo, options, buildErr)
	assert.False(t, ok, "so start reports the failure")

	bo.InitialServer = "good-1"
	options, _, err = buildOptions(bo)
	require.NoError(t, err)
	next, ok := withoutUnbuildableServer(bo, options, constructOutbounds(t, options))
	require.True(t, ok, "a broken server the user didn't select is still dropped")
	assert.Equal(t, []string{"good-1"}, serverTags(next))
	assert.Equal(t, "good-1", next.InitialServer)
}

func TestUnbuildableServerNeverNamesAHelper(t *testing.T) {
	helper := lbA.HelperTagPrefix + "0123456789ab"
	for _, tag := range []string{helper, lbA.ReverseHelperTag(helper)} {
		bo := BoxOptions{Options: O.Options{Outbounds: []O.Outbound{shadowsocksServer(tag, "no-such-cipher")}}}
		options := O.Options{Outbounds: bo.Options.Outbounds}
		_, _, _, ok := unbuildableServer(bo, options, fmt.Errorf("initialize outbound[0]: boom"))
		assert.False(t, ok, "a personal proxy helper is the user's own, never dropped: %s", tag)
	}
}
