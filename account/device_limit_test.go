package account

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/account/protos"
	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/settings"
)

func TestSignupAfterCancelledDeviceLimitLogin(t *testing.T) {
	const email = "full@example.com"
	for _, name := range []string{"fresh", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			ac, state := newTestClientWithSRP(t, email, "password")
			user, err := ac.NewUser(t.Context())
			require.NoError(t, err)
			if name == "cancelled" {
				activeSalt := []byte("active-salt")
				ac.setSalt(activeSalt)
				require.NoError(t, writeSalt(activeSalt, ac.saltPath))
				state.loginResponse = &UserData{
					LegacyID: 456, LegacyToken: "blocked-token",
					Devices: []*protos.LoginResponse_Device{{Id: "registered"}},
				}
				login, err := ac.Login(t.Context(), email, "password")
				require.NoError(t, err)
				require.False(t, login.Success)
				require.Len(t, login.Devices, 1)
				require.Equal(t, activeSalt, ac.getSaltCached())
				storedSalt, err := readSalt(ac.saltPath)
				require.NoError(t, err)
				require.Equal(t, activeSalt, storedSalt)
			}

			signup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/users/signup" ||
					r.Header.Get(common.UserIDHeader) != "123" ||
					r.Header.Get(common.ProTokenHeader) != user.LegacyToken {
					http.Error(w, "signup did not use the anonymous identity", http.StatusConflict)
					return
				}
				writeProtoResponse(w, &protos.SignupResponse{LegacyID: user.LegacyID, ProToken: user.LegacyToken})
			}))
			t.Cleanup(signup.Close)
			ac.authURL = signup.URL
			_, _, err = ac.SignUp(t.Context(), "new@example.com", "password")
			require.NoError(t, err)
			require.Equal(t, user.LegacyID, settings.GetInt64(settings.UserIDKey))
		})
	}
}

func TestDeviceLimitRemovalUsesOnlySuppliedAuthorization(t *testing.T) {
	ac, _ := newTestClient(t)
	active, err := ac.NewUser(t.Context())
	require.NoError(t, err)

	requests := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user-link-remove" {
			http.NotFound(w, r)
			return
		}
		requests <- r.Header.Get(common.UserIDHeader) + ":" + r.Header.Get(common.ProTokenHeader)
		writeJSONResponse(w, LinkResponse{})
	}))
	t.Cleanup(server.Close)
	ac.proURL = server.URL
	const pendingToken = "pending-token"
	for _, auth := range []DeviceLimitAuthorization{
		{LegacyID: 456, LegacyToken: pendingToken},
		{OAuthToken: mockJWT(t, map[string]any{"legacy_user_id": 456, "legacy_token": pendingToken})},
	} {
		_, err := ac.RemoveDeviceForLogin(t.Context(), "registered", auth)
		require.NoError(t, err)
		require.Equal(t, "456:"+pendingToken, <-requests)
	}
	for _, auth := range []DeviceLimitAuthorization{
		{}, {LegacyID: 456}, {LegacyToken: pendingToken}, {OAuthToken: "invalid"},
		{LegacyID: 456, LegacyToken: pendingToken, OAuthToken: "invalid"},
	} {
		_, err := ac.RemoveDeviceForLogin(t.Context(), "registered", auth)
		require.ErrorIs(t, err, ErrInvalidToken)
	}

	_, err = ac.RemoveDevice(t.Context(), "registered")
	require.NoError(t, err)
	require.Equal(t, "123:"+active.LegacyToken, <-requests)
}
