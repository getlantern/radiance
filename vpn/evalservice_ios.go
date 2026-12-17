package vpn

import lbO "github.com/getlantern/lantern-box/option"

type evaluation struct{}
type evaluationUpdater struct{}

// SetEvaluation ignores grants on iOS.
func (*VPNClient) SetEvaluation(*lbO.OutboundEvalServiceOptions) {}

// SetEvaluationCountry always returns false because iOS never needs a grant.
func (*VPNClient) SetEvaluationCountry(func() string) bool { return false }

func (*VPNClient) startEvaluationLocked(string) {}

func (*tunnel) removeEvaluation() {}
