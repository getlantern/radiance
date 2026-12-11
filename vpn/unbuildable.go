package vpn

import (
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"

	lbA "github.com/getlantern/lantern-box/adapter"

	"github.com/getlantern/radiance/internal/hostaccess"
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
// one. The server also leaves every smart-routing group that named it.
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
	// Smart-routing groups name their member servers; a group left pointing at
	// the dropped one would fail the rebuild. buildOptions skips a rule left
	// with no members.
	if len(boxOptions.SmartRouting) > 0 {
		rules := slices.Clone(boxOptions.SmartRouting)
		for i := range rules {
			rules[i].Outbounds = slices.DeleteFunc(slices.Clone(rules[i].Outbounds), func(t string) bool {
				return strings.TrimSpace(t) == tag
			})
		}
		boxOptions.SmartRouting = rules
	}
	return boxOptions, true
}

// hasSelectableServer reports whether boxOptions still has a server the
// selectors can use: one buildOptions keeps (allowedOutbounds and
// allowedEndpoints) and mergeAndCollectTags counts as selectable.
func hasSelectableServer(boxOptions BoxOptions) bool {
	selectable := func(tag string) bool {
		return !slices.Contains(reservedTags, tag) && !slices.Contains(boxOptions.NonSelectableOutbounds, tag)
	}
	return slices.ContainsFunc(boxOptions.Options.Outbounds, func(o O.Outbound) bool {
		return selectable(o.Tag) && hostaccess.CheckOutbound(o) == nil
	}) || slices.ContainsFunc(boxOptions.Options.Endpoints, func(e O.Endpoint) bool {
		return selectable(e.Tag) && hostaccess.CheckEndpoint(e) == nil
	})
}
