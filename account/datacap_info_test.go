package account

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/settings"
)

func TestDataCapInfoSendsLocation(t *testing.T) {
	require.NoError(t, settings.InitSettings(t.TempDir()))
	t.Cleanup(settings.Reset)
	require.NoError(t, settings.Set(settings.TimeZoneKey, "Asia/Tehran"))
	common.SetPublicIP("203.0.113.7")
	t.Cleanup(func() { common.SetPublicIP("") })

	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"enabled":false}`))
	}))
	defer srv.Close()
	a := &Client{httpClient: srv.Client(), authURL: srv.URL, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	_, err := a.DataCapInfo(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.7", got.Get(common.ClientIPHeader))
	assert.Equal(t, "Asia/Tehran", got.Get(common.TimeZoneHeader))
}
