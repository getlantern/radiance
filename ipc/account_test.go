package ipc

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/account"
	"github.com/getlantern/radiance/backend"
	"github.com/getlantern/radiance/common/settings"
)

func TestScopedSignInFailsClosedOnLegacyBackend(t *testing.T) {
	legacy := http.NewServeMux()
	for _, route := range []string{"POST /account/login", "GET /account/oauth"} {
		legacy.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			t.Error("a legacy sign-in handler received the request")
			w.WriteHeader(http.StatusOK)
		})
	}
	client := newClient()
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		legacy.ServeHTTP(w, r)
		return w.Result(), nil
	})
	_, err := client.Login(t.Context(), "test@example.com", "password")
	require.True(t, IsNotFound(err))
	_, err = client.OAuthLoginURL(t.Context(), "google")
	require.True(t, IsNotFound(err))
}

func TestDeprecatedOAuthDeviceLimitCallbackDoesNotContactDaemon(t *testing.T) {
	client := newClient()
	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("deprecated callback sent a request to the daemon")
		return nil, nil
	})
	err := client.OAuthDeviceLimitCallback(t.Context(), "unused")
	require.ErrorIs(t, err, account.ErrDeviceLimitClient)
}

func TestFetchUserDataKeepsNotAuthorizedAcrossIPC(t *testing.T) {
	for _, tt := range []struct {
		status        int
		notAuthorized bool
	}{
		{status: statusNotAuthorized, notAuthorized: true},
		{status: http.StatusInternalServerError},
		{status: http.StatusUnauthorized},
	} {
		client := newClient()
		client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			http.Error(w, account.ErrNotAuthorized.Error(), tt.status)
			return w.Result(), nil
		})
		_, err := client.FetchUserData(t.Context())
		require.Error(t, err)
		require.Equal(t, tt.notAuthorized, errors.Is(err, account.ErrNotAuthorized), "status %d", tt.status)
	}
}

// The real handlers pick the statuses the client turns back into the account errors.
func TestAccountErrorsCrossIPCFromHandlers(t *testing.T) {
	settings.InitSettings(t.TempDir())
	t.Cleanup(settings.Reset)
	answer := `{"status":"error","error":"rejected","errorId":"not-authorized"}`
	ac := account.NewClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		_, _ = w.WriteString(answer)
		return w.Result(), nil
	})}, t.TempDir(), nil)
	b := &backend.LocalBackend{}
	b.UseAccountClientForTest(ac)
	client := newClient()
	client.http.Transport = localTransport{api: newLocalAPI(b, false)}

	var ipcErr *Error
	_, err := client.FetchUserData(t.Context())
	require.ErrorIs(t, err, account.ErrNotAuthorized)
	require.ErrorAs(t, err, &ipcErr)
	require.Equal(t, http.StatusConflict, ipcErr.Status)

	require.NoError(t, settings.Patch(settings.Settings{
		settings.UserIDKey: 123, settings.TokenKey: "old", settings.EmailKey: "user@example.com",
	}))
	answer = `{"userId":123,"token":"token"}`
	_, err = client.SignOutRejectedAccount(t.Context())
	require.ErrorIs(t, err, account.ErrAccountNotRejected)
	require.ErrorAs(t, err, &ipcErr)
	require.Equal(t, http.StatusPreconditionFailed, ipcErr.Status)
	require.Equal(t, "token", settings.GetString(settings.TokenKey))
}
