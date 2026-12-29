package account

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/getlantern/radiance/account/protos"
	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/events"
)

func cachedProAccount() *UserData {
	return &UserData{
		LegacyID: 123, LegacyToken: "old-token", Id: "account-id",
		LegacyUserData: &protos.LoginResponse_UserData{UserId: 123, Token: "old-token", UserLevel: "pro"},
	}
}

func TestFetchUserDataNotAuthorized(t *testing.T) {
	for _, tt := range []struct {
		errorID       string
		notAuthorized bool
	}{
		{errorID: "not-authorized", notAuthorized: true},
		{errorID: "wrong-device"},
	} {
		t.Run(tt.errorID, func(t *testing.T) {
			ac, _ := newTestClient(t)
			ac.setData(cachedProAccount())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSONResponse(w, map[string]string{"status": "error", "error": "rejected", "errorId": tt.errorID})
			}))
			defer server.Close()
			ac.proURL = server.URL

			_, err := ac.FetchUserData(context.Background())
			require.Error(t, err)
			assert.Equal(t, tt.notAuthorized, errors.Is(err, ErrNotAuthorized))
			// A rejected token must not clear the cached account.
			assert.Equal(t, int64(123), settings.GetInt64(settings.UserIDKey))
			assert.Equal(t, "old-token", settings.GetString(settings.TokenKey))
			assert.True(t, settings.IsPro())
		})
	}
}

// The server answers a rotated token in its grace window with the replacement token.
func TestFetchUserDataAdoptsRotatedToken(t *testing.T) {
	ac, _ := newTestClient(t)
	require.NoError(t, settings.Set(settings.DeviceIDKey, "deviceId"))
	changes := make(chan struct{}, 8)
	sub := events.Subscribe(func(UserChangeEvent) { changes <- struct{}{} })
	defer sub.Unsubscribe()
	expect := func(count int) {
		t.Helper()
		for range count {
			select {
			case <-changes:
			case <-time.After(3 * time.Second):
				t.Fatal("account event not received")
			}
		}
		select {
		case <-changes:
			t.Fatal("unexpected account event")
		case <-time.After(30 * time.Millisecond):
		}
	}
	ac.setData(cachedProAccount())
	expect(1)

	presented := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presented <- r.Header.Get(common.ProTokenHeader) + " from " + r.Header.Get(common.DeviceIDHeader)
		writeJSONResponse(w, UserDataResponse{
			LoginResponse_UserData: &protos.LoginResponse_UserData{UserId: 123, Token: "new-token", UserLevel: "pro"},
		})
	}))
	defer server.Close()
	ac.proURL = server.URL

	for i := range 2 {
		got, err := ac.FetchUserData(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "new-token", got.LegacyToken)
		assert.Equal(t, "account-id", got.Id, "the cached login survives the token change")
		// Only the adoption is an account change; it is what refetches config with the new token.
		expect(1 - i)
	}
	assert.Equal(t, []string{"old-token from deviceId", "new-token from deviceId"}, []string{<-presented, <-presented})
	require.NoError(t, settings.Reload())
	assert.Equal(t, "new-token", settings.GetString(settings.TokenKey))
	assert.Equal(t, int64(123), settings.GetInt64(settings.UserIDKey))
	assert.True(t, settings.IsPro())
}

func TestSignOutRejectedAccount(t *testing.T) {
	rejected := func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(w, map[string]string{"status": "error", "error": "rejected", "errorId": "not-authorized"})
	}
	// A sign-in that lands while the anonymous account is being created.
	signedIn := func(store func(ac *Client)) func(ac *Client) {
		return func(ac *Client) {
			store(ac)
			ac.setSalt([]byte("fresh-salt"))
			require.NoError(t, settings.Set(settings.OAuthLoginKey, true))
		}
	}
	for _, tt := range []struct {
		name               string
		userData           func(ac *Client) http.HandlerFunc
		signedOut          bool
		signInDuringCreate func(ac *Client)
		wantID             int64
		rotated            bool
		retryCleanup       bool
	}{
		{name: "rejected", userData: func(*Client) http.HandlerFunc { return rejected }, signedOut: true, wantID: 456},
		{name: "retry after salt cleanup fails", userData: func(*Client) http.HandlerFunc { return rejected }, signedOut: true, wantID: 456, retryCleanup: true},
		{name: "registration unavailable", userData: func(*Client) http.HandlerFunc { return rejected }, signedOut: true},
		{
			name:    "accepted with a replacement token",
			rotated: true,
			userData: func(*Client) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					writeJSONResponse(w, UserDataResponse{LoginResponse_UserData: &protos.LoginResponse_UserData{
						UserId: 123, Token: "replacement-token", Email: "other@example.com",
					}})
				}
			},
			wantID: 123,
		},
		{
			name: "accepted without a replacement token",
			userData: func(*Client) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					writeJSONResponse(w, UserDataResponse{LoginResponse_UserData: &protos.LoginResponse_UserData{UserId: 123}})
				}
			},
			wantID: 123,
		},
		{
			name: "server error",
			userData: func(*Client) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusBadGateway) }
			},
			wantID: 123,
		},
		{
			name: "signed in during the check",
			userData: func(ac *Client) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					ac.setData(&UserData{LegacyID: 789, LegacyToken: "fresh-token"})
					rejected(w, r)
				}
			},
			wantID: 789,
		},
		{
			name: "signed in during a successful recheck",
			userData: func(ac *Client) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					ac.setData(&UserData{LegacyID: 789, LegacyToken: "fresh-token"})
					writeJSONResponse(w, UserDataResponse{LoginResponse_UserData: &protos.LoginResponse_UserData{
						UserId: 123, Token: "replacement-token",
					}})
				}
			},
			wantID: 789,
		},
		{
			name:     "signed in during the anonymous sign-up",
			userData: func(*Client) http.HandlerFunc { return rejected },
			signInDuringCreate: signedIn(func(ac *Client) {
				ac.setData(&UserData{
					LegacyID: 789, LegacyToken: "fresh-token",
					LegacyUserData: &protos.LoginResponse_UserData{UserId: 789, Token: "fresh-token", UserLevel: "pro"},
				})
			}),
			wantID: 789,
		},
		{
			name:     "signed up during the anonymous sign-up",
			userData: func(*Client) http.HandlerFunc { return rejected },
			signInDuringCreate: signedIn(func(ac *Client) {
				require.NoError(t, ac.storeIdentity(789, "fresh-token", nil))
			}),
			wantID: 789,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ac, _ := newTestClient(t)
			cached := cachedProAccount()
			cached.Token = "jwt-token"
			cached.LegacyUserData.Email = "user@example.com"
			ac.setData(cached)
			mux := http.NewServeMux()
			mux.HandleFunc("/user-data", tt.userData(ac))
			mux.HandleFunc("/user-create", func(w http.ResponseWriter, _ *http.Request) {
				if tt.wantID == 0 {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				if tt.signInDuringCreate != nil {
					tt.signInDuringCreate(ac)
				}
				writeJSONResponse(w, UserDataResponse{
					LoginResponse_UserData: &protos.LoginResponse_UserData{UserId: 456, Token: "anonymous-token"},
				})
			})
			mux.HandleFunc("/users/logout", func(http.ResponseWriter, *http.Request) {
				t.Error("the logout request needs the rejected token and must not be sent")
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			ac.proURL, ac.authURL = server.URL, server.URL

			if tt.retryCleanup {
				require.NoError(t, settings.Set(settings.OAuthLoginKey, true))
				saltPath := ac.saltPath
				ac.saltPath = t.TempDir()
				_, err := ac.SignOutRejectedAccount(t.Context())
				require.Error(t, err)
				require.Equal(t, userIdentity{123, "old-token"}, ac.identity())
				require.True(t, settings.GetBool(settings.OAuthLoginKey))
				ac.saltPath = saltPath
			}
			got, err := ac.SignOutRejectedAccount(context.Background())
			assert.Equal(t, tt.wantID, settings.GetInt64(settings.UserIDKey))
			if !tt.signedOut {
				require.ErrorIs(t, err, ErrAccountNotRejected)
				require.Nil(t, got)
				require.NoError(t, settings.Reload())
				if tt.wantID == 123 {
					wantToken := "old-token"
					if tt.rotated {
						wantToken = "replacement-token"
					}
					assert.Equal(t, wantToken, settings.GetString(settings.TokenKey))
					assert.Equal(t, "user@example.com", settings.GetString(settings.EmailKey))
					assert.Equal(t, "jwt-token", settings.GetString(settings.JwtTokenKey))
					assert.True(t, settings.IsPro())
					cached.LegacyToken, cached.LegacyUserData.Token = wantToken, wantToken
					var stored UserData
					require.NoError(t, settings.GetStruct(settings.UserDataKey, &stored))
					assert.True(t, proto.Equal(cached, &stored))
				} else {
					assert.Equal(t, "fresh-token", settings.GetString(settings.TokenKey))
					if tt.signInDuringCreate != nil {
						assert.Equal(t, []byte("fresh-salt"), ac.getSaltCached())
						assert.True(t, settings.GetBool(settings.OAuthLoginKey))
					}
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantID, got.LegacyID)
			if tt.wantID == 0 {
				assert.Empty(t, settings.GetString(settings.TokenKey))
			} else {
				assert.Equal(t, "anonymous-token", settings.GetString(settings.TokenKey))
			}
			assert.Empty(t, settings.GetString(settings.EmailKey))
			assert.Empty(t, settings.GetString(settings.JwtTokenKey))
			assert.False(t, settings.GetBool(settings.OAuthLoginKey))
			assert.False(t, settings.IsPro())
		})
	}
}
