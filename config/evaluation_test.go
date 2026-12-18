package config

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getlantern/kindling"
	lbO "github.com/getlantern/lantern-box/option"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/account"
	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/internal"
)

func TestConfigValidatorsAndEvaluation(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	dir := t.TempDir()
	require.NoError(t, settings.InitSettings(dir))
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 123, settings.DeviceIDKey: "device", settings.TokenKey: "account"}))
	const grant = `{"options":{"services":[{"type":"outbound-eval","tag":"overlay-eval","token":"disposable"}]}}`
	const modified = "Wed, 21 Oct 2015 07:28:00 GMT"
	const paused = "Wed, 21 Oct 2015 07:29:00 GMT"
	var current *lbO.OutboundEvalServiceOptions
	client := &http.Client{}
	ch := NewConfigHandler(t.Context(), Options{
		DataPath:         dir,
		Locale:           "en",
		HTTPClient:       client,
		SkipBanditProbes: func() bool { return true },
		OnEvaluation:     func(o *lbO.OutboundEvalServiceOptions) { current = o },
	})
	defer ch.Stop()
	f := newFetcher(ch.options)
	f.hasGlobalIPv6 = func() bool { return false }
	ch.ftr = f
	fetch := func(status int, body, date, tag, retain, wantDate, wantTag string) error {
		t.Helper()
		client.Transport = accountCreationTransport(func(req *http.Request) (*http.Response, error) {
			require.Equal(t, "true", req.Header.Get("X-Lantern-Skip-Bandit-Probes"))
			require.Equal(t, "1", req.Header.Get(kindling.IdempotentHeader))
			require.Equal(t, wantDate, req.Header.Get("If-Modified-Since"))
			require.Equal(t, wantTag, req.Header.Get("If-None-Match"))
			h := http.Header{}
			h.Set("Last-Modified", date)
			h.Set("ETag", tag)
			h.Set("X-Lantern-Eval-Retain", retain)
			if retain == "1" || body == grant {
				h.Set("Cache-Control", "private, no-store")
			}
			return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})
		return ch.fetchConfig()
	}
	for _, status := range []int{304, 204} {
		require.NoError(t, fetch(200, `{}`, paused, `"two"`, "", "", ""))
		before, err := ch.GetConfig()
		require.NoError(t, err)
		require.ErrorContains(t, fetch(200, "{", modified, `"bad"`, "", paused, `"two"`), "parsing config")
		require.NoError(t, fetch(status, "", paused, `"two"`, "", paused, `"two"`))
		require.NoError(t, fetch(status, "", paused, `"two"`, "1", paused, `"two"`))
		after, err := ch.GetConfig()
		require.NoError(t, err)
		require.Same(t, before, after)
	}
	require.NoError(t, fetch(200, `{}`, paused, `"two"`, "1", "", ""))
	require.NoError(t, fetch(200, grant, modified, `"one"`, "", "", ""))
	data, err := os.ReadFile(filepath.Join(dir, internal.ConfigFileName))
	require.NoError(t, err)
	require.NotContains(t, string(data), "disposable")
	raw, err := os.ReadFile(filepath.Join(dir, "config_raw.json"))
	require.NoError(t, err)
	require.JSONEq(t, `{}`, string(raw), "the grant must not replace the previous debug copy")

	if common.IsIOS() {
		require.Nil(t, current)
		return
	}
	require.NotNil(t, current)
	require.Equal(t, "disposable", current.Token)
	ch.updateEvaluation(nil, nil)
	require.NotNil(t, current, "a delayed creation event must not withdraw the new account's grant")

	previous, err := ch.GetConfig()
	require.NoError(t, err)
	const malformed = `{"options":{"services":[{"type":"outbound-eval","tag":"overlay-eval","token":"replacement"},{"type":"outbound-eval","poll_interval":"bad"}],"outbounds":[{"type":"direct","tag":"new"}]}}`
	require.ErrorContains(t, fetch(200, malformed, paused, `"bad"`, "", "", ""), "parsing config")
	unchanged, err := ch.GetConfig()
	require.NoError(t, err)
	require.Same(t, previous, unchanged)
	require.NotNil(t, current)
	require.Equal(t, "disposable", current.Token)
	saved, err := os.ReadFile(filepath.Join(dir, internal.ConfigFileName))
	require.NoError(t, err)
	require.Equal(t, data, saved)

	for _, status := range []int{204, 500} {
		err := fetch(status, "{", paused, `"bad"`, "", "", "")
		if status == 500 {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		require.NotNil(t, current)
	}
	require.NoError(t, fetch(206, `{}`, paused, `"two"`, "1", "", ""))
	require.NotNil(t, current)
	require.NoError(t, fetch(200, `{}`, paused, `"two"`, "", "", ""))
	require.Nil(t, current)
	require.NoError(t, fetch(200, grant, modified, `"three"`, "", paused, `"two"`))
	require.NotNil(t, current)
	require.NoError(t, settings.Clear(settings.UserIDKey, settings.TokenKey))
	ch.onUserChange(account.UserChangeEvent{})
	require.Nil(t, current)
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 123, settings.TokenKey: "new-session"}))
	require.NoError(t, fetch(200, grant, modified, `"three"`, "", "", ""))
	require.NotNil(t, current, "same-account login needs the body again after logout")
	require.NoError(t, fetch(200, `{}`, modified, `"four"`, "", "", ""))
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 456, settings.TokenKey: "other"}))
	require.NoError(t, fetch(200, `{}`, modified, `"four"`, "", "", ""))
	require.NoError(t, fetch(304, "", "", "", "", modified, `"four"`))
}

func TestLastModifiedFallsBackToRequestStart(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	require.NoError(t, settings.Patch(settings.Settings{settings.UserIDKey: 123, settings.TokenKey: "account"}))
	synctest.Test(t, func(t *testing.T) {
		var since string
		client := &http.Client{Transport: accountCreationTransport(func(req *http.Request) (*http.Response, error) {
			since = req.Header.Get("If-Modified-Since")
			time.Sleep(2 * time.Second)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
		})}
		f := newFetcher(Options{Locale: "en", HTTPClient: client})
		f.hasGlobalIPv6 = func() bool { return false }
		start := time.Now().UTC().Format(http.TimeFormat)
		resp, err := f.fetchConfig(t.Context(), common.PreferredLocation{}, "", configVersion{})
		require.NoError(t, err)
		require.NotNil(t, resp)
		_, err = f.fetchConfig(t.Context(), common.PreferredLocation{}, "", resp.configVersion)
		require.NoError(t, err)
		require.Equal(t, start, since)
	})
}

func TestRefreshWakesExistingPollLoop(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	release := make(chan struct{})
	defer close(release)
	f := &BlockingFetcher{entered: make(chan struct{}, 2), release: release}
	ch := NewConfigHandler(t.Context(), Options{DataPath: t.TempDir()})
	ch.ftr = f
	done := make(chan struct{})
	go func() {
		defer close(done)
		ch.fetchLoop(time.Hour)
	}()
	select {
	case <-f.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first fetch never started")
	}
	ch.RequestRefresh()
	ch.RequestRefresh()
	release <- struct{}{}
	select {
	case <-f.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("poll loop did not wake for a country change")
	}
	ch.Stop()
	release <- struct{}{}
	<-done
	require.EqualValues(t, 2, f.calls.Load())
}

func TestRefreshInterruptsRetryBackoff(t *testing.T) {
	settings.Reset()
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.InitSettings(t.TempDir()))
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		close(release)
		f := &BlockingFetcher{release: release, err: io.ErrUnexpectedEOF}
		ch := NewConfigHandler(t.Context(), Options{DataPath: t.TempDir()})
		defer ch.Stop()
		ch.ftr = f
		go ch.fetchLoop(time.Hour)
		synctest.Wait()
		require.EqualValues(t, 1, f.calls.Load())
		ch.RequestRefresh()
		synctest.Wait()
		require.EqualValues(t, 2, f.calls.Load())
	})
}
