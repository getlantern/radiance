package datacap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/gofrs/flock"

	"github.com/getlantern/radiance/common/atomicfile"
	"github.com/getlantern/radiance/common/fileperm"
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

// merge returns whichever of r and o acknowledges more: the record for the
// later allotment, or for the same allotment the higher level.
func (r warningRecord) merge(o warningRecord) warningRecord {
	switch {
	case o.AllotmentEnd == r.AllotmentEnd:
		if o.Acked > r.Acked {
			return o
		}
		return r
	case r.supersedes(o.AllotmentEnd):
		return o
	default:
		return r
	}
}

// warningLockWait bounds how long an Ack waits for another backend's save.
const warningLockWait = 500 * time.Millisecond

// warningFile is the file every backend on the device keeps the acknowledged
// record in.
type warningFile string

// errCorruptWarnings means the warnings file holds no usable record, so
// replacing it loses nothing.
var errCorruptWarnings = errors.New("corrupt datacap warnings file")

// load returns the saved record, or the zero record if there is no file. It
// returns errCorruptWarnings if the file doesn't decode.
func (f warningFile) load() (warningRecord, error) {
	var rec warningRecord
	data, err := os.ReadFile(string(f))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return rec, nil
	case err != nil:
		// Fixed text: the path can name the device's user.
		return rec, errors.New("reading datacap warnings file failed")
	}
	if json.Unmarshal(data, &rec) != nil {
		return warningRecord{}, errCorruptWarnings
	}
	return rec, nil
}

// save merges rec into the saved record under the cross-process file lock and
// returns the result. A corrupt file is replaced by rec. Errors are fixed
// text: the path can name the device's user.
func (f warningFile) save(rec warningRecord) (warningRecord, error) {
	fileperm.Share(string(f)+".lock", true)
	lock := flock.New(string(f)+".lock", flock.SetPermissions(fileperm.File))
	ctx, cancel := context.WithTimeout(context.Background(), warningLockWait)
	locked, err := lock.TryLockContext(ctx, 25*time.Millisecond)
	cancel()
	if err != nil || !locked {
		return warningRecord{}, errors.New("datacap warnings file lock unavailable")
	}
	defer func() { _ = lock.Unlock() }()
	saved, err := f.load()
	if err != nil && !errors.Is(err, errCorruptWarnings) {
		return warningRecord{}, err
	}
	merged := saved.merge(rec)
	if merged == saved {
		return saved, nil
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return warningRecord{}, fmt.Errorf("encoding datacap warnings: %w", err)
	}
	if atomicfile.WriteFile(string(f), data, fileperm.File) != nil {
		return warningRecord{}, errors.New("writing datacap warnings file failed")
	}
	return merged, nil
}
