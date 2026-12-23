package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/getlantern/radiance/datacap"
)

func TestRenderDataCapEndedAllotment(t *testing.T) {
	render := func(end time.Time) string {
		var out bytes.Buffer
		renderDataCap(&out, &monitorSnapshot{DataCap: &datacap.Info{Enabled: true, Usage: &datacap.Usage{
			BytesAllotted: "100", BytesUsed: "90", AllotmentEndTime: end.Format(time.RFC3339),
		}}})
		return out.String()
	}
	assert.Contains(t, render(time.Now().Add(time.Hour)), " used")
	ended := render(time.Now().Add(-time.Hour))
	assert.Contains(t, ended, "last allotment ended")
	assert.NotContains(t, ended, " used")
}
