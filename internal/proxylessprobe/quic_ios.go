//go:build ios

package proxylessprobe

import "context"

// fetchQUIC returns no outcome on iOS, which never advertises
// CapabilityProxylessProbeGroups and so is never issued a probe.
func (pr *prober) fetchQUIC(context.Context, Path, target, string) download {
	return download{}
}
