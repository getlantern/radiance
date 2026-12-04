package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strings"
)

type simDevice struct {
	UDID        string `json:"udid"`
	Name        string `json:"name"`
	State       string `json:"state"`
	IsAvailable bool   `json:"isAvailable"`
	runtime     string
}

// bootDevice finds the simulator named or identified by want, or the first
// available iPhone on the newest iOS runtime when want is empty, and boots it
// if it isn't booted.
func bootDevice(want string) (simDevice, error) {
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
	rt := strings.TrimPrefix(dev.runtime, "com.apple.CoreSimulator.SimRuntime.")
	if dev.State == "Booted" {
		progressf("using %s (%s)", dev.Name, rt)
	} else {
		progressf("booting %s (%s)", dev.Name, rt)
		if out, err := exec.Command("xcrun", "simctl", "boot", dev.UDID).CombinedOutput(); err != nil {
			return simDevice{}, fmt.Errorf("simctl boot %s: %w: %s", dev.UDID, err, out)
		}
	}
	if out, err := exec.Command("xcrun", "simctl", "bootstatus", dev.UDID, "-b").CombinedOutput(); err != nil {
		return simDevice{}, fmt.Errorf("simctl bootstatus %s: %w: %s", dev.UDID, err, out)
	}
	return dev, nil
}
