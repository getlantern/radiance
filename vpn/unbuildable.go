package vpn

import (
	"log/slog"
	"regexp"
	"slices"
	"strconv"

	lbA "github.com/getlantern/lantern-box/adapter"
	O "github.com/sagernet/sing-box/option"
)

// unbuildable matches the error sing-box returns when one configured outbound
// or endpoint fails to construct.
var unbuildable = regexp.MustCompile(`initialize (outbound|endpoint)\[(\d+)\]`)

// unbuildableServer reports the kind ("outbound" or "endpoint"), position in
// boxOptions.Options and tag of the server whose construction err reports, for
// a box built from options. It reports false when err names no outbound or
// endpoint, names one the config didn't provide, such as a group the client
// built, or names a server the user chose: the selected server, or a personal
// proxy helper, which is the user's own rather than Lantern's config.
// Connecting through another server while the app shows the user's choice
// would misreport the exit, so that connect fails instead.
func unbuildableServer(boxOptions BoxOptions, options O.Options, err error) (kind string, index int, tag string, ok bool) {
	if err == nil {
		return "", 0, "", false
	}
	m := unbuildable.FindStringSubmatch(err.Error())
	if m == nil {
		return "", 0, "", false
	}
	i, convErr := strconv.Atoi(m[2])
	if convErr != nil {
		return "", 0, "", false
	}
	switch m[1] {
	case "outbound":
		if i >= len(options.Outbounds) || options.Outbounds[i].Tag == "" {
			return "", 0, "", false
		}
		tag = options.Outbounds[i].Tag
		index = slices.IndexFunc(boxOptions.Options.Outbounds, func(o O.Outbound) bool { return o.Tag == tag })
	case "endpoint":
		if i >= len(options.Endpoints) || options.Endpoints[i].Tag == "" {
			return "", 0, "", false
		}
		tag = options.Endpoints[i].Tag
		index = slices.IndexFunc(boxOptions.Options.Endpoints, func(e O.Endpoint) bool { return e.Tag == tag })
	default:
		return "", 0, "", false
	}
	if index < 0 || tag == boxOptions.InitialServer || lbA.IsHelperTag(tag) || lbA.IsReverseHelperTag(tag) {
		return "", 0, "", false
	}
	return m[1], index, tag, true
}

// withoutUnbuildableServer returns boxOptions without the server whose
// construction err reports (see unbuildableServer), and whether it dropped
// one.
func withoutUnbuildableServer(boxOptions BoxOptions, options O.Options, err error) (BoxOptions, bool) {
	kind, i, tag, ok := unbuildableServer(boxOptions, options, err)
	if !ok {
		return boxOptions, false
	}
	switch kind {
	case "outbound":
		slog.Error("Dropping a server that can't be constructed", "type", boxOptions.Options.Outbounds[i].Type, "tag", tag, "error", err)
		boxOptions.Options.Outbounds = slices.Delete(slices.Clone(boxOptions.Options.Outbounds), i, i+1)
	case "endpoint":
		slog.Error("Dropping a server that can't be constructed", "type", boxOptions.Options.Endpoints[i].Type, "tag", tag, "error", err)
		boxOptions.Options.Endpoints = slices.Delete(slices.Clone(boxOptions.Options.Endpoints), i, i+1)
	}
	return boxOptions, true
}
