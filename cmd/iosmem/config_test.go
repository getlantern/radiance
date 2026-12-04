package main

import (
	"testing"

	C "github.com/getlantern/common"
	box "github.com/getlantern/lantern-box"
	singjson "github.com/sagernet/sing/common/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildConfigDecodesAsRadianceLoadsIt(t *testing.T) {
	outbounds := []map[string]any{{
		"type":        "samizdat",
		"tag":         "samizdat-out-iosmem-1",
		"server":      "192.0.2.1",
		"server_port": 4443,
		"server_name": "test.example.com",
		"public_key":  "0000000000000000000000000000000000000000000000000000000000000000",
		"short_id":    "0000000000000000",
	}}
	raw, err := buildConfig(outbounds)
	require.NoError(t, err)

	cfg, err := singjson.UnmarshalExtendedContext[C.ConfigResponse](box.BaseContext(), raw)
	require.NoError(t, err)
	require.Len(t, cfg.Options.Outbounds, 1)
	assert.Equal(t, "samizdat", cfg.Options.Outbounds[0].Type)
	assert.Equal(t, "samizdat-out-iosmem-1", cfg.Options.Outbounds[0].Tag)
	assert.Contains(t, cfg.OutboundLocations, "samizdat-out-iosmem-1")
	assert.NotEmpty(t, cfg.SmartRouting)
	assert.NotEmpty(t, cfg.AdBlock)
	for name, on := range cfg.Features {
		if len(name) > 5 && name[:5] == "otel." {
			assert.False(t, on, name)
		}
	}
}
