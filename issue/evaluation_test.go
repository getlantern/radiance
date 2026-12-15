package issue

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEvaluationArchiveExcludesPrivateFiles(t *testing.T) {
	dir := t.TempDir()
	const canary = "PRIVATE-EVAL-CANARY-92"
	var paths []string
	for _, name := range []string{"config.json", "debug-box-options.json", "outbound-eval-state", "outbound-eval-state.tmp-42", "outbound-eval-grant", "config.invalid.json"} {
		p := filepath.Join(dir, name)
		paths = append(paths, p)
		data := `{"services":[{"type":"outbound-eval","tag":"overlay-eval","token":"` + canary + `"}],"tag":"ordinary"}`
		if name == "config.invalid.json" {
			data = canary
		}
		require.NoError(t, os.WriteFile(p, []byte(data), 0600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lantern.log"), []byte("connected\n"), 0600))
	blob, err := buildIssueArchive(slog.Default(), dir, paths, 1<<20)
	require.NoError(t, err)
	found := false
	for _, entry := range readZipEntries(t, blob) {
		require.NotContains(t, entry.name, "outbound-eval")
		require.NotContains(t, entry.content, canary)
		if entry.name == "attachments/config.json" {
			found = true
			require.Contains(t, entry.content, "ordinary")
			require.JSONEq(t, `{"services":[],"tag":"ordinary"}`, string(entry.content))
		}
	}
	require.True(t, found)
}
