package servers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"

	"github.com/getlantern/radiance/internal"
	"github.com/getlantern/radiance/internal/hostaccess"
	rlog "github.com/getlantern/radiance/log"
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
	out, detours, err := WithDetours(httpOut("proxy", "d"), byTag(bad))
	require.NoError(t, err)
	srv := &Server{Tag: "proxy", Options: out, Detours: detours}
	require.NoError(t, srv.CheckDetours(), "a well-formed chain, so only host access can refuse it")
	assert.ErrorIs(t, srv.CheckHostAccess(), hostaccess.ErrDenied)
}

func tags(os []option.Outbound) []string {
	var ts []string
	for _, o := range os {
		ts = append(ts, o.Tag)
	}
	return ts
}

// Servers with detours are saved apart from the others, so a build from
// before Detours never reads one, and load back with them.
func TestDetouredServersAreSavedApart(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(dir, rlog.NoOpLogger())
	require.NoError(t, err)
	out, detours, err := WithDetours(httpOut("shaped", "g"), byTag(glamourOut("g", `{}`, "")))
	require.NoError(t, err)
	require.NoError(t, mgr.AddServers(ServerList{Servers: []*Server{
		{Tag: "shaped", Type: C.TypeHTTP, IsLantern: true, Options: out, Detours: detours},
		{Tag: "plain", Type: C.TypeHTTP, IsLantern: true, Options: httpOut("plain", "")},
	}}, false))

	mainFile, err := os.ReadFile(filepath.Join(dir, internal.ServersFileName))
	require.NoError(t, err)
	assert.NotContains(t, string(mainFile), "shaped", "an older build would read it")
	assert.Contains(t, string(mainFile), "plain")

	again, err := NewManager(dir, rlog.NoOpLogger())
	require.NoError(t, err)
	got, ok := again.GetServerByTag("shaped")
	require.True(t, ok)
	require.Len(t, got.Detours, 1)
	assert.Equal(t, detours[0].Tag, got.Detours[0].Tag)
	_, ok = again.GetServerByTag("plain")
	assert.True(t, ok)
}

// The detour file loads even when the main file is missing, as a crash
// between the first save's two writes leaves it.
func TestDetourServersLoadWithoutTheMainFile(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(dir, rlog.NoOpLogger())
	require.NoError(t, err)
	out, detours, err := WithDetours(httpOut("shaped", "g"), byTag(glamourOut("g", `{}`, "")))
	require.NoError(t, err)
	require.NoError(t, mgr.AddServers(ServerList{Servers: []*Server{
		{Tag: "shaped", Type: C.TypeHTTP, IsLantern: true, Options: out, Detours: detours},
	}}, false))
	require.NoError(t, os.Remove(filepath.Join(dir, internal.ServersFileName)))

	again, err := NewManager(dir, rlog.NoOpLogger())
	require.NoError(t, err)
	_, ok := again.GetServerByTag("shaped")
	assert.True(t, ok)
}

// A legacy main file's migration saves before the detour file is read
// otherwise; the detoured servers survive it.
func TestDetourServersSurviveALegacyMainFile(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(dir, rlog.NoOpLogger())
	require.NoError(t, err)
	out, detours, err := WithDetours(httpOut("shaped", "g"), byTag(glamourOut("g", `{}`, "")))
	require.NoError(t, err)
	require.NoError(t, mgr.AddServers(ServerList{Servers: []*Server{
		{Tag: "shaped", Type: C.TypeHTTP, IsLantern: true, Options: out, Detours: detours},
	}}, false))
	require.NoError(t, os.WriteFile(filepath.Join(dir, internal.ServersFileName), []byte(`{"lantern":{}}`), 0o600))

	again, _ := NewManager(dir, rlog.NoOpLogger())
	require.NotNil(t, again)
	_, ok := again.GetServerByTag("shaped")
	assert.True(t, ok, "the legacy migration's save lost the detoured servers")
	third, _ := NewManager(dir, rlog.NoOpLogger())
	require.NotNil(t, third)
	_, ok = third.GetServerByTag("shaped")
	assert.True(t, ok, "the detour file was overwritten")
}

// When the main file holds its own copy of a detoured server, the detour
// file's wins, on every start, with nothing written on load.
func TestDetourCopyWins(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(dir, rlog.NoOpLogger())
	require.NoError(t, err)
	out, detours, err := WithDetours(httpOut("shaped", "g"), byTag(glamourOut("g", `{}`, "")))
	require.NoError(t, err)
	require.NoError(t, mgr.AddServers(ServerList{Servers: []*Server{
		{Tag: "shaped", Type: C.TypeHTTP, IsLantern: true, Options: out, Detours: detours},
	}}, false))
	plain, err := json.Marshal([]*Server{{Tag: "shaped", Type: C.TypeHTTP, IsLantern: true, Options: httpOut("shaped", "")}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, internal.ServersFileName), plain, 0o600))

	for range 2 {
		again, err := NewManager(dir, rlog.NoOpLogger())
		require.NoError(t, err)
		got, ok := again.GetServerByTag("shaped")
		require.True(t, ok)
		assert.Len(t, got.Detours, 1)
	}
}

// Only detours tagged by their content, in a chain the server dials through,
// pass: a detour under any other tag could take that outbound over.
func TestCheckDetours(t *testing.T) {
	out, detours, err := WithDetours(httpOut("p", "g"), byTag(glamourOut("g", `{}`, "")))
	require.NoError(t, err)
	good := &Server{Tag: "p", Options: out, Detours: detours}
	require.NoError(t, good.CheckDetours())
	require.NoError(t, good.CheckHostAccess())

	// A source tag holding ~ itself still checks.
	tilde, tildeDetours, err := WithDetours(httpOut("p", "glamour~sg"), byTag(glamourOut("glamour~sg", `{}`, "")))
	require.NoError(t, err)
	assert.NoError(t, (&Server{Tag: "p", Options: tilde, Detours: tildeDetours}).CheckDetours())

	hijack := glamourOut("manual", `{}`, "")
	for name, srv := range map[string]*Server{
		"another outbound's tag": {Tag: "p", Options: httpOut("p", "manual"), Detours: []option.Outbound{hijack}},
		"tag not from content": {Tag: "p", Options: httpOut("p", "g~000000000000"),
			Detours: []option.Outbound{glamourOut("g~000000000000", `{}`, "")}},
		"content changed under the tag": {Tag: "p", Options: out,
			Detours: []option.Outbound{glamourOut(detours[0].Tag, `{"rules":[9]}`, "")}},
		"server not dialing through it": {Tag: "p", Options: httpOut("p", ""), Detours: detours},
	} {
		assert.Error(t, srv.CheckDetours(), name)
		assert.Error(t, srv.CheckHostAccess(), name)
	}
}

// A detour file that exists but can't be read is left alone by saves, so a
// legacy main file's migration doesn't replace servers it never read.
func TestUnreadableDetourFileIsNotOverwritten(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the file stays readable: mode bits don't stop reads on Windows, nor for root")
	}
	dir := t.TempDir()
	detourFile := filepath.Join(dir, internal.DetourServersFileName)
	require.NoError(t, os.WriteFile(detourFile, []byte(`[]`), 0o000))
	require.NoError(t, os.WriteFile(filepath.Join(dir, internal.ServersFileName), []byte(`{"lantern":{}}`), 0o600))
	mgr, err := NewManager(dir, rlog.NoOpLogger())
	require.Error(t, err)
	require.NotNil(t, mgr)
	info, err := os.Stat(detourFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0), info.Mode().Perm(), "the unread detour file was replaced")
}

// A user server can't take a detour's tag shape, so it never competes with a
// Lantern server's detour for its tag.
func TestUserServersCantUseDetourTags(t *testing.T) {
	_, detours, err := WithDetours(httpOut("p", "g"), byTag(glamourOut("g", `{}`, "")))
	require.NoError(t, err)
	assert.True(t, IsDetourTag(detours[0].Tag))
	for _, tag := range []string{"g", "g~", "g~0123456789a", "g~0123456789ABC", "g~0123456789abcd"} {
		assert.False(t, IsDetourTag(tag), tag)
	}
	mgr, err := NewManager(t.TempDir(), rlog.NoOpLogger())
	require.NoError(t, err)
	err = mgr.AddServers(ServerList{Servers: []*Server{{Tag: detours[0].Tag, Type: C.TypeHTTP, Options: httpOut(detours[0].Tag, "")}}}, false)
	assert.ErrorIs(t, err, ErrReservedTag)
}

// A server can't carry a detour under its own tag: the two couldn't both be
// in a box.
func TestServerUnderItsDetoursTag(t *testing.T) {
	pool := byTag(glamourOut("g", `{}`, ""))
	_, detours, err := WithDetours(httpOut("p", "g"), pool)
	require.NoError(t, err)
	h := detours[0].Tag
	_, _, err = WithDetours(httpOut(h, "g"), pool)
	assert.Error(t, err, "a server tagged like its detour was given one")
	self := &Server{Tag: h, Options: httpOut(h, h), Detours: detours}
	assert.Error(t, self.CheckDetours())
}
