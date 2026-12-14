package datacap

import (
	"time"

	"github.com/getlantern/radiance/common/settings"
)

// Warning levels, in percent of the allotment.
const (
	LevelHalf = 50
	LevelHigh = 80
	LevelFull = 100
)

var levels = [...]int{LevelHalf, LevelHigh, LevelFull}

// warningRecord is the persisted level the app has acknowledged in one
// allotment, keyed by the allotment's end time in endKey form.
type warningRecord struct {
	AllotmentEnd string `json:"allotment_end"`
	Acked        int    `json:"acked"`
}

// endKey returns an allotment end time in the one form records keep, so that
// equal instants compare equal. A time that doesn't parse is returned as is.
func endKey(end string) string {
	t, err := time.Parse(time.RFC3339, end)
	if err != nil {
		return end
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func loadWarningRecord() warningRecord {
	var rec warningRecord
	_ = settings.GetStruct(settings.DataCapWarningsKey, &rec)
	return rec
}

// supersedes reports whether an allotment ending at end is later than the
// one r is for, so r no longer applies. An end that doesn't parse never
// supersedes a record that has one.
func (r warningRecord) supersedes(end string) bool {
	if r.AllotmentEnd == "" {
		return true
	}
	b, err := time.Parse(time.RFC3339, end)
	if err != nil || end == r.AllotmentEnd {
		return false
	}
	a, err := time.Parse(time.RFC3339, r.AllotmentEnd)
	return err != nil || b.After(a)
}
