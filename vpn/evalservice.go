package vpn

import (
	"log/slog"

	O "github.com/sagernet/sing-box/option"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"
)

// evalStateFileName names the outbound-eval service's state file in the data
// directory. Renaming it orphans the recorded tokens, so a finished token is
// handed new work and an unfinished assignment is measured again.
const evalStateFileName = "outbound-eval-state"

// withEvalCountry returns services with each outbound evaluation service's
// country set to countryCode, replacing any the config named. Unless
// countryCode is two ASCII letters the services are dropped instead, as
// lantern-box fails to build one and the tunnel would not start. The config's
// own options are left unmodified.
func withEvalCountry(services []O.Service, countryCode string) []O.Service {
	valid := isCountryCode(countryCode)
	kept := make([]O.Service, 0, len(services))
	for _, s := range services {
		if s.Type == lbC.TypeOutboundEval {
			if !valid {
				slog.Warn("Dropping outbound evaluation service: the device's country is not a country code", "tag", s.Tag, "country", countryCode)
				continue
			}
			if options, ok := s.Options.(*lbO.OutboundEvalServiceOptions); ok {
				device := *options
				device.CountryCode = countryCode
				s.Options = &device
			}
		}
		kept = append(kept, s)
	}
	return kept
}

func isCountryCode(code string) bool {
	if len(code) != 2 {
		return false
	}
	for _, c := range []byte(code) {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z') {
			return false
		}
	}
	return true
}
