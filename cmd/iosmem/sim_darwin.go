package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type simDevice struct {
	UDID        string `json:"udid"`
	Name        string `json:"name"`
	State       string `json:"state"`
	IsAvailable bool   `json:"isAvailable"`
	runtime     string
}

// cmdBoot starts booting the simulator run and compare would use, without
// waiting, so the boot can overlap other work.
func cmdBoot(args []string) error {
	fs := flag.NewFlagSet("boot", flag.ExitOnError)
	device := fs.String("device", "", "simulator name or UDID (default: an iPhone on the newest iOS runtime)")
	fs.Parse(args)
	if os.Geteuid() == 0 {
		return errors.New("run iosmem boot without sudo")
	}
	dev, err := findDevice(*device)
	if err != nil {
		return err
	}
	progressf("booting %s (%s)", dev.Name, dev.runtimeName())
	return startBoot(dev)
}

// bootDevice returns the simulator findDevice picks once it has booted.
func bootDevice(want string) (simDevice, error) {
	dev, err := findDevice(want)
	if err != nil {
		return simDevice{}, err
	}
	if dev.State == "Booted" {
		progressf("using %s (%s)", dev.Name, dev.runtimeName())
	} else {
		progressf("booting %s (%s)", dev.Name, dev.runtimeName())
		if err := startBoot(dev); err != nil {
			return simDevice{}, err
		}
	}
	if out, err := exec.Command("xcrun", "simctl", "bootstatus", dev.UDID, "-b").CombinedOutput(); err != nil {
		return simDevice{}, fmt.Errorf("simctl bootstatus %s: %w: %s", dev.UDID, err, out)
	}
	return dev, nil
}

// startBoot starts dev booting if it is shut down.
func startBoot(dev simDevice) error {
	if dev.State != "Shutdown" {
		return nil
	}
	if out, err := exec.Command("xcrun", "simctl", "boot", dev.UDID).CombinedOutput(); err != nil {
		return fmt.Errorf("simctl boot %s: %w: %s", dev.UDID, err, out)
	}
	return nil
}

// warmUp launches target in dev once, with -h so it exits at once, so the slow
// first launch after a boot doesn't count against a run.
func warmUp(dev simDevice, target string) error {
	target, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	progressf("warming up with %s", filepath.Base(target))
	ctx, cancel := context.WithTimeout(context.Background(), targetConnectTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "xcrun", "simctl", "spawn", dev.UDID, target, "-h")
	// Killing simctl spawn may leave the target holding its output pipe.
	cmd.WaitDelay = 10 * time.Second
	start := time.Now()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("warming up with %s: %w: %s", target, err, strings.TrimSpace(string(out)))
	}
	if d := time.Since(start); d > 5*time.Second {
		progressf("warm-up took %s", d.Round(time.Second))
	}
	return nil
}

func (d simDevice) runtimeName() string {
	return strings.TrimPrefix(d.runtime, "com.apple.CoreSimulator.SimRuntime.")
}

// findDevice returns the simulator named or identified by want, or the first
// available iPhone on the newest iOS runtime when want is empty.
func findDevice(want string) (simDevice, error) {
	out, err := exec.Command("xcrun", "simctl", "list", "devices", "available", "-j").Output()
	if err != nil {
		return simDevice{}, fmt.Errorf("simctl list: %w", err)
	}
	var list struct {
		Devices map[string][]simDevice `json:"devices"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return simDevice{}, err
	}
	var runtimes []string
	for rt := range list.Devices {
		if strings.Contains(rt, "SimRuntime.iOS") {
			runtimes = append(runtimes, rt)
		}
	}
	// Runtime identifiers end in the version (iOS-26-4), so the newest sorts last
	// for any two versions with the same number of digits.
	sort.Strings(runtimes)
	var dev simDevice
	for i := len(runtimes) - 1; i >= 0 && dev.UDID == ""; i-- {
		for _, d := range list.Devices[runtimes[i]] {
			if want != "" && d.UDID != want && d.Name != want {
				continue
			}
			if want == "" && !strings.HasPrefix(d.Name, "iPhone") {
				continue
			}
			dev, dev.runtime = d, runtimes[i]
			break
		}
	}
	if dev.UDID == "" {
		return simDevice{}, fmt.Errorf("no available iOS simulator matches %q", want)
	}
	return dev, nil
}
