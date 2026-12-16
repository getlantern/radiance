package vpn

import (
	"log/slog"
	"slices"

	O "github.com/sagernet/sing-box/option"

	"github.com/getlantern/radiance/internal/hostaccess"
	"github.com/getlantern/radiance/internal/tlsidentity"
	"github.com/getlantern/radiance/servers"
)

func allowedOutbounds(outbounds []O.Outbound) []O.Outbound {
	outbounds = slices.DeleteFunc(slices.Clone(outbounds), func(o O.Outbound) bool {
		return dropDenied("server", o.Tag, hostaccess.CheckOutbound(o))
	})
	for i := range outbounds {
		outbounds[i].Options = tlsidentity.Options(outbounds[i].Options)
	}
	return outbounds
}

func allowedEndpoints(endpoints []O.Endpoint) []O.Endpoint {
	endpoints = slices.DeleteFunc(slices.Clone(endpoints), func(e O.Endpoint) bool {
		return dropDenied("server", e.Tag, hostaccess.CheckEndpoint(e))
	})
	for i := range endpoints {
		endpoints[i].Options = tlsidentity.Options(endpoints[i].Options)
	}
	return endpoints
}

func allowedServices(services []O.Service) []O.Service {
	return slices.DeleteFunc(slices.Clone(services), func(s O.Service) bool {
		return dropDenied("service", s.Tag, hostaccess.CheckService(s))
	})
}

func allowedServers(list servers.ServerList) servers.ServerList {
	list.Servers = slices.DeleteFunc(slices.Clone(list.Servers), func(s *servers.Server) bool {
		return dropDenied("server", s.Tag, s.CheckHostAccess())
	})
	for i, srv := range list.Servers {
		list.Servers[i] = srv.WithTLSVerification()
	}
	return list
}

func dropDenied(kind, tag string, err error) bool {
	if err == nil {
		return false
	}
	slog.Warn("Dropping "+kind+" whose options grant host access", "tag", tag, "error", err)
	return true
}

// detoursFor returns the outbounds whose detour chains it can resolve, and
// the outbounds from pool those chains reach, each once, so a box holding both
// can start: sing-box refuses to start an outbound whose detour it lacks. A
// detour may also be another of outbounds, which the box holds anyway. An
// outbound whose chain it can't resolve is dropped, so one missing detour
// costs that outbound and not the box.
func detoursFor(outbounds, pool []O.Outbound) (kept, via []O.Outbound) {
	byTag := make(map[string]O.Outbound, len(pool)+len(outbounds))
	for _, o := range pool {
		byTag[o.Tag] = o
	}
	// An outbound under a detour's tag would stand in for that detour, and
	// the box can't hold both: it isn't probed.
	outbounds = slices.DeleteFunc(slices.Clone(outbounds), func(o O.Outbound) bool {
		if _, taken := byTag[o.Tag]; taken {
			slog.Warn("Not probing outbound under a detour's tag", "tag", o.Tag)
			return true
		}
		return false
	})
	tested := make(map[string]bool, len(outbounds))
	for _, o := range outbounds {
		byTag[o.Tag] = o
		tested[o.Tag] = true
	}
	added := make(map[string]bool)
	for _, o := range outbounds {
		chain, err := servers.DetourChain(o, byTag)
		if err != nil {
			slog.Warn("Dropping outbound whose detour is unavailable", "tag", o.Tag, "error", err)
			continue
		}
		kept = append(kept, o)
		for _, c := range chain {
			if !tested[c.Tag] && !added[c.Tag] {
				added[c.Tag] = true
				via = append(via, c)
			}
		}
	}
	return kept, via
}
