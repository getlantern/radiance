// Command iosmem measures radiance's memory footprint under the iOS Network
// Extension's limits and compares builds, to catch changes that would get the
// extension killed by jetsam.
//
// It runs the GOOS=ios backend in the iOS simulator on a real utun, against
// local samizdat servers, drives traffic through it from the host, and records
// phys_footprint, the figure jetsam enforces. It needs macOS with Xcode's iOS
// simulator, and run and compare need sudo to create the utun; see README.md.
//
// Usage:
//
//	iosmem build -src DIR -o FILE           build the simulator target from a radiance tree
//	sudo iosmem run -target FILE [-runs N]  measure one build
//	sudo iosmem compare -a FILE -b FILE     measure two builds alternately and judge the difference
//	iosmem boot                             start booting the simulator, without waiting
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "build":
		err = cmdBuild(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "compare":
		err = cmdCompare(os.Args[2:])
	case "boot":
		err = cmdBoot(os.Args[2:])
	case "servers":
		err = cmdServers(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "iosmem:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: iosmem build|run|compare|boot [flags]; see go doc ./cmd/iosmem")
	os.Exit(2)
}
