package account

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/events"
)

func watchOAuthUserChange(t *testing.T) func() {
	observed := make(chan settings.Settings, 1)
	sub := events.SubscribeOnce(func(UserChangeEvent) { observed <- settings.GetAll() })
	t.Cleanup(sub.Unsubscribe)
	return func() {
		t.Helper()
		select {
		case snapshot := <-observed:
			require.Equal(t, settings.GetAll(), snapshot)
		case <-time.After(3 * time.Second):
			t.Fatal("no account change after OAuth sign-in")
		}
	}
}

func TestOverlappingOAuthCallbacksUseTheirOwnProvider(t *testing.T) {
	for _, order := range [][2]string{{"google", "apple"}, {"apple", "google"}} {
		t.Run(order[0]+" completes first", func(t *testing.T) {
			ac, _ := newTestClient(t)
			for _, provider := range []string{"google", "apple"} {
				_, err := ac.OAuthLoginURL(t.Context(), provider)
				require.NoError(t, err)
			}
			for _, provider := range order {
				token := mockJWT(t, map[string]any{
					"legacy_user_id": 123, "legacy_token": "test-token",
					"email": "user@example.com", "oauth_provider": provider,
				})
				_, err := ac.OAuthLoginCallback(t.Context(), token)
				require.NoError(t, err)
				require.Equal(t, provider, settings.GetString(settings.OAuthProviderKey))
			}
		})
	}
}

func TestOAuthCallbackWithoutProviderPreservesAccount(t *testing.T) {
	ac, _ := newTestClient(t)
	_, err := ac.NewUser(t.Context())
	require.NoError(t, err)
	_, err = ac.OAuthLoginURL(t.Context(), "apple")
	require.NoError(t, err)
	previous := settings.GetAll()
	token := mockJWT(t, map[string]any{
		"legacy_user_id": 123, "legacy_token": "test-token",
		"email": "user@example.com",
	})
	_, err = ac.OAuthLoginCallback(t.Context(), token)
	require.ErrorContains(t, err, "restart sign-in")
	require.Equal(t, previous, settings.GetAll())
}

func TestConcurrentOAuthCallbacks(t *testing.T) {
	first := mockJWT(t, map[string]any{"legacy_user_id": 123, "legacy_token": "first", "oauth_provider": "google"})
	second := mockJWT(t, map[string]any{"legacy_user_id": 456, "legacy_token": "second", "oauth_provider": "apple"})
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"new sign-in", second},
		{"duplicate", first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ac, _ := newTestClient(t)
			started := make(chan struct{})
			release := make(chan struct{})
			var waiting atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if waiting.CompareAndSwap(false, true) {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					writeJSONResponse(w, map[string]any{"userId": 123, "oauthProvider": "google"})
					return
				}
				if tc.token == first {
					writeJSONResponse(w, map[string]any{"userId": 123, "oauthProvider": "google", "userLevel": "pro"})
				} else {
					writeJSONResponse(w, map[string]any{"userId": 456, "oauthProvider": "apple"})
				}
			}))
			t.Cleanup(srv.Close)
			ac.proURL = srv.URL
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			var late *UserData
			go func() {
				var err error
				late, err = ac.OAuthLoginCallback(ctx, first)
				done <- err
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("first callback never requested a profile")
			}
			_, err := ac.OAuthLoginCallback(ctx, tc.token)
			require.NoError(t, err)
			before := settings.GetAll()
			close(release)
			err = <-done
			if tc.token == first {
				require.NoError(t, err)
				require.Equal(t, "pro", late.LegacyUserData.UserLevel)
			} else {
				require.ErrorContains(t, err, "account changed")
				require.Equal(t, "apple", settings.GetString(settings.OAuthProviderKey))
			}
			require.Equal(t, before, settings.GetAll())
		})
	}
}
