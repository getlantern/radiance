package config

import (
	"bytes"
	"encoding/json"
	"errors"

	box "github.com/getlantern/lantern-box"
	LC "github.com/getlantern/lantern-box/constant"
	LO "github.com/getlantern/lantern-box/option"
	singjson "github.com/sagernet/sing/common/json"

	"github.com/getlantern/radiance/internal/evalconfig"
)

func containsEvaluation(data []byte) bool {
	type options struct {
		Services []struct {
			Type string `json:"type"`
		} `json:"services"`
	}
	var debug struct {
		options
		Options options `json:"options"`
	}
	if json.Unmarshal(data, &debug) != nil {
		// A truncated dump can still hold a credential.
		return bytes.Contains(data, []byte(LC.TypeOutboundEval))
	}
	for _, opts := range []options{debug.options, debug.Options} {
		for _, service := range opts.Services {
			if service.Type == LC.TypeOutboundEval {
				return true
			}
		}
	}
	return false
}

// decodeConfig keeps the credential outside config events and generic IPC.
// An invalid optional service cannot make otherwise usable VPN options fail.
func decodeConfig(data []byte) (Config, *LO.OutboundEvalServiceOptions, error) {
	cfg, err := singjson.UnmarshalExtendedContext[Config](box.BaseContext(), data)
	if err != nil {
		clean, ok := dropMalformedEvaluation(data)
		if ok {
			cfg, err = singjson.UnmarshalExtendedContext[Config](box.BaseContext(), clean)
		}
		if err != nil {
			return Config{}, nil, errors.New("invalid VPN configuration")
		}
	}
	var eval *LO.OutboundEvalServiceOptions
	count := 0
	for _, svc := range cfg.Options.Services {
		if svc.Type == LC.TypeOutboundEval {
			count++
			if svc.Tag == evalconfig.Tag {
				eval, _ = svc.Options.(*LO.OutboundEvalServiceOptions)
			}
		}
	}
	if count != 1 {
		eval = nil
	}
	cfg.Options.Services = evalconfig.Without(cfg.Options.Services)
	cfg.Options.RawMessage = nil
	return cfg, eval, nil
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
