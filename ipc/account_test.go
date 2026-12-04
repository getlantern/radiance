package ipc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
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
