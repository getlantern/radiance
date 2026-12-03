// Command target runs radiance's backend in the iOS simulator the way lantern's
// Network Extension does, records its memory footprint, and takes commands
// from cmd/iosmem over a Unix socket.
//
// It must be built with GOOS=ios for the simulator: radiance's iOS-only
// memory settings and memmon are selected at compile time.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	"github.com/getlantern/radiance/backend"
	"github.com/getlantern/radiance/common/env"
	"github.com/getlantern/radiance/ipc"
	"github.com/getlantern/radiance/vpn"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "iosmem target:", err)
		os.Exit(1)
	}
}

func run() error {
	ctlPath := flag.String("ctl", "", "Unix socket cmd/iosmem listens on")
	dataDir := flag.String("data", "", "data directory, as the extension's app-group data dir")
	ifaceName := flag.String("iface", "en0", "host interface reported as the default interface")
	limitMiB := flag.Uint64("limit-mib", 50, "jetsam limit the stand-in os_proc_available_memory reports headroom against")
	samplesPath := flag.String("samples", "", "CSV file the footprint samples go to")
	every := flag.Duration("every", 50*time.Millisecond, "sampling interval")
	logLevel := flag.String("log-level", "info", "radiance log level; lantern release builds use info")
	flag.Parse()
	if *ctlPath == "" || *dataDir == "" || *samplesPath == "" {
		return errors.New("-ctl, -data and -samples are required")
	}

	conn, err := net.Dial("unix", *ctlPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	fmt.Fprintf(conn, "ok {\"pid\":%d}\n", os.Getpid())
	tunFD, err := receiveTUN(conn.(*net.UnixConn))
	if err != nil {
		return fmt.Errorf("receiving TUN: %w", err)
	}
	iface, err := net.InterfaceByName(*ifaceName)
	if err != nil {
		return err
	}

	setJetsamLimit(*limitMiB << 20)
	if !standInResolved() {
		return errors.New("dlsym does not resolve os_proc_available_memory to the stand-in; memmon would see no headroom")
	}
	s, err := startSampler(*samplesPath, *every)
	if err != nil {
		return err
	}
	defer s.stop()

	plat := &platform{tunFD: int32(tunFD), iface: iface}
	ctx := context.Background()
	lb, err := backend.NewLocalBackend(ctx, backend.Options{
		DataDir:                   *dataDir,
		LogDir:                    filepath.Join(*dataDir, "logs"),
		LogLevel:                  *logLevel,
		DeviceID:                  "iosmem",
		PreserveTelemetryConsent:  true,
		ResetTelemetryConsentOnce: true,
		PlatformInterface:         plat,
		EnvOverrides:              map[string]string{string(env.DisableFetch): "true"},
	})
	if err != nil {
		return err
	}
	defer lb.Close()
	// As lantern's startIPCServer: the IPC server first, then Start detached.
	srv := ipc.NewServer(lb, false)
	if err := srv.Start(); err != nil {
		return err
	}
	defer srv.Close()
	go lb.Start()

	return serve(ctx, conn, lb, plat, s)
}

// serve answers one command per line until "quit" or the connection closes.
// Each reply is one line: "ok" or "err", then a JSON object.
func serve(ctx context.Context, conn net.Conn, lb *backend.LocalBackend, plat *platform, s *sampler) error {
	sc := bufio.NewScanner(conn)
	reply := func(err error, v map[string]any) {
		if v == nil {
			v = map[string]any{}
		}
		f, p, _ := readFootprint()
		v["footprint"], v["peak"] = f, p
		word := "ok"
		if err != nil {
			word, v["error"] = "err", err.Error()
		}
		b, _ := json.Marshal(v)
		fmt.Fprintf(conn, "%s %s\n", word, b)
	}
	reply(nil, map[string]any{"ready": true})
	for sc.Scan() {
		cmd, arg, _ := strings.Cut(sc.Text(), " ")
		switch cmd {
		case "connect":
			cctx, cancel := context.WithTimeout(ctx, time.Minute)
			err := lb.ConnectVPN(cctx, vpn.AutoSelectTag)
			cancel()
			reply(err, nil)
		case "status":
			reply(nil, map[string]any{"status": string(lb.VPNStatus())})
		case "phase":
			s.mark(arg)
			reply(nil, nil)
		case "netchange":
			plat.networkChange()
			reply(nil, nil)
		case "gc":
			runtime.GC()
			reply(nil, nil)
		case "heap":
			reply(writeHeap(arg), nil)
		case "disconnect":
			reply(lb.DisconnectVPN(), nil)
		case "quit":
			reply(nil, nil)
			return nil
		default:
			reply(fmt.Errorf("unknown command %q", cmd), nil)
		}
	}
	return sc.Err()
}

func writeHeap(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return pprof.Lookup("heap").WriteTo(f, 0)
}

// receiveTUN reads the utun descriptor cmd/iosmem passes on connect.
func receiveTUN(c *net.UnixConn) (int, error) {
	buf := make([]byte, 64)
	oob := make([]byte, syscall.CmsgSpace(4))
	_, oobn, _, _, err := c.ReadMsgUnix(buf, oob)
	if err != nil {
		return -1, err
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return -1, err
	}
	for _, m := range msgs {
		fds, err := syscall.ParseUnixRights(&m)
		if err == nil && len(fds) == 1 {
			return fds[0], nil
		}
	}
	return -1, errors.New("no descriptor in the first message")
}
