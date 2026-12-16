package account

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/1Password/srp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/getlantern/radiance/account/protos"
	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/events"
	"github.com/getlantern/radiance/log"
)

// testServer holds server-side SRP state for the mock auth server.
type testServer struct {
	loginResponse                                *protos.LoginResponse
	salt                                         map[string][]byte
	verifier                                     []byte
	cache                                        map[string]string
	paymentRedirectIdempotencyKey                string
	paymentRedirectHasIdempotencyKey             bool
	paymentRedirectCouponCode                    string
	paymentRedirectHasCouponCode                 bool
	paymentRedirectAppVersion                    string
	paymentRedirectLibraryVersion                string
	subscriptionPaymentRedirectIdempotencyKey    string
	subscriptionPaymentRedirectHasIdempotencyKey bool
	subscriptionPaymentRedirectCouponCode        string
	subscriptionPaymentRedirectHasCouponCode     bool
	stripeSubscriptionCouponCode                 string
	stripeSubscriptionHasCouponCode              bool
	referralAttachV1Code                         string
	referralAttachV1Error                        string
	referralAttachV2Code                         string
	referralAttachV2Channel                      string
	referralAttachV2Error                        string
	paymentRedirectResponse                      any
}

func writeProtoResponse(w http.ResponseWriter, msg proto.Message) {
	data, err := proto.Marshal(msg)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.Write(data)
}

func readProtoRequest(r *http.Request, msg proto.Message) error {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	return proto.Unmarshal(data, msg)
}

func writeJSONResponse(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func newTestServer(t *testing.T) (*httptest.Server, *testServer) {
	state := &testServer{
		salt:  make(map[string][]byte),
		cache: make(map[string]string),
		loginResponse: &protos.LoginResponse{
			Success:        true,
			LegacyUserData: &protos.LoginResponse_UserData{DeviceID: "deviceId"},
		},
	}
	mux := http.NewServeMux()

	// Auth endpoints
	mux.HandleFunc("/users/salt", func(w http.ResponseWriter, r *http.Request) {
		email := r.URL.Query().Get("email")
		salt := state.salt[email]
		if salt == nil {
			salt = []byte("salt")
		}
		writeProtoResponse(w, &protos.GetSaltResponse{Salt: salt})
	})

	mux.HandleFunc("/users/signup", func(w http.ResponseWriter, r *http.Request) {
		var req protos.SignupRequest
		if err := readProtoRequest(r, &req); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		state.salt[req.Email] = req.Salt
		state.verifier = req.Verifier
		writeProtoResponse(w, &protos.SignupResponse{})
	})

	mux.HandleFunc("/users/prepare", func(w http.ResponseWriter, r *http.Request) {
		var req protos.PrepareRequest
		if err := readProtoRequest(r, &req); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		A := big.NewInt(0).SetBytes(req.A)
		verifier := big.NewInt(0).SetBytes(state.verifier)
		server := srp.NewSRPServer(srp.KnownGroups[srp.RFC5054Group3072], verifier, nil)
		if err := server.SetOthersPublic(A); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		B := server.EphemeralPublic()
		if B == nil {
			http.Error(w, "cannot generate B", 500)
			return
		}
		if _, err := server.Key(); err != nil {
			http.Error(w, "cannot generate key", 500)
			return
		}
		proof, err := server.M(state.salt[req.Email], req.Email)
		if err != nil {
			http.Error(w, "cannot generate proof", 500)
			return
		}
		serverState, _ := server.MarshalBinary()
		state.cache[req.Email] = hex.EncodeToString(serverState)
		writeProtoResponse(w, &protos.PrepareResponse{B: B.Bytes(), Proof: proof})
	})

	mux.HandleFunc("/users/login", func(w http.ResponseWriter, r *http.Request) {
		writeProtoResponse(w, state.loginResponse)
	})

	// Simple auth endpoints that return empty responses
	for _, path := range []string{
		"/users/signup/resend/email",
		"/users/signup/complete/email",
		"/users/recovery/start/email",
		"/users/recovery/complete/email",
		"/users/change_email",
		"/users/change_email/complete/email",
		"/users/delete",
		"/users/logout",
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			writeProtoResponse(w, &protos.EmptyResponse{})
		})
	}

	mux.HandleFunc("/users/recovery/validate/email", func(w http.ResponseWriter, r *http.Request) {
		writeProtoResponse(w, &protos.ValidateRecoveryCodeResponse{Valid: true})
	})

	// Pro server endpoints
	mux.HandleFunc("/user-create", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, UserDataResponse{
			BaseResponse: &protos.BaseResponse{},
			LoginResponse_UserData: &protos.LoginResponse_UserData{
				UserId: 123,
				Token:  "test-token",
			},
		})
	})

	mux.HandleFunc("/user-data", func(w http.ResponseWriter, r *http.Request) {
		var provider string
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			info, err := decodeJWT(token)
			if err != nil {
				http.Error(w, "invalid callback", http.StatusUnauthorized)
				return
			}
			provider = info.OAuthProvider
		}
		writeJSONResponse(w, UserDataResponse{
			OAuthProvider: provider,
			BaseResponse:  &protos.BaseResponse{},
			LoginResponse_UserData: &protos.LoginResponse_UserData{
				UserId: 123,
				Token:  "test-token",
			},
		})
	})

	mux.HandleFunc("/user-link-remove", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{
			"userID": 123,
			"token":  "token",
		})
	})

	mux.HandleFunc("/referral-attach", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Code string `json:"code"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		state.referralAttachV1Code = body.Code
		writeProtoResponse(w, &protos.BaseResponse{Error: state.referralAttachV1Error})
	})

	mux.HandleFunc("/referral-attach-v2", func(w http.ResponseWriter, r *http.Request) {
		state.referralAttachV2Channel = r.URL.Query().Get("distributionChannel")
		var body struct {
			Code string `json:"code"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		state.referralAttachV2Code = body.Code
		writeJSONResponse(w, ReferralAttachResponse{
			BaseResponse: &protos.BaseResponse{Error: state.referralAttachV2Error},
			Code:         body.Code,
			DiscountPct:  20,
			Type:         "affiliate",
			Plans:        []*protos.Plan{{Id: "1y-usd-10", Description: "Pro Plan"}},
		})
	})

	// Subscription endpoints
	mux.HandleFunc("/plans-v5", func(w http.ResponseWriter, r *http.Request) {
		// The pro server's requireUser middleware rejects anonymous plan requests.
		if r.Header.Get(common.UserIDHeader) == "" {
			writeJSONResponse(w, SubscriptionPlans{
				BaseResponse: &protos.BaseResponse{Error: "Bad input: request should provide an integer User ID"},
			})
			return
		}
		writeJSONResponse(w, SubscriptionPlans{
			BaseResponse: &protos.BaseResponse{},
			Plans:        []*protos.Plan{{Id: "1y-usd-10", Description: "Pro Plan"}},
		})
	})

	mux.HandleFunc("/subscription-payment-redirect", func(w http.ResponseWriter, r *http.Request) {
		values := r.URL.Query()
		state.subscriptionPaymentRedirectIdempotencyKey = values.Get("idempotencyKey")
		_, state.subscriptionPaymentRedirectHasIdempotencyKey = values["idempotencyKey"]
		state.subscriptionPaymentRedirectCouponCode = values.Get("couponCode")
		_, state.subscriptionPaymentRedirectHasCouponCode = values["couponCode"]
		writeJSONResponse(w, map[string]string{"redirect": "https://example.com/redirect"})
	})

	mux.HandleFunc("/payment-redirect", func(w http.ResponseWriter, r *http.Request) {
		values := r.URL.Query()
		state.paymentRedirectAppVersion = r.Header.Get(common.AppVersionHeader)
		state.paymentRedirectLibraryVersion = r.Header.Get(common.VersionHeader)
		state.paymentRedirectIdempotencyKey = values.Get("idempotencyKey")
		_, state.paymentRedirectHasIdempotencyKey = values["idempotencyKey"]
		state.paymentRedirectCouponCode = values.Get("couponCode")
		_, state.paymentRedirectHasCouponCode = values["couponCode"]
		resp := state.paymentRedirectResponse
		if resp == nil {
			resp = map[string]string{"redirect": "https://example.com/redirect"}
		}
		writeJSONResponse(w, resp)
	})

	mux.HandleFunc("/stripe-subscription", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		state.stripeSubscriptionCouponCode, state.stripeSubscriptionHasCouponCode = body["couponCode"]
		writeJSONResponse(w, SubscriptionResponse{
			CustomerID:     "cus_123",
			SubscriptionID: "sub_123",
			ClientSecret:   "secret",
		})
	})

	mux.HandleFunc("/purchase-apple-subscription-v2", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, VerifySubscriptionResponse{
			Status:         "active",
			SubscriptionID: "sub_1234567890",
		})
	})

	restoreHandler := func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, RestoreSubscriptionResponse{
			Status:          "active",
			ActualUserID:    1234,
			ActualUserToken: "token",
		})
	}
	mux.HandleFunc("/restore-googleplay-subscription", restoreHandler)
	mux.HandleFunc("/restore-apple-subscription", restoreHandler)

	mux.HandleFunc("/purchase", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, PurchaseResponse{
			BaseResponse:  &protos.BaseResponse{},
			PaymentStatus: "completed",
		})
	})

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, state
}

func newTestClient(t *testing.T) (*Client, *testServer) {
	ts, state := newTestServer(t)
	settings.InitSettings(t.TempDir())
	t.Cleanup(settings.Reset)
	return &Client{
		httpClient: ts.Client(),
		logger:     log.NoOpLogger(),
		proURL:     ts.URL,
		authURL:    ts.URL,
		saltPath:   filepath.Join(t.TempDir(), saltFileName),
	}, state
}

// newTestClientWithSRP creates a test client and pre-registers an email/password on the mock server.
func newTestClientWithSRP(t *testing.T, email, password string) (*Client, *testServer) {
	ac, state := newTestClient(t)

	salt, err := generateSalt()
	require.NoError(t, err)

	encKey, err := generateEncryptedKey(password, email, salt)
	require.NoError(t, err)

	srpClient := srp.NewSRPClient(srp.KnownGroups[group], encKey, nil)
	verifierKey, err := srpClient.Verifier()
	require.NoError(t, err)

	state.salt[email] = salt
	state.verifier = verifierKey.Bytes()
	ac.salt = salt

	return ac, state
}

func TestSignUp(t *testing.T) {
	ac, _ := newTestClient(t)
	settings.Set(settings.TokenKey, "test-token")
	settings.Set(settings.UserIDKey, "123")
	salt, signupResponse, err := ac.SignUp(context.Background(), "test@example.com", "password")
	assert.NoError(t, err)
	assert.NotNil(t, salt)
	assert.NotNil(t, signupResponse)
}

func TestSignupEmailResendCode(t *testing.T) {
	ac, _ := newTestClient(t)
	ac.salt = []byte("salt")
	err := ac.SignupEmailResendCode(context.Background(), "test@example.com")
	assert.NoError(t, err)
}

func TestSignupEmailConfirmation(t *testing.T) {
	ac, _ := newTestClient(t)
	err := ac.SignupEmailConfirmation(context.Background(), "test@example.com", "code")
	assert.NoError(t, err)
}

func TestLogin(t *testing.T) {
	email := "test@example.com"
	ac, _ := newTestClientWithSRP(t, email, "password")
	// Clear cached salt to test the full flow (getSalt → srpLogin)
	ac.salt = nil
	_, err := ac.Login(context.Background(), email, "password")
	assert.NoError(t, err)
}

func TestLogout(t *testing.T) {
	ac, _ := newTestClient(t)
	settings.Set(settings.DeviceIDKey, "deviceId")
	_, err := ac.Logout(context.Background(), "test@example.com")
	assert.NoError(t, err)
}

func TestLogoutOmitsCredentials(t *testing.T) {
	const (
		legacyToken = "legacy-token-value"
		jwtToken    = "jwt-token-value"
	)
	ac, _ := newTestClient(t)
	settings.Set(settings.DeviceIDKey, "deviceId")
	settings.Set(settings.TokenKey, legacyToken)
	settings.Set(settings.JwtTokenKey, jwtToken)

	var buf bytes.Buffer
	ac.logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	_, err := ac.Logout(context.Background(), "test@example.com")
	require.NoError(t, err)
	for _, secret := range []string{legacyToken, jwtToken, "test@example.com", "deviceId"} {
		assert.NotContains(t, buf.String(), secret, "credential or PII leaked into the log")
	}
	assert.Contains(t, buf.String(), "Logout request")
}

func TestStartRecoveryByEmail(t *testing.T) {
	ac, _ := newTestClient(t)
	err := ac.StartRecoveryByEmail(context.Background(), "test@example.com")
	assert.NoError(t, err)
}

func TestCompleteRecoveryByEmail(t *testing.T) {
	ac, _ := newTestClient(t)
	err := ac.CompleteRecoveryByEmail(context.Background(), "test@example.com", "newPassword", "code")
	assert.NoError(t, err)
}

func TestValidateEmailRecoveryCode(t *testing.T) {
	ac, _ := newTestClient(t)
	err := ac.ValidateEmailRecoveryCode(context.Background(), "test@example.com", "code")
	assert.NoError(t, err)
}

func TestVerifyPassword(t *testing.T) {
	email := "test@example.com"
	ac, _ := newTestClientWithSRP(t, email, "password")
	proof, err := ac.VerifyPassword(context.Background(), email, "password")
	assert.NoError(t, err)
	assert.NotEmpty(t, proof)
}

func TestVerifyPassword_WrongPassword(t *testing.T) {
	email := "test@example.com"
	ac, _ := newTestClientWithSRP(t, email, "password")
	proof, err := ac.VerifyPassword(context.Background(), email, "wrong-password")
	assert.Error(t, err)
	assert.Nil(t, proof)
}

func TestStartChangeEmail(t *testing.T) {
	email := "test@example.com"
	ac, _ := newTestClientWithSRP(t, email, "password")
	settings.Set(settings.EmailKey, email)
	err := ac.StartChangeEmail(context.Background(), "new@example.com", "password")
	assert.NoError(t, err)
}

func TestCompleteChangeEmail(t *testing.T) {
	ac, _ := newTestClient(t)
	settings.Set(settings.EmailKey, "old@example.com")
	err := ac.CompleteChangeEmail(context.Background(), "new@example.com", "password", "code")
	assert.NoError(t, err)
}

func TestDeleteAccount(t *testing.T) {
	email := "test@example.com"
	ac, _ := newTestClientWithSRP(t, email, "password")
	settings.Set(settings.DeviceIDKey, "deviceId")
	_, err := ac.DeleteAccount(context.Background(), email, "password")
	assert.NoError(t, err)
}

func TestOAuthLoginUrl(t *testing.T) {
	ac, _ := newTestClient(t)
	require.NoError(t, settings.Set(settings.OAuthProviderKey, "apple"))
	url, err := ac.OAuthLoginURL(context.Background(), "google")
	assert.NoError(t, err)
	assert.NotEmpty(t, url)
	assert.Equal(t, "apple", settings.GetString(settings.OAuthProviderKey))
}

func TestOAuthLoginCallback(t *testing.T) {
	ac, _ := newTestClient(t)
	settings.Set(settings.DeviceIDKey, "deviceId")
	ac.setData(&UserData{
		LegacyID: 456, Token: "old-jwt",
		Devices:        []*protos.LoginResponse_Device{{Id: "old-device"}},
		LegacyUserData: &protos.LoginResponse_UserData{UserId: 456},
	})

	mockToken := mockJWT(t, map[string]any{"email": "test@example.com", "oauth_provider": "google", "legacy_user_id": 123, "legacy_token": "test-token"})
	profile := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer "+mockToken, r.Header.Get("Authorization"))
		writeJSONResponse(w, UserDataResponse{OAuthProvider: "google", LoginResponse_UserData: &protos.LoginResponse_UserData{UserId: 123}})
	}))
	t.Cleanup(profile.Close)
	ac.proURL = profile.URL

	_, err := ac.OAuthLoginURL(t.Context(), "google")
	require.NoError(t, err)
	require.NoError(t, settings.Set(settings.SkipDeviceRecoveryKey, true))
	observed := make(chan settings.Settings, 4)
	sub := events.Subscribe(func(UserChangeEvent) { observed <- settings.GetAll() })
	t.Cleanup(sub.Unsubscribe)
	data, err := ac.OAuthLoginCallback(context.Background(), mockToken)
	assert.NoError(t, err)
	require.NotNil(t, data)
	assert.EqualValues(t, 123, data.LegacyID)
	assert.Equal(t, "test-token", data.LegacyToken)
	assert.Equal(t, data.LegacyToken, data.LegacyUserData.Token)
	assert.Equal(t, "free", data.LegacyUserData.UserLevel)
	assert.True(t, data.EmailConfirmed)
	assert.Equal(t, "test@example.com", data.LegacyUserData.Email)
	assert.Equal(t, data.LegacyUserData.Email, settings.GetString(settings.EmailKey))
	select {
	case snapshot := <-observed:
		assert.Equal(t, settings.GetAll(), snapshot)
	case <-time.After(3 * time.Second):
		t.Fatal("no account change after OAuth sign-in")
	}
	assert.False(t, settings.GetBool(settings.SkipDeviceRecoveryKey))
	assert.Equal(t, mockToken, settings.GetString(settings.JwtTokenKey))
	assert.Equal(t, "google", settings.GetString(settings.OAuthProviderKey))
	assert.Empty(t, settings.GetString(settings.PendingOAuthProviderKey))
	devices, err := settings.Devices()
	require.NoError(t, err)
	assert.Empty(t, devices)
}

func TestOAuthLoginCallbackPreservesAccountOnProfileFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		profileID int64
		wantError string
	}{
		{"unavailable", http.StatusServiceUnavailable, 0, "503"},
		{"different account", http.StatusOK, 789, "does not match"},
		{"missing identity", http.StatusOK, 0, "no user data"},
		{"provider not confirmed", http.StatusOK, 456, "confirm the OAuth provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ac, _ := newTestClient(t)
			active, err := ac.NewUser(t.Context())
			require.NoError(t, err)
			_, err = ac.OAuthLoginURL(t.Context(), "google")
			require.NoError(t, err)
			before := settings.GetAll()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "456", r.Header.Get(common.UserIDHeader))
				assert.Equal(t, "candidate-token", r.Header.Get(common.ProTokenHeader))
				assert.Equal(t, active.LegacyID, settings.GetInt64(settings.UserIDKey))
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					return
				}
				writeJSONResponse(w, UserDataResponse{LoginResponse_UserData: &protos.LoginResponse_UserData{UserId: tc.profileID}})
			}))
			t.Cleanup(srv.Close)
			ac.proURL = srv.URL
			token := mockJWT(t, map[string]any{"email": "candidate@example.com", "oauth_provider": "google", "legacy_user_id": 456, "legacy_token": "candidate-token"})
			_, err = ac.OAuthLoginCallback(t.Context(), token)
			require.ErrorContains(t, err, tc.wantError)
			require.Equal(t, before, settings.GetAll())
		})
	}
}

func TestOAuthLoginCallbackWithDeferredSettingsSave(t *testing.T) {
	ac, _ := newTestClient(t)
	settings.Reset()
	dir := t.TempDir()
	require.NoError(t, settings.InitSettings(dir))
	_, err := ac.OAuthLoginURL(t.Context(), "google")
	require.NoError(t, err)
	// A directory in place of the file prevents a save, even when tests run as root.
	path := filepath.Join(dir, "settings.json")
	require.NoError(t, os.Rename(path, path+".saved"))
	require.NoError(t, os.Mkdir(path, 0700))

	changes := make(chan struct{}, 1)
	sub := events.Subscribe(func(UserChangeEvent) { changes <- struct{}{} })
	t.Cleanup(sub.Unsubscribe)
	token := mockJWT(t, map[string]any{"email": "test@example.com", "oauth_provider": "google", "legacy_user_id": 123, "legacy_token": "test-token"})
	user, err := ac.OAuthLoginCallback(t.Context(), token)
	require.NoError(t, err)
	require.EqualValues(t, 123, user.LegacyID)
	require.Equal(t, token, settings.GetString(settings.JwtTokenKey))
	select {
	case <-changes:
	case <-time.After(3 * time.Second):
		t.Fatal("missing account-change event after deferred save")
	}

	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(path+".saved", path))
	require.NoError(t, settings.Set(settings.LogLevelKey, "info"))
	settings.Reset()
	require.NoError(t, settings.InitSettings(dir))
	require.EqualValues(t, 123, settings.GetInt64(settings.UserIDKey))
	require.Equal(t, token, settings.GetString(settings.JwtTokenKey))
}

func TestOAuthLoginCallback_InvalidToken(t *testing.T) {
	ac, _ := newTestClient(t)

	_, err := ac.OAuthLoginCallback(context.Background(), "invalid-token")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "error decoding JWT")
}

// mockJWT builds an unsigned JWT from the given claims; decodeJWT uses
// ParseUnverified, so the fake signature is never checked.
func mockJWT(t *testing.T, claims map[string]any) string {
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".test"
}

func TestOAuthDeviceLimitCallback(t *testing.T) {
	ac, _ := newTestClient(t)

	token := mockJWT(t, map[string]any{
		"email":          "test@example.com",
		"legacy_user_id": 12345,
		"legacy_token":   "test-token",
	})
	err := ac.OAuthDeviceLimitCallback(context.Background(), token)
	require.ErrorIs(t, err, ErrDeviceLimitClient)
	assert.Zero(t, settings.GetInt64(settings.UserIDKey))
	assert.Empty(t, settings.GetString(settings.TokenKey))
}

func TestOAuthDeviceLimitCallback_InvalidToken(t *testing.T) {
	ac, _ := newTestClient(t)

	err := ac.OAuthDeviceLimitCallback(context.Background(), "invalid-token")
	assert.ErrorIs(t, err, ErrInvalidToken)
	assert.Contains(t, err.Error(), "error decoding JWT")
}

func TestOAuthDeviceLimitCallback_MissingIdentity(t *testing.T) {
	ac, _ := newTestClient(t)

	token := mockJWT(t, map[string]any{"email": "test@example.com"})
	err := ac.OAuthDeviceLimitCallback(context.Background(), token)
	assert.ErrorIs(t, err, ErrInvalidToken)
	assert.Contains(t, err.Error(), "missing the account identity")
}

func TestReferralAttach_EmptyChannelUsesV1(t *testing.T) {
	ac, ts := newTestClient(t)
	resp, err := ac.ReferralAttach(context.Background(), "AFF123", "")
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "AFF123", ts.referralAttachV1Code)
	assert.Empty(t, ts.referralAttachV2Code)
}

func TestReferralAttach_V1Error(t *testing.T) {
	ac, ts := newTestClient(t)
	ts.referralAttachV1Error = "invalid code"
	resp, err := ac.ReferralAttach(context.Background(), "BAD", "")
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "invalid code")
}

func TestReferralAttach_ChannelUsesV2(t *testing.T) {
	ac, ts := newTestClient(t)
	resp, err := ac.ReferralAttach(context.Background(), "AFF123", "store")
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, "AFF123", ts.referralAttachV2Code)
	assert.Equal(t, "store", ts.referralAttachV2Channel)
	assert.Empty(t, ts.referralAttachV1Code)
	assert.Equal(t, "AFF123", resp.Code)
	assert.Equal(t, 20, resp.DiscountPct)
	assert.Equal(t, "affiliate", resp.Type)
	assert.NotEmpty(t, resp.Plans)
}

func TestReferralAttach_V2Error(t *testing.T) {
	ac, ts := newTestClient(t)
	ts.referralAttachV2Error = "invalid code"
	resp, err := ac.ReferralAttach(context.Background(), "BAD", "store")
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "invalid code")
}
