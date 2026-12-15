// Package evalconfig keeps evaluation credentials out of public configuration,
// events and IPC. The backend in the VPN process owns the running service.
package evalconfig

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	LC "github.com/getlantern/lantern-box/constant"
	LO "github.com/getlantern/lantern-box/option"
	"github.com/gofrs/flock"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"

	"github.com/getlantern/radiance/common"
	"github.com/getlantern/radiance/common/atomicfile"
	"github.com/getlantern/radiance/common/fileperm"
	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/events"
)

const (
	Tag       = "overlay-eval"
	StateFile = "outbound-eval-state"
	GrantFile = "outbound-eval-grant"
)

// Changed carries no credential. Consumers always read the latest snapshot.
type Changed struct{ events.Event }

// Refresh requests a new country-bound grant. Never put the old one in an event.
type Refresh struct{ events.Event }

// Watch observes atomic replacements and removal by the other Android process.
// Watch the directory, not the inode that gets replaced.
func Watch(base string) (*fsnotify.Watcher, error) {
	dir := directory(base)
	if dir == "" {
		return nil, os.ErrInvalid
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	if err := w.Add(dir); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Add(base); err != nil {
		_ = w.Close()
		return nil, err
	}
	return w, nil
}

func Without(services []option.Service) []option.Service {
	isEval := func(s option.Service) bool { return s.Type == LC.TypeOutboundEval }
	if !slices.ContainsFunc(services, isEval) {
		return services
	}
	return slices.DeleteFunc(slices.Clone(services), isEval)
}

func origin() string {
	if common.Stage() {
		return "https://api.staging.iantem.io"
	}
	return "https://api.iantem.io"
}

// The bearer is opaque for authorization (verified only by cloud). Parse its
// scope locally to constrain lifetime and prevent forwarding to another origin.
func validate(o *LO.OutboundEvalServiceOptions, now time.Time) (string, time.Time, bool) {
	base := origin() + "/v1/overlays/runner/"
	if o == nil || o.AcquireURL != base+"assignments:request" || o.AttestURL != base+"exit-attestations" || o.SubmitURL != base+"reports:submit" || o.ControlOutboundTag != "direct" || o.StatePath != "" || len(o.Token) > 4096 {
		return "", time.Time{}, false
	}
	var claims struct {
		jwt.RegisteredClaims
		Kind    string `json:"runner_type"`
		Country string `json:"country"`
	}
	token, parts, err := jwt.NewParser().ParseUnverified(o.Token, &claims)
	if err != nil || token.Method != jwt.SigningMethodES256 || claims.Kind != "client" || claims.Issuer != origin() || len(claims.Audience) != 1 || claims.Audience[0] != "overlay-runner" || claims.IssuedAt == nil || claims.ExpiresAt == nil || !claims.ExpiresAt.After(now) || claims.IssuedAt.After(now.Add(time.Minute)) || claims.ExpiresAt.Sub(claims.IssuedAt.Time) != time.Hour {
		return "", time.Time{}, false
	}
	if sig, err := base64.RawURLEncoding.DecodeString(parts[2]); err != nil || len(sig) != 64 {
		return "", time.Time{}, false
	}
	id, err := uuid.Parse(claims.ID)
	digest, ok := strings.CutPrefix(claims.Subject, "overlay-client:")
	cc := claims.Country
	if err != nil || id == uuid.Nil || !ok || len(digest) != 64 || len(cc) != 2 || cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' {
		return "", time.Time{}, false
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", time.Time{}, false
	}
	return cc, claims.ExpiresAt.Time, true
}

// Only these options cross the local safety boundary. In particular a config
// cannot choose a clock server, state file, retry rate or larger sample grid.
func bounded(o *LO.OutboundEvalServiceOptions, cc string) LO.OutboundEvalServiceOptions {
	return LO.OutboundEvalServiceOptions{Token: o.Token, AcquireURL: o.AcquireURL, AttestURL: o.AttestURL, SubmitURL: o.SubmitURL, CountryCode: cc, ControlOutboundTag: "direct",
		PollInterval: badoption.Duration(30 * time.Second), NoAssignmentInterval: badoption.Duration(5 * time.Minute), MaxWindows: 3, MaxAttemptsPerWindow: 3,
		MaxResponseBytes: min(o.MaxResponseBytes, 256<<10), MaxAssignmentBytes: min(o.MaxAssignmentBytes, 8<<20)}
}

// Android's app-private no_backup directory is excluded from Auto Backup.
func directory(base string) string {
	if !filepath.IsAbs(base) {
		return ""
	}
	if runtime.GOOS == "android" {
		if filepath.Base(base) != ".lantern" {
			return ""
		}
		root := filepath.Dir(base)
		if filepath.Base(root) == "files" {
			root = filepath.Dir(root)
		}
		return filepath.Join(root, "no_backup", "outbound-eval")
	}
	return filepath.Join(base, ".outbound-eval")
}

// Session derives a key from the existing private account credential. Never
// persist it with the grant or send it to the runner.
func Session() [32]byte {
	id, device, secret := settings.GetInt64(settings.UserIDKey), settings.GetString(settings.DeviceIDKey), settings.GetString(settings.TokenKey)
	if id <= 0 || device == "" || secret == "" {
		return [32]byte{}
	}
	return RequestSession(strconv.FormatInt(id, 10), device, secret)
}

func RequestSession(id, device, secret string) [32]byte {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte("overlay-client/v1\x00" + origin() + "\x00" + id + "\x00" + device))
	return [32]byte(h.Sum(nil))
}

func seal(key [32]byte) (cipher.AEAD, error) {
	if key == [32]byte{} {
		return nil, errors.New("no account")
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// ReloadSession checks the persisted identity too: Reload preserves pending
// writes and treats a missing file as an unchanged in-memory snapshot.
func ReloadSession(base string) bool {
	if settings.Reload() != nil {
		return false
	}
	data, err := atomicfile.ReadFile(filepath.Join(base, "settings.json"))
	if err != nil {
		return false
	}
	var saved struct {
		ID     json.Number `json:"user_id"`
		Device string      `json:"device_id"`
		Token  string      `json:"token"`
	}
	if json.Unmarshal(data, &saved) != nil {
		return false
	}
	// ClearUser deletes both fields. Only a matching logged-out writer
	// can withdraw the previous grant; a stale authenticated response cannot.
	if saved.ID == "" && saved.Token == "" {
		return settings.GetInt64(settings.UserIDKey) == 0 && settings.GetString(settings.TokenKey) == ""
	}
	id, err := saved.ID.Int64()
	if err != nil || id <= 0 || saved.Device == "" || saved.Token == "" {
		return false
	}
	return RequestSession(saved.ID.String(), saved.Device, saved.Token) == Session()
}

var storage sync.Mutex

// Save replaces the private handoff only after a successful config response.
// A nil service is an explicit removal, not a failed fetch or a 304.
// False means the fetcher must not acknowledge the response validator.
func Save(ctx context.Context, base string, key [32]byte, o *LO.OutboundEvalServiceOptions) bool {
	return save(ctx, base, key, o, runtime.GOOS == "android")
}

func save(ctx context.Context, base string, key [32]byte, o *LO.OutboundEvalServiceOptions, shared bool) bool {
	dir := directory(base)
	if dir == "" {
		return false
	}
	storage.Lock()
	defer storage.Unlock()
	// Serialize handoffs across Android processes. Reload inside the lock:
	// a late response from the old account must not replace a newer grant.
	if shared {
		lock := flock.New(filepath.Join(base, GrantFile+".lock"))
		wait, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		locked, err := lock.TryLockContext(wait, 25*time.Millisecond)
		if err != nil || !locked {
			return false
		}
		defer lock.Unlock()
		if !ReloadSession(base) {
			return false
		}
	}
	if ctx.Err() != nil || Session() != key {
		return false
	}
	path := filepath.Join(dir, GrantFile)
	_, _, valid := validate(o, time.Now())
	if !valid || o.MaxResponseBytes <= 0 || o.MaxAssignmentBytes <= 0 {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		events.Emit(Changed{})
		return err == nil
	}
	aead, err := seal(key)
	if err != nil || os.MkdirAll(dir, 0700) != nil {
		return false
	}
	state := filepath.Join(dir, StateFile)
	// A withdrawal deletes only the grant. Never mistake lost request keys
	// or a pending report for a first install, even after a withdrawal.
	marker := state + ".initialized"
	if _, err := os.Stat(state); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if err := os.Rename(filepath.Join(base, StateFile), state); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return false
			}
			f, err := os.OpenFile(state, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileperm.Private)
			if err != nil {
				return false
			}
			_, err = f.WriteString("{}")
			if f.Close() != nil || err != nil {
				return false
			}
		}
	} else if err != nil {
		return false
	}
	if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
		if atomicfile.WriteFile(marker, []byte("1"), fileperm.Private) != nil {
			return false
		}
	} else if err != nil {
		return false
	}
	data, err := json.Marshal(o)
	if err != nil || atomicfile.WriteFile(path, aead.Seal(nil, nil, data, nil), fileperm.Private) != nil {
		return false
	}
	events.Emit(Changed{})
	return true
}

// Load rejects an unreadable or foreign handoff without touching spent history.
func Load(base string) (LO.OutboundEvalServiceOptions, time.Time, string) {
	storage.Lock()
	defer storage.Unlock()
	var empty LO.OutboundEvalServiceOptions
	dir := directory(base)
	if dir == "" {
		return empty, time.Time{}, ""
	}
	path := filepath.Join(dir, GrantFile)
	state := filepath.Join(dir, StateFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return empty, time.Time{}, ""
	}
	aead, err := seal(Session())
	var plain []byte
	if err == nil {
		plain, err = aead.Open(nil, nil, data, nil)
	}
	var o LO.OutboundEvalServiceOptions
	if err == nil {
		err = json.Unmarshal(plain, &o)
	}
	cc, expires, ok := validate(&o, time.Now())
	if err != nil || !ok || o.MaxResponseBytes <= 0 || o.MaxAssignmentBytes <= 0 {
		// A reader may still have the previous session during an account switch.
		return empty, time.Time{}, ""
	}
	if info, err := os.Lstat(state); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return empty, time.Time{}, ""
	}
	// The runner validates its private schema. Refuse truncated or empty files
	// before starting the clock or registering the service.
	if data, err := os.ReadFile(state); err != nil || !json.Valid(data) || data[0] != '{' {
		return empty, time.Time{}, ""
	}
	return bounded(&o, cc), expires, state
}
