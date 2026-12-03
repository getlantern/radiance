package main

import (
	"embed"
	"encoding/json"
	"os"
	"path/filepath"
)

// targetSource is the simulator target's code. Every build compiles this copy
// into the radiance tree being measured, so two builds being compared differ
// only in radiance, and an older tree with the same backend and libbox API can
// still be measured.
//
//go:embed target/*.go
var targetSource embed.FS

// targetPkg is where the overlay places the target in the measured tree. No
// real package has this name, so files on disk can't mix into the package.
const targetPkg = "cmd/iosmem-target-overlay"

// writeTargetOverlay writes the target's files under dir and returns the path
// of a go build -overlay file that adds them to the tree at src.
func writeTargetOverlay(src, dir string) (string, error) {
	entries, err := targetSource.ReadDir("target")
	if err != nil {
		return "", err
	}
	replace := map[string]string{}
	for _, e := range entries {
		b, err := targetSource.ReadFile("target/" + e.Name())
		if err != nil {
			return "", err
		}
		p := filepath.Join(dir, e.Name())
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return "", err
		}
		replace[filepath.Join(src, targetPkg, e.Name())] = p
	}
	b, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", err
	}
	overlay := filepath.Join(dir, "overlay.json")
	return overlay, os.WriteFile(overlay, b, 0o644)
}
