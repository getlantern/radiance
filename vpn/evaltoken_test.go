package vpn

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	C "github.com/sagernet/sing-box/constant"
	O "github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"

	rlog "github.com/getlantern/radiance/log"
)

func evalService(tag, token string) O.Service {
	return O.Service{Type: lbC.TypeOutboundEval, Tag: tag, Options: &lbO.OutboundEvalServiceOptions{Token: token}}
}

func serviceTags(services []O.Service) []string {
	tags := make([]string, 0, len(services))
	for _, s := range services {
		tags = append(tags, s.Tag)
	}
	return tags
}

func TestOmitSpentEvalServices(t *testing.T) {
	other := O.Service{Type: C.TypeResolved, Tag: "resolved", Options: &O.ResolvedServiceOptions{}}
	services := []O.Service{evalService("eval", "token-a"), other}

	t.Run("nothing recorded", func(t *testing.T) {
		assert.Equal(t, []string{"eval", "resolved"}, serviceTags(omitSpentEvalServices(services, t.TempDir())))
	})
	t.Run("spent token", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, recordSpentEvalTokens(O.Options{Services: []O.Service{evalService("old", "token-a")}}, dir))

		kept := omitSpentEvalServices(services, dir)

		assert.Equal(t, []string{"resolved"}, serviceTags(kept))
		assert.Len(t, services, 2, "the config's own services are left alone")
	})
	t.Run("another token", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, recordSpentEvalTokens(O.Options{Services: []O.Service{evalService("old", "token-b")}}, dir))
		assert.Equal(t, []string{"eval", "resolved"}, serviceTags(omitSpentEvalServices(services, dir)))
	})
	t.Run("unreadable record", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, spentEvalTokensFileName), 0o700))
		assert.Equal(t, []string{"eval", "resolved"}, serviceTags(omitSpentEvalServices(services, dir)))
	})
}

func TestRecordSpentEvalTokens(t *testing.T) {
	t.Run("stores digests, never the token", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, recordSpentEvalTokens(O.Options{Services: []O.Service{evalService("eval", "secret-token")}}, dir))

		data, err := os.ReadFile(filepath.Join(dir, spentEvalTokensFileName))
		require.NoError(t, err)
		assert.NotContains(t, string(data), "secret-token")
		assert.Len(t, readSpentEvalTokens(dir), 1)
	})
	t.Run("options without a token keep the record", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, recordSpentEvalTokens(O.Options{Services: []O.Service{evalService("eval", "token-a")}}, dir))
		spent := readSpentEvalTokens(dir)

		require.NoError(t, recordSpentEvalTokens(O.Options{}, dir))
		require.NoError(t, recordSpentEvalTokens(O.Options{Services: []O.Service{evalService("eval", "")}}, dir))

		assert.Equal(t, spent, readSpentEvalTokens(dir))
	})
	t.Run("a new token replaces the record", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, recordSpentEvalTokens(O.Options{Services: []O.Service{evalService("eval", "token-a")}}, dir))
		require.NoError(t, recordSpentEvalTokens(O.Options{Services: []O.Service{evalService("eval", "token-b")}}, dir))

		services := []O.Service{evalService("a", "token-a"), evalService("b", "token-b")}
		assert.Equal(t, []string{"a"}, serviceTags(omitSpentEvalServices(services, dir)))
	})
}

func TestBuildOptions_OmitsASpentEvalService(t *testing.T) {
	dir := t.TempDir()
	options, _ := testBoxOptions(t)
	options.Services = append(options.Services, evalService("eval", "token-a"))

	opts, _, err := buildOptions(BoxOptions{BasePath: dir, Options: options})
	require.NoError(t, err)
	assert.Contains(t, serviceTags(opts.Services), "eval")

	require.NoError(t, recordSpentEvalTokens(opts, dir))
	opts, _, err = buildOptions(BoxOptions{BasePath: dir, Options: options})
	require.NoError(t, err)
	assert.NotContains(t, serviceTags(opts.Services), "eval")
}

// The eval service refuses options without its control API URLs, so the box
// fails to build before the tunnel opens a device.
func TestConnect_AFailedStartLeavesTheEvalTokenUnspent(t *testing.T) {
	dir := t.TempDir()
	options, _ := testBoxOptions(t)
	options.Services = append(options.Services, evalService("eval", "token-a"))
	c := NewVPNClient(dir, rlog.NoOpLogger(), nil)

	require.Error(t, c.Connect(context.Background(), BoxOptions{BasePath: dir, Options: options}))

	assert.Empty(t, readSpentEvalTokens(dir))
}
