package datacap

// Info holds a device’s cap status and estimated usage.
type Info struct {
	Enabled bool `json:"enabled"`
	// Usage is meaningful only when Enabled is true.
	Usage *Usage `json:"usage,omitempty"`
	// Exhausted requires server confirmation and an unexpired allotment.
	Exhausted bool `json:"exhausted,omitempty"`
}

// Usage holds decimal byte counts and RFC 3339 times, which are empty before metering starts.
type Usage struct {
	BytesAllotted      string `json:"bytesAllotted"`
	BytesUsed          string `json:"bytesUsed"`
	AllotmentStartTime string `json:"allotmentStartTime"`
	AllotmentEndTime   string `json:"allotmentEndTime"`
}
