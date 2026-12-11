package vpn

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	O "github.com/sagernet/sing-box/option"

	lbC "github.com/getlantern/lantern-box/constant"
	lbO "github.com/getlantern/lantern-box/option"

	"github.com/getlantern/radiance/common/atomicfile"
	"github.com/getlantern/radiance/common/fileperm"
)

// spentEvalTokensFileName names the file holding the hex SHA-256 digests of
// spent outbound evaluation tokens, one per line.
const spentEvalTokensFileName = "spent-eval-tokens"

// omitSpentEvalServices drops each outbound evaluation service whose token the
// most recently recorded tunnel start used, because the server assigns new work
// to a token each time a box starts with it. A missing or unreadable record
// drops none.
func omitSpentEvalServices(services []O.Service, basePath string) []O.Service {
	spent := readSpentEvalTokens(basePath)
	if len(spent) == 0 {
		return services
	}
	return slices.DeleteFunc(slices.Clone(services), func(s O.Service) bool {
		digest, ok := evalTokenDigest(s)
		if !ok || !slices.Contains(spent, digest) {
			return false
		}
		slog.Info("Omitting outbound evaluation service whose token was already used", "tag", s.Tag)
		return true
	})
}

// recordSpentEvalTokens records the tokens of the outbound evaluation services
// in options as spent, replacing the previous record. Options with no
// evaluation token leave the record as it was.
func recordSpentEvalTokens(options O.Options, basePath string) error {
	var digests []string
	for _, s := range options.Services {
		if digest, ok := evalTokenDigest(s); ok {
			digests = append(digests, digest)
		}
	}
	if len(digests) == 0 {
		return nil
	}
	data := []byte(strings.Join(digests, "\n") + "\n")
	return atomicfile.WriteFile(filepath.Join(basePath, spentEvalTokensFileName), data, fileperm.File)
}

func readSpentEvalTokens(basePath string) []string {
	data, err := atomicfile.ReadFile(filepath.Join(basePath, spentEvalTokensFileName))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("Failed to read spent outbound evaluation tokens", "error", err)
		}
		return nil
	}
	return strings.Fields(string(data))
}

func evalTokenDigest(s O.Service) (string, bool) {
	if s.Type != lbC.TypeOutboundEval {
		return "", false
	}
	options, ok := s.Options.(*lbO.OutboundEvalServiceOptions)
	if !ok || options.Token == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(options.Token))
	return hex.EncodeToString(sum[:]), true
}
