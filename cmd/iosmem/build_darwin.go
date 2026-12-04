package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// iosTags are the build tags lantern's iOS framework is built with: TAGS in
// lantern's Makefile plus with_low_memory, which its build-ios target adds.
const iosTags = "with_gvisor,with_quic,with_wireguard,with_utls,with_grpc,with_low_memory"

// simTarget is the clang target for arm64 iOS simulator binaries.
const simTarget = "arm64-apple-ios15.0-simulator"

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	src := fs.String("src", ".", "radiance source tree to measure")
	out := fs.String("o", "", "output path of the simulator target")
	tags := fs.String("tags", iosTags, "build tags")
	fs.Parse(args)
	if *out == "" {
		return fmt.Errorf("-o is required")
	}
	if os.Geteuid() == 0 {
		return errors.New("run iosmem build without sudo")
	}
	if runtime.GOARCH != "arm64" {
		return fmt.Errorf("building for the arm64 iOS simulator needs an Apple silicon Mac and an arm64 iosmem (this iosmem is %s)", runtime.GOARCH)
	}
	return buildTarget(*src, *out, *tags)
}

func buildTarget(src, out, tags string) error {
	src, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	out, err = filepath.Abs(out)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "iosmem-build")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	overlay, err := writeTargetOverlay(src, tmp)
	if err != nil {
		return err
	}
	// cgo runs in the package directory, so it must exist, empty, while the
	// overlay supplies the files.
	pkgDir := filepath.Join(src, targetPkg)
	if err := os.Mkdir(pkgDir, 0o755); err != nil {
		return fmt.Errorf("%s must not exist: %w", pkgDir, err)
	}
	defer os.Remove(pkgDir)
	sdk, err := xcrun("--sdk", "iphonesimulator", "--show-sdk-path")
	if err != nil {
		return err
	}
	clang, err := xcrun("--sdk", "iphonesimulator", "--find", "clang")
	if err != nil {
		return err
	}
	clangxx, err := xcrun("--sdk", "iphonesimulator", "--find", "clang++")
	if err != nil {
		return err
	}
	cmd := exec.Command("go", "build", "-overlay", overlay, "-trimpath", "-tags", tags,
		"-ldflags", "-w -s -checklinkname=0", "-o", out, "./"+targetPkg)
	cmd.Dir = src
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=1", "GOOS=ios", "GOARCH=arm64",
		"CC="+goQuote(clang)+" -isysroot "+goQuote(sdk)+" -target "+simTarget,
		"CXX="+goQuote(clangxx)+" -isysroot "+goQuote(sdk)+" -target "+simTarget,
		"CGO_CFLAGS=-target "+simTarget,
		"CGO_CXXFLAGS=-target "+simTarget,
		"CGO_LDFLAGS=-target "+simTarget,
	)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("building target in %s: %w", src, err)
	}
	return nil
}

// goQuote quotes s as one argument of a variable Go splits into arguments,
// such as CC. Go strips the quotes and has no escapes, so s must not contain
// both quote characters.
func goQuote(s string) string {
	if strings.ContainsRune(s, '\'') {
		return `"` + s + `"`
	}
	return "'" + s + "'"
}

func xcrun(args ...string) (string, error) {
	b, err := exec.Command("xcrun", args...).Output()
	if err != nil {
		return "", fmt.Errorf("xcrun %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(b)), nil
}
