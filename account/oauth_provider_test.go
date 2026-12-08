package account

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common/settings"
)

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
