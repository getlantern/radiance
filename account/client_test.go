package account

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common/settings"
)

func TestCurlFromRequestPreservesBody(t *testing.T) {
	const body = `{"code":"abc"}`
	req, err := http.NewRequest(http.MethodPost, "https://example.com/users/recovery/complete/email", strings.NewReader(body))
	require.NoError(t, err)

	curl := curlFromRequest(req, true)
	assert.Contains(t, curl, "-d '"+body+"'", "curl command dropped the body")

	got, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(got), "request body changed after building the curl command")
}

func TestErrorResponseBodyOmittedFromLog(t *testing.T) {
	const echoed = "recovery-code-value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid_code: "+echoed, http.StatusBadRequest)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	a := &Client{
		httpClient: srv.Client(),
		logger:     slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	_, err := a.sendRequest(context.Background(), http.MethodPost, srv.URL+"/users/recovery/validate/email", nil, nil, nil)
	require.Error(t, err)
	assert.NotContains(t, buf.String(), echoed, "echoed response body reached the log")
	assert.Contains(t, buf.String(), "status=400", "error log dropped the status")
	assert.Contains(t, err.Error(), "invalid_code", "returned error dropped the server error code")
}

func TestCurlFromRequestRedactsSecrets(t *testing.T) {
	const deviceID = "device-id-value"
	require.NoError(t, settings.InitSettings(t.TempDir()))
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.Set(settings.DeviceIDKey, deviceID))

	req, err := http.NewRequest(http.MethodGet, "https://df.iantem.io/datacap/"+deviceID, nil)
	require.NoError(t, err)
	req.Header.Set("X-Lantern-Pro-Token", "pro-token-value")
	req.Header.Set("Authorization", "Bearer bearer-value")
	req.Header.Set("Accept", "application/json")
	curl := curlFromRequest(req, true)
	for _, secret := range []string{deviceID, "pro-token-value", "bearer-value"} {
		assert.NotContains(t, curl, secret)
	}
	assert.Contains(t, curl, "-H 'X-Lantern-Pro-Token: [REDACTED]'")
	assert.Contains(t, curl, "-H 'Accept: application/json'")
	assert.Contains(t, curl, "'https://df.iantem.io/datacap/[device-id]'")

	req, err = http.NewRequest(http.MethodPost, "https://df.iantem.io/users/logout",
		strings.NewReader(`{"deviceId":"`+deviceID+`","legacyToken":"legacy-token-value","note":"`+deviceID+`"}`))
	require.NoError(t, err)
	curl = curlFromRequest(req, true)
	assert.NotContains(t, curl, deviceID)
	assert.NotContains(t, curl, "legacy-token-value")

	req, err = http.NewRequest(http.MethodPost, "https://df.iantem.io/users/logout", strings.NewReader("\x0a\x05binary-proto-body"))
	require.NoError(t, err)
	curl = curlFromRequest(req, true)
	assert.NotContains(t, curl, "binary-proto-body")
	assert.Contains(t, curl, "-d '[REDACTED 19 bytes]'")
}

func TestCurlFromRequestKeepsSecretsUnredacted(t *testing.T) {
	const deviceID = "device-id-value"
	require.NoError(t, settings.InitSettings(t.TempDir()))
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.Set(settings.DeviceIDKey, deviceID))

	const body = `{"deviceId":"` + deviceID + `","legacyToken":"legacy-token-value"}`
	req, err := http.NewRequest(http.MethodPost, "https://api.staging.iantem.io/datacap/"+deviceID+"?email=a@example.com", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("X-Lantern-Pro-Token", "pro-token-value")

	curl := curlFromRequest(req, false)
	assert.Contains(t, curl, "-H 'X-Lantern-Pro-Token: pro-token-value'")
	assert.Contains(t, curl, "-d '"+body+"'")
	assert.Contains(t, curl, "'https://api.staging.iantem.io/datacap/"+deviceID+"?email=a@example.com'")
}

func TestCurlFromRequestEncodesBinaryBodyUnredacted(t *testing.T) {
	const body = "\x0a\x05bin\x00ary\x12\x03'\"\xff"
	req, err := http.NewRequest(http.MethodPost, "https://api.staging.iantem.io/users/logout", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")

	curl := curlFromRequest(req, false)
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	assert.Equal(t, "echo '"+encoded+"' | base64 -d | curl -X POST -H 'Content-Type: application/x-protobuf'"+
		" --data-binary @- 'https://api.staging.iantem.io/users/logout'", curl)
	assert.Equal(t, `"`+curl+`"`, strconv.Quote(curl), "log quoting would alter the command")

	got, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(got), "request body changed after building the curl command")
}

func TestSendRequestOmitsDeviceIDAndQuery(t *testing.T) {
	const deviceID = "device-id-value"
	require.NoError(t, settings.InitSettings(t.TempDir()))
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.Set(settings.DeviceIDKey, deviceID))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable: "+r.URL.Path, http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	a := &Client{
		httpClient: srv.Client(),
		logger:     slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	_, err := a.sendRequest(context.Background(), http.MethodGet, srv.URL+"/datacap/"+deviceID, nil, nil, nil)
	require.ErrorContains(t, err, "unavailable: /datacap/[device-id]")
	assert.NotContains(t, buf.String(), deviceID)
	assert.Contains(t, buf.String(), "path=/datacap/[device-id]")

	srv.Close()
	_, err = a.sendRequest(context.Background(), http.MethodGet, srv.URL+"/datacap/"+deviceID, map[string]string{"email": "a@example.com"}, nil, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), deviceID)
	assert.NotContains(t, err.Error(), "example.com")
}
