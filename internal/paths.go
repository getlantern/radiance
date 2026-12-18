package internal

import (
	"os"
	"path/filepath"
	"runtime"
)

const (
	DebugBoxOptionsFileName = "debug-box-options.json"
	// EvalStateFileName names the outbound-eval service's state file in the
	// data directory. Renaming it orphans the recorded tokens, so a finished
	// token is handed new work and an unfinished assignment is measured again.
	EvalStateFileName          = "outbound-eval-state"
	EvalServiceTag             = "overlay-eval"
	ConfigFileName             = "config.json"
	ConfigInvalidFileName      = "config.invalid.json"
	ServersFileName            = "servers.json"
	ServersInvalidFileName     = "servers.invalid.json"
	SplitTunnelFileName        = "split-tunnel.json"
	SplitTunnelInvalidFileName = "split-tunnel.invalid.json"
	LogFileName                = "lantern.log"
	CrashLogFileName           = "lantern-crash.log"
	MemoryDumpFileName         = "lantern-memdump.txt"
)

// DetourServersFileName holds the servers that dial through detours
// (servers.Server.Detours), apart from ServersFileName so a build from before
// them, which would build one without its detours and fail the whole box,
// never reads one.
const DetourServersFileName = "servers-detours.json"

func DefaultDataPath() string {
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(os.Getenv("ProgramData"), "Lantern")
	case "darwin":
		return "/Library/Application Support/Lantern"
	case "linux":
		return "/var/lib/lantern"
	default:
		return ""
	}
}

func DefaultLogPath() string {
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(os.Getenv("ProgramData"), "Lantern")
	case "darwin":
		return "/Library/Logs/Lantern"
	case "linux":
		return "/var/log/lantern"
	default:
		return ""
	}
}
