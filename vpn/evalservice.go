//go:build !ios

package vpn

import (
	"log/slog"
	"strings"
	"time"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/service/outboundeval"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/service"

	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/internal"
)

type evaluationUpdater interface {
	Update(*outboundeval.Grant) error
}

type evaluation struct {
	// The grant survives tunnel restarts but is never persisted.
	grant       *outboundeval.Grant
	country     string
	liveCountry func() string
}

// SetEvaluation applies a config response to the current or next user tunnel.
// A nil or invalid service withdraws the grant.
func (c *VPNClient) SetEvaluation(o *lbO.OutboundEvalServiceOptions) {
	grant := evaluationGrant(o)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evaluation.grant = grant
	c.applyEvaluationLocked(false)
}

// SetEvaluationCountry reads the live country under the tunnel lock, so a
// delayed notification or connect cannot restore a stale country snapshot.
// It reports whether the current grant needs replacement.
func (c *VPNClient) SetEvaluationCountry(current func() string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evaluation.liveCountry = current
	c.applyEvaluationLocked(false)
	e := &c.evaluation
	return e.grant != nil && e.country != "" && e.grant.CountryCode != e.country
}

func (c *VPNClient) startEvaluationLocked(country string) {
	c.evaluation.country = strings.ToUpper(strings.TrimSpace(country))
	c.applyEvaluationLocked(true)
}

func (c *VPNClient) applyEvaluationLocked(starting bool) {
	t, e := c.tunnel, &c.evaluation
	if e.liveCountry != nil {
		e.country = strings.ToUpper(strings.TrimSpace(e.liveCountry()))
	}
	if e.grant != nil && !e.grant.ExpiresAt.After(time.Now()) {
		e.grant = nil
	}
	if t == nil {
		return
	}
	grant := e.grant
	if grant != nil && grant.CountryCode != e.country {
		grant = nil
	}
	if t.eval == nil {
		if !starting && grant == nil {
			return
		}
		t.eval = t.startEvaluation()
		if t.eval == nil {
			return
		}
	}
	if err := t.eval.Update(grant); err != nil {
		slog.Warn("Failed to update outbound evaluation")
	}
}

func (t *tunnel) removeEvaluation() {
	if t.eval == nil {
		return
	}
	manager := service.FromContext[adapter.ServiceManager](t.ctx)
	if err := manager.Remove(internal.EvalServiceTag); err != nil {
		slog.Warn("Failed to stop outbound evaluation")
	}
}

func (t *tunnel) startEvaluation() evaluationUpdater {
	if t.dataPath == "" {
		return nil
	}
	direct, ok := t.outboundMgr.Outbound("direct")
	if !ok || direct.Type() != C.TypeDirect {
		return nil
	}
	manager := service.FromContext[adapter.ServiceManager](t.ctx)
	if _, exists := manager.Get(internal.EvalServiceTag); exists {
		return nil
	}
	o := evaluationOptions()
	if err := manager.Create(t.ctx, t.logFactory.NewLogger(lbC.TypeOutboundEval), internal.EvalServiceTag, lbC.TypeOutboundEval, &o); err != nil {
		slog.Warn("Failed to start outbound evaluation")
		return nil
	}
	svc, _ := manager.Get(internal.EvalServiceTag)
	updater, ok := svc.(evaluationUpdater)
	if !ok {
		slog.Warn("Outbound evaluation service does not support live updates")
		return nil
	}
	return updater
}

func evaluationOptions() lbO.OutboundEvalServiceOptions {
	base := "https://api.iantem.io/v1/overlays/runner/"
	if common.Stage() {
		base = common.StageBaseURL + "/overlays/runner/"
	}
	return lbO.OutboundEvalServiceOptions{
		StartIdle: true, ControlOutboundTag: "direct",
		AcquireURL: base + "assignments:request", AttestURL: base + "exit-attestations", SubmitURL: base + "reports:submit",
		PollInterval: badoption.Duration(30 * time.Second), NoAssignmentInterval: badoption.Duration(5 * time.Minute),
		MaxWindows: 3, MaxAttemptsPerWindow: 3,
	}
}

func evaluationGrant(o *lbO.OutboundEvalServiceOptions) *outboundeval.Grant {
	expected := evaluationOptions()
	if o == nil || o.ControlOutboundTag != expected.ControlOutboundTag || o.AcquireURL != expected.AcquireURL ||
		o.AttestURL != expected.AttestURL || o.SubmitURL != expected.SubmitURL ||
		o.MaxResponseBytes <= 0 || o.MaxAssignmentBytes <= 0 {
		return nil
	}
	// Cloud verifies the signature. Locally we only need the market and expiry.
	var claims struct {
		jwt.RegisteredClaims
		Country string `json:"country"`
	}
	_, _, err := jwt.NewParser().ParseUnverified(o.Token, &claims)
	if err != nil || claims.ExpiresAt == nil || !claims.ExpiresAt.After(time.Now()) || len(claims.Country) != 2 {
		return nil
	}
	return &outboundeval.Grant{
		Token: o.Token, CountryCode: claims.Country, ExpiresAt: claims.ExpiresAt.Time,
		MaxResponseBytes: min(o.MaxResponseBytes, 256<<10), MaxAssignmentBytes: min(o.MaxAssignmentBytes, 8<<20),
	}
}
