//go:build ios

package proxylessprobe

import (
	"context"
	"net/url"
)

// fetchQUIC returns no outcome on iOS, which never advertises
// CapabilityProxylessProbes and so is never issued a probe.
func (pr *prober) fetchQUIC(context.Context, Path, *url.URL, int64) download {
	return download{}
}
