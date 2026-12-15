package servers

import (
	"encoding/json"
	"strings"
	"testing"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
)

func glamourOut(tag, spec, detour string) option.Outbound {
	return option.Outbound{Type: lbC.TypeGlamour, Tag: tag, Options: &lbO.GlamourOutboundOptions{
		DialerOptions: option.DialerOptions{Detour: detour}, Spec: spec,
	}}
}

func httpOut(tag, detour string) option.Outbound {
	return option.Outbound{Type: C.TypeHTTP, Tag: tag, Options: &option.HTTPOutboundOptions{
		DialerOptions: option.DialerOptions{Detour: detour},
		ServerOptions: option.ServerOptions{Server: "192.0.2.1", ServerPort: 443},
	}}
}

func byTag(os ...option.Outbound) map[string]option.Outbound {
	m := make(map[string]option.Outbound, len(os))
	for _, o := range os {
		m[o.Tag] = o
	}
	return m
}

func TestDetourChain(t *testing.T) {
	pool := byTag(glamourOut("g1", `{}`, ""), glamourOut("g2", `{}`, "g1"), glamourOut("la", `{}`, "lb"), glamourOut("lb", `{}`, "la"))
	chain, err := DetourChain(httpOut("p", "g2"), pool)
	require.NoError(t, err)
	assert.Equal(t, []string{"g1", "g2"}, tags(chain), "deepest first")

	chain, err = DetourChain(httpOut("p", ""), pool)
	require.NoError(t, err)
	assert.Empty(t, chain)

	_, err = DetourChain(httpOut("p", "missing"), pool)
	assert.ErrorContains(t, err, "not found")
	_, err = DetourChain(httpOut("p", "la"), pool)
	assert.ErrorContains(t, err, "loops")
}

func TestWithDetoursAddressesByContent(t *testing.T) {
	g := glamourOut("glamour-sg", `{"rules":[]}`, "")
	p := httpOut("proxy", "glamour-sg")
	out, detours, err := WithDetours(p, byTag(g))
	require.NoError(t, err)
	require.Len(t, detours, 1)
	assert.True(t, strings.HasPrefix(detours[0].Tag, "glamour-sg~"), detours[0].Tag)
	assert.Equal(t, detours[0].Tag, DetourOf(out), "the copy dials through the addressed detour")
	assert.Equal(t, "proxy", out.Tag)
	assert.Equal(t, "glamour-sg", DetourOf(p), "the original is left alone")
	assert.Equal(t, "glamour-sg", g.Tag)

	_, again, err := WithDetours(httpOut("other", "glamour-sg"), byTag(g))
	require.NoError(t, err)
	assert.Equal(t, detours[0].Tag, again[0].Tag, "the same options get the same tag")

	_, changed, err := WithDetours(p, byTag(glamourOut("glamour-sg", `{"rules":[1]}`, "")))
	require.NoError(t, err)
	assert.NotEqual(t, detours[0].Tag, changed[0].Tag, "other options under the same tag get another")

	plain, none, err := WithDetours(httpOut("plain", ""), byTag(g))
	require.NoError(t, err)
	assert.Empty(t, none)
	assert.Equal(t, "plain", plain.Tag)
}

// A detour's address covers the chain under it, so a change deep in the chain
// reaches every hop above.
func TestWithDetoursChains(t *testing.T) {
	inner := glamourOut("inner", `{}`, "")
	outer := glamourOut("outer", `{}`, "inner")
	out, detours, err := WithDetours(httpOut("p", "outer"), byTag(inner, outer))
	require.NoError(t, err)
	require.Len(t, detours, 2)
	assert.Equal(t, detours[0].Tag, DetourOf(detours[1]))
	assert.Equal(t, detours[1].Tag, DetourOf(out))

	_, changed, err := WithDetours(httpOut("p", "outer"), byTag(glamourOut("inner", `{"x":1}`, ""), outer))
	require.NoError(t, err)
	assert.NotEqual(t, detours[1].Tag, changed[1].Tag, "the outer hop's tag follows the inner hop's options")
}

func TestServerDetoursRoundTrip(t *testing.T) {
	out, detours, err := WithDetours(httpOut("proxy", "g"), byTag(glamourOut("g", `{"rules":[]}`, "")))
	require.NoError(t, err)
	srv := &Server{Tag: "proxy", Type: C.TypeHTTP, IsLantern: true, Options: out, Detours: detours}
	b, err := json.Marshal(srv)
	require.NoError(t, err)
	var got Server
	require.NoError(t, json.Unmarshal(b, &got))
	require.Len(t, got.Detours, 1)
	assert.Equal(t, detours[0].Tag, got.Detours[0].Tag)
	gotOpts, ok := got.Detours[0].Options.(*lbO.GlamourOutboundOptions)
	require.True(t, ok, "%T", got.Detours[0].Options)
	assert.Equal(t, `{"rules":[]}`, gotOpts.Spec)
	assert.Equal(t, detours[0].Tag, DetourOf(got.Options.(option.Outbound)))

	want := srv.Detours[0].Tag
	cl := srv.Clone()
	cl.Detours[0].Tag = "changed"
	assert.Equal(t, want, srv.Detours[0].Tag, "Clone shares no detours")
}

func TestCheckHostAccessCoversDetours(t *testing.T) {
	bad := option.Outbound{Type: C.TypeDirect, Tag: "d", Options: &option.DirectOutboundOptions{
		DialerOptions: option.DialerOptions{AbstractDialerOptions: option.AbstractDialerOptions{ProtectPath: "/tmp/x"}},
	}}
	srv := &Server{Tag: "proxy", Options: httpOut("proxy", "d"), Detours: []option.Outbound{bad}}
	assert.Error(t, srv.CheckHostAccess())
}

func tags(os []option.Outbound) []string {
	var ts []string
	for _, o := range os {
		ts = append(ts, o.Tag)
	}
	return ts
}

// A server with detours is stored so a reader from before Detours sees a
// server with no options, and skips it, rather than one naming a detour it
// would build without.
func TestServerWithDetoursHidesItsOutboundFromOlderReaders(t *testing.T) {
	out, detours, err := WithDetours(httpOut("proxy", "g"), byTag(glamourOut("g", `{}`, "")))
	require.NoError(t, err)
	b, err := json.Marshal(&Server{Tag: "proxy", Type: C.TypeHTTP, IsLantern: true, Options: out, Detours: detours})
	require.NoError(t, err)
	var older map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(b, &older))
	assert.NotContains(t, older, "outbound", "an older reader would build this outbound")
	assert.NotContains(t, older, "endpoint")

	plain, err := json.Marshal(&Server{Tag: "p", Type: C.TypeHTTP, IsLantern: true, Options: httpOut("p", "")})
	require.NoError(t, err)
	assert.Contains(t, string(plain), `"outbound"`, "a server without detours is stored as before")
}
