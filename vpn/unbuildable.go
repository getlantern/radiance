package vpn

import (
	"log/slog"
	"regexp"
	"slices"
	"strconv"

	O "github.com/sagernet/sing-box/option"
)

// unbuildable matches the error sing-box returns when one configured outbound
// or endpoint fails to construct.
var unbuildable = regexp.MustCompile(`initialize (outbound|endpoint)\[(\d+)\]`)

// withoutUnbuildableServer returns boxOptions without the server whose
// construction err reports, for a box built from options. It reports false when
// err names no outbound or endpoint, or names one the config didn't provide,
// such as a group: only a server is dropped.
func withoutUnbuildableServer(boxOptions BoxOptions, options O.Options, err error) (BoxOptions, bool) {
	if err == nil {
		return boxOptions, false
	}
	m := unbuildable.FindStringSubmatch(err.Error())
	if m == nil {
		return boxOptions, false
	}
	i, convErr := strconv.Atoi(m[2])
	if convErr != nil {
		return boxOptions, false
	}
	switch m[1] {
	case "outbound":
		if i >= len(options.Outbounds) {
			return boxOptions, false
		}
		failed := options.Outbounds[i]
		j := slices.IndexFunc(boxOptions.Options.Outbounds, func(o O.Outbound) bool { return o.Tag == failed.Tag })
		if failed.Tag == "" || j < 0 {
			return boxOptions, false
		}
		slog.Error("Dropping a server that can't be constructed", "type", failed.Type, "tag", failed.Tag, "error", err)
		boxOptions.Options.Outbounds = slices.Delete(slices.Clone(boxOptions.Options.Outbounds), j, j+1)
	case "endpoint":
		if i >= len(options.Endpoints) {
			return boxOptions, false
		}
		failed := options.Endpoints[i]
		j := slices.IndexFunc(boxOptions.Options.Endpoints, func(e O.Endpoint) bool { return e.Tag == failed.Tag })
		if failed.Tag == "" || j < 0 {
			return boxOptions, false
		}
		slog.Error("Dropping a server that can't be constructed", "type", failed.Type, "tag", failed.Tag, "error", err)
		boxOptions.Options.Endpoints = slices.Delete(slices.Clone(boxOptions.Options.Endpoints), j, j+1)
	default:
		return boxOptions, false
	}
	return boxOptions, true
}
