package vpn

import (
	"log/slog"
	"strings"
	"time"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/service"

	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/internal"
)

// The grant survives tunnel restarts, not process restarts. The box owns the
// progress file so receiving the same grant again cannot repeat measurements.
type evaluation struct {
	options     lbO.OutboundEvalServiceOptions
	country     string
	liveCountry func() string
	expires     time.Time
	timer       *time.Timer // non-nil only while the service runs
}

// SetEvaluation applies a config response to the current or next user tunnel.
// A nil service withdraws the grant. Calls serialize with connect and close.
func (c *VPNClient) SetEvaluation(o *lbO.OutboundEvalServiceOptions) {
	options, expires := evaluationOptions(o)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evaluation.options != options {
		// Manager.Create starts the replacement before closing its predecessor.
		// Remove first so two services never use the same progress file.
		c.stopEvaluationLocked()
		c.evaluation.options, c.evaluation.expires = options, expires
	}
	c.applyEvaluationLocked()
}

// SetEvaluationCountry reads the live country under the tunnel lock, so a
// delayed notification or connect cannot restore a stale country snapshot.
// It reports whether the current grant needs replacement.
func (c *VPNClient) SetEvaluationCountry(current func() string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evaluation.liveCountry = current
	c.applyEvaluationLocked()
	e := &c.evaluation
	return e.country != "" && e.expires.After(time.Now()) && e.options.CountryCode != e.country
}

func (c *VPNClient) stopEvaluationLocked() {
	e := &c.evaluation
	if e.timer == nil {
		return
	}
	e.timer.Stop()
	e.timer = nil
	manager := service.FromContext[adapter.ServiceManager](c.tunnel.ctx)
	if err := manager.Remove(internal.EvalServiceTag); err != nil {
		slog.Warn("Failed to stop outbound evaluation")
	}
}

func (c *VPNClient) applyEvaluationLocked() {
	t, e := c.tunnel, &c.evaluation
	if e.liveCountry != nil {
		e.country = strings.ToUpper(strings.TrimSpace(e.liveCountry()))
	}
	if e.options.CountryCode != e.country || !e.expires.After(time.Now()) {
		c.stopEvaluationLocked()
		return
	}
	if e.timer != nil || t == nil || t.dataPath == "" {
		return
	}
	manager := service.FromContext[adapter.ServiceManager](t.ctx)
	if _, exists := manager.Get(internal.EvalServiceTag); exists {
		return
	}
	direct, ok := t.outboundMgr.Outbound("direct")
	if !ok || direct.Type() != C.TypeDirect {
		return
	}
	o := e.options
	if err := manager.Create(t.ctx, t.logFactory.NewLogger(lbC.TypeOutboundEval), internal.EvalServiceTag, lbC.TypeOutboundEval, &o); err != nil {
		slog.Warn("Failed to start outbound evaluation")
		return
	}
	e.timer = time.AfterFunc(time.Until(e.expires), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.applyEvaluationLocked()
	})
}

func evaluationOptions(o *lbO.OutboundEvalServiceOptions) (lbO.OutboundEvalServiceOptions, time.Time) {
	var empty lbO.OutboundEvalServiceOptions
	base := "https://api.iantem.io/v1/overlays/runner/"
	if common.Stage() {
		base = common.StageBaseURL + "/overlays/runner/"
	}
	if o == nil || o.ControlOutboundTag != "direct" || o.AcquireURL != base+"assignments:request" ||
		o.AttestURL != base+"exit-attestations" || o.SubmitURL != base+"reports:submit" ||
		o.MaxResponseBytes <= 0 || o.MaxAssignmentBytes <= 0 {
		return empty, time.Time{}
	}
	// Cloud verifies the signature. Locally we only need the market and expiry.
	var claims struct {
		jwt.RegisteredClaims
		Country string `json:"country"`
	}
	_, _, err := jwt.NewParser().ParseUnverified(o.Token, &claims)
	if err != nil || claims.ExpiresAt == nil || !claims.ExpiresAt.After(time.Now()) || len(claims.Country) != 2 {
		return empty, time.Time{}
	}
	return lbO.OutboundEvalServiceOptions{
		Token: o.Token, CountryCode: claims.Country, ControlOutboundTag: "direct",
		AcquireURL: o.AcquireURL, AttestURL: o.AttestURL, SubmitURL: o.SubmitURL,
		PollInterval: badoption.Duration(30 * time.Second), NoAssignmentInterval: badoption.Duration(5 * time.Minute),
		MaxWindows: 3, MaxAttemptsPerWindow: 3,
		MaxResponseBytes: min(o.MaxResponseBytes, 256<<10), MaxAssignmentBytes: min(o.MaxAssignmentBytes, 8<<20),
	}, claims.ExpiresAt.Time
}
