package config

import (
	"encoding/json"
	"fmt"
	"slices"

	box "github.com/getlantern/lantern-box"
	LC "github.com/getlantern/lantern-box/constant"
	LO "github.com/getlantern/lantern-box/option"
	"github.com/sagernet/sing-box/option"
	singjson "github.com/sagernet/sing/common/json"

	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/internal"
)

type fetchedConfig struct {
	config           *Config
	userID           int64
	raw              []byte
	evaluation       *LO.OutboundEvalServiceOptions
	retainEvaluation bool
}

// A user-change notification can arrive before or after that user's first
// response. Drop the previous account's grant, not the new one's.
func (ch *ConfigHandler) updateEvaluation(resp *fetchedConfig) {
	if ch.options.OnEvaluation == nil {
		return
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
		return
	}
	if resp.evaluation == nil && ch.evaluationUser == 0 {
		return
	}
	ch.evaluationUser = 0
	if resp.evaluation != nil {
		ch.evaluationUser = user
	}
	ch.options.OnEvaluation(resp.evaluation)
}

// Evaluation is live-only. Keep it out of the config cache and raw debug copy.
func decodeConfig(data []byte) (*fetchedConfig, error) {
	cfg, err := singjson.UnmarshalExtendedContext[Config](box.BaseContext(), data)
	if err != nil {
		if clean, ok := dropMalformedEvaluation(data); ok {
			data = clean
			cfg, err = singjson.UnmarshalExtendedContext[Config](box.BaseContext(), clean)
		}
		if err != nil {
			return nil, fmt.Errorf("parsing config: %w", err)
		}
	}
	result := &fetchedConfig{config: &cfg, raw: data}
	cfg.Options.Services = slices.DeleteFunc(cfg.Options.Services, func(s option.Service) bool {
		if s.Type != LC.TypeOutboundEval {
			return false
		}
		if !common.IsIOS() && s.Tag == internal.EvalServiceTag {
			result.evaluation, _ = s.Options.(*LO.OutboundEvalServiceOptions)
		}
		cfg.Options.RawMessage = nil
		result.raw = nil
		return true
	})
	return result, nil
}

// Only on decode failure, remove the offending optional entry and let the
// normal typed registry validate every remaining field, including numbers.
func dropMalformedEvaluation(data []byte) ([]byte, bool) {
	var root, options map[string]json.RawMessage
	var services []json.RawMessage
	if json.Unmarshal(data, &root) != nil || json.Unmarshal(root["options"], &options) != nil || json.Unmarshal(options["services"], &services) != nil {
		return nil, false
	}
	kept := services[:0]
	for _, s := range services {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(s, &head) != nil || head.Type != LC.TypeOutboundEval {
			kept = append(kept, s)
		}
	}
	if len(kept) == len(services) {
		return nil, false
	}
	options["services"], _ = json.Marshal(kept)
	root["options"], _ = json.Marshal(options)
	clean, err := json.Marshal(root)
	return clean, err == nil
}
