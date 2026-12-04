package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

// configTemplate is the shape of a production config.json for a US free user:
// its DNS, route, smart-routing and ad-block sections are copied from one, so
// the simulated extension loads the same rule sets and resolvers. Telemetry
// export is off because the harness has no collector to send to. Outbounds
// are filled in per run.
//
//go:embed config_template.json
var configTemplate []byte

// buildConfig returns a config.json whose only servers are outbounds.
func buildConfig(outbounds []map[string]any) ([]byte, error) {
	var cfg map[string]any
	if err := json.Unmarshal(configTemplate, &cfg); err != nil {
		return nil, fmt.Errorf("config template: %w", err)
	}
	opts, ok := cfg["options"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("config template has no options")
	}
	opts["outbounds"] = outbounds
	locations := map[string]any{}
	for _, o := range outbounds {
		locations[o["tag"].(string)] = map[string]any{
			"city": "Local", "country": "Local", "country_code": "US",
		}
	}
	cfg["outbound_locations"] = locations
	return json.MarshalIndent(cfg, "", "  ")
}
