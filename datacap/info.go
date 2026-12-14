package datacap

// Info is a device's datacap state in the datacap server's JSON form, plus
// fields the estimator sets locally.
type Info struct {
	Enabled bool `json:"enabled"`
	// Usage is set only when Enabled is true.
	Usage *Usage `json:"usage,omitempty"`
	// Exhausted is set locally when the estimated usage has reached the
	// allotment. It is not part of the server JSON payload.
	Exhausted bool `json:"exhausted,omitempty"`
	// PendingWarning is set locally to the level of the warning raised and
	// not yet acknowledged in this allotment, or 0 if there is none.
	PendingWarning int `json:"pendingWarning,omitempty"`
}

// Usage is a device's usage in one allotment, as the datacap server sends it:
// byte counts are decimal strings and times are RFC 3339.
type Usage struct {
	BytesAllotted      string `json:"bytesAllotted"`
	BytesUsed          string `json:"bytesUsed"`
	AllotmentStartTime string `json:"allotmentStartTime"`
	AllotmentEndTime   string `json:"allotmentEndTime"`
}
