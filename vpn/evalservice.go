package vpn

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	LC "github.com/getlantern/lantern-box/constant"
	LO "github.com/getlantern/lantern-box/option"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing/service"

	"github.com/getlantern/radiance/common/settings"
	"github.com/getlantern/radiance/events"
	"github.com/getlantern/radiance/internal/evalconfig"
	"github.com/getlantern/radiance/internal/hostaccess"
)

// Only the connected user tunnel calls this, after the box has started. Its
// manager starts replacements before closing the old service, so explicitly
// remove first. The owner exits before the manager and its outbounds close.
func (t *tunnel) startEvaluation(shared bool) {
	if t.dataPath == "" {
		return
	}
	manager := service.FromContext[adapter.ServiceManager](t.ctx)
	outbounds := service.FromContext[adapter.OutboundManager](t.ctx)
	if manager == nil || outbounds == nil {
		return
	}
	direct, ok := outbounds.Outbound("direct")
	if !ok || direct.Type() != C.TypeDirect {
		return
	}
	if _, exists := manager.Get(evalconfig.Tag); exists {
		return
	}
	logger := t.logFactory.NewLogger("outbound-eval")
	owner := runUntilClosed(t.ctx, func(ctx context.Context) {
		changed := make(chan struct{}, 1)
		sub := events.Subscribe(func(evalconfig.Changed) {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
		defer sub.Unsubscribe()
		var files <-chan fsnotify.Event
		var failures <-chan error
		if shared {
			if w, err := evalconfig.Watch(t.dataPath); err == nil {
				defer w.Close()
				files, failures = w.Events, w.Errors
			} else {
				slog.Warn("Cannot watch private evaluation config")
				return
			}
		}
		var active struct {
			token                string
			response, assignment int64
		}
		var requestedCountry string
		stop := func() {
			if active.token != "" {
				if err := manager.Remove(evalconfig.Tag); err != nil {
					slog.Warn("Failed to stop outbound evaluation")
				}
				active.token = ""
			}
		}
		defer stop()
		retry := time.Second
		for ctx.Err() == nil {
			var o LO.OutboundEvalServiceOptions
			var expires time.Time
			var state string
			var wake <-chan time.Time
			ready := true
			if shared {
				var err error
				ready, err = settings.ReloadSharedIdentity(t.dataPath)
				if err != nil {
					// Transient read failures need not produce another file event.
					wake = time.After(retry)
					retry = min(2*retry, time.Minute)
				} else {
					retry = time.Second
				}
			}
			if ready && evalconfig.Session() != [32]byte{} {
				o, expires, state = evalconfig.Load(t.dataPath)
				if !expires.IsZero() {
					wake = time.After(max(time.Until(expires), 0))
				}
			}
			country := strings.ToUpper(settings.GetString(settings.CountryCodeKey))
			if o.CountryCode != "" && o.CountryCode != country && country != "" {
				if requestedCountry != country {
					requestedCountry = country
					events.Emit(evalconfig.Refresh{})
				}
			} else {
				requestedCountry = ""
			}
			if o.CountryCode != country || state == "" || !expires.After(time.Now()) {
				o.Token = ""
			}
			if active.token != o.Token || active.response != o.MaxResponseBytes || active.assignment != o.MaxAssignmentBytes {
				stop()
				if o.Token != "" && ctx.Err() == nil {
					o.CountryCode = country
					if err := manager.Create(hostaccess.WithEvalStatePath(ctx, state), logger, evalconfig.Tag, LC.TypeOutboundEval, &o); err != nil {
						slog.Warn("Unable to start optional outbound evaluation")
					} else {
						active.token = o.Token
						active.response, active.assignment = o.MaxResponseBytes, o.MaxAssignmentBytes
					}
				}
			}
		wait:
			for {
				select {
				case <-ctx.Done():
					return
				case <-changed:
					break wait
				case <-wake:
					break wait
				case e, ok := <-files:
					if !ok {
						return
					}
					if filepath.Base(e.Name) == evalconfig.GrantFile || e.Name == filepath.Join(t.dataPath, "settings.json") {
						break wait
					}
				case _, ok := <-failures:
					if !ok {
						return
					}
					// Queue overflow can hide a removal. Reload the current snapshot.
					break wait
				}
			}
		}
	})
	t.closers = append([]io.Closer{owner}, t.closers...)
}
