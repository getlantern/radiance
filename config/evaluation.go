package config

import (
	"slices"

	LC "github.com/getlantern/lantern-box/constant"
	LO "github.com/getlantern/lantern-box/option"
	"github.com/sagernet/sing-box/option"

	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/internal"
)

// updateEvaluation reports whether the response retained an existing grant.
// A user-change notification can arrive before or after that user's first
// response. Drop the previous account's grant, not the new one's.
func (ch *ConfigHandler) updateEvaluation(resp *fetchedConfig, evaluation *LO.OutboundEvalServiceOptions) bool {
	if ch.options.OnEvaluation == nil {
		return false
	}
	ch.evaluationMu.Lock()
	defer ch.evaluationMu.Unlock()
	user := settings.GetInt64(settings.UserIDKey)
	if settings.GetString(settings.TokenKey) == "" {
		user = 0
	}
	if resp == nil || resp.retainEvaluation || resp.userID != user {
		if ch.evaluationUser != 0 && ch.evaluationUser != user {
			ch.evaluationUser = 0
			ch.options.OnEvaluation(nil)
		}
		return resp != nil && resp.retainEvaluation && ch.evaluationUser != 0
	}
	if evaluation == nil && ch.evaluationUser == 0 {
		return false
	}
	ch.evaluationUser = 0
	if evaluation != nil {
		ch.evaluationUser = user
	}
	ch.options.OnEvaluation(evaluation)
	return false
}

// Evaluation is live-only. Keep it out of the config cache and raw debug copy.
func extractEvaluation(cfg *Config) *LO.OutboundEvalServiceOptions {
	var evaluation *LO.OutboundEvalServiceOptions
	cfg.Options.Services = slices.DeleteFunc(cfg.Options.Services, func(s option.Service) bool {
		if s.Type != LC.TypeOutboundEval {
			return false
		}
		if !common.IsIOS() && s.Tag == internal.EvalServiceTag {
			evaluation, _ = s.Options.(*LO.OutboundEvalServiceOptions)
		}
		cfg.Options.RawMessage = nil
		return true
	})
	return evaluation
}
