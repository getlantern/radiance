package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type runConfig struct {
	target     string
	serversBin string
	tun        int
	device     simDevice
	servers    int
	limitMiB   uint64
	logLevel   string
	scenario   scenario
	outDir     string
}

func runFlags(fs *flag.FlagSet) (*runConfig, *string) {
	rc := &runConfig{scenario: defaultScenario}
	self, _ := os.Executable()
	fs.StringVar(&rc.serversBin, "servers-bin", self, "iosmem binary whose servers subcommand runs the samizdat servers")
	fs.IntVar(&rc.servers, "servers", 6, "samizdat servers in the config")
	fs.Uint64Var(&rc.limitMiB, "limit-mib", 50, "jetsam limit, in MiB of phys_footprint")
	fs.StringVar(&rc.logLevel, "log-level", "info", "radiance log level")
	fs.IntVar(&rc.scenario.burstConns, "burst", rc.scenario.burstConns, "connections in the burst")
	device := fs.String("device", "", "simulator name or UDID (default: an iPhone on the newest iOS runtime)")
	return rc, device
}

func cmdRun(args []string) error {
	if os.Geteuid() == 0 {
		return asSudoUser()
	}
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	rc, device := runFlags(fs)
	fs.StringVar(&rc.target, "target", "", "simulator target built by iosmem build")
	runs := fs.Int("runs", 1, "number of runs")
	out := fs.String("out", "iosmem-out", "results directory")
	fs.Parse(args)
	if rc.target == "" {
		return errors.New("-target is required")
	}
	var err error
	if rc.tun, err = inheritedUTUN(); err != nil {
		return err
	}
	defer unix.Close(rc.tun)
	if rc.device, err = bootDevice(*device); err != nil {
		return err
	}
	if err := warmUp(rc.device, rc.target); err != nil {
		return err
	}
	for i := 1; i <= *runs; i++ {
		rc.outDir = filepath.Join(*out, fmt.Sprintf("run-%d", i))
		progressf("run %d of %d", i, *runs)
		res, err := measure(*rc)
		if err != nil {
			return fmt.Errorf("run %d: %w", i, err)
		}
		fmt.Println(res.line())
	}
	return nil
}

// drainTUN discards packets queued on the shared utun while no target read it.
func drainTUN(fd int) {
	buf := make([]byte, 64<<10)
	for range 4096 {
		if _, _, err := unix.Recvfrom(fd, buf, unix.MSG_DONTWAIT); err != nil {
			return
		}
	}
}

// measure performs one run and writes its samples, logs and result under
// rc.outDir.
func measure(rc runConfig) (res runResult, err error) {
	if err := os.MkdirAll(rc.outDir, 0o755); err != nil {
		return res, err
	}
	// simctl spawn doesn't resolve a relative path against our working directory.
	if rc.target, err = filepath.Abs(rc.target); err != nil {
		return res, err
	}
	// Short, because the IPC socket inside it must fit in sun_path.
	work, err := os.MkdirTemp("/tmp", "iosmem")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(work)
	dataDir := filepath.Join(work, "d")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return res, err
	}

	iface, ip, err := defaultInterface()
	if err != nil {
		return res, err
	}
	serversLog, err := os.Create(filepath.Join(rc.outDir, "servers.log"))
	if err != nil {
		return res, err
	}
	defer serversLog.Close()
	servers, stopServers, err := startServers(rc.serversBin, rc.servers, ip, serversLog)
	if err != nil {
		return res, err
	}
	defer stopServers()
	cfg, err := buildConfig(servers.Outbounds)
	if err != nil {
		return res, err
	}
	if err := os.WriteFile(filepath.Join(dataDir, "config.json"), cfg, 0o644); err != nil {
		return res, err
	}

	tunFD, err := unix.FcntlInt(uintptr(rc.tun), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return res, err
	}
	defer func() {
		if tunFD >= 0 {
			unix.Close(tunFD)
		}
	}()

	ctlPath := filepath.Join(work, "c.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: ctlPath, Net: "unix"})
	if err != nil {
		return res, err
	}
	defer ln.Close()
	samplesPath := filepath.Join(rc.outDir, "samples.csv")
	absSamples, err := filepath.Abs(samplesPath)
	if err != nil {
		return res, err
	}
	targetLog, err := os.Create(filepath.Join(rc.outDir, "target.log"))
	if err != nil {
		return res, err
	}
	defer targetLog.Close()
	spawn := exec.Command("xcrun", "simctl", "spawn", rc.device.UDID, rc.target,
		"-ctl", ctlPath, "-data", dataDir, "-samples", absSamples,
		"-iface", iface.Name, "-limit-mib", strconv.FormatUint(rc.limitMiB, 10), "-log-level", rc.logLevel)
	spawn.Stdout, spawn.Stderr = targetLog, targetLog
	if err := spawn.Start(); err != nil {
		return res, err
	}
	spawned := time.Now()
	exited := make(chan struct{})
	var spawnErr error
	go func() {
		spawnErr = spawn.Wait()
		close(exited)
	}()
	// Killing simctl spawn may not take the target with it, and a target left
	// holding the shared utun would read the next run's packets.
	var pid int
	defer func() {
		select {
		case <-exited:
		case <-time.After(30 * time.Second):
			if pid > 0 {
				syscall.Kill(pid, syscall.SIGKILL)
			}
			spawn.Process.Kill()
			<-exited
		}
		if pid > 0 && !processGone(pid, 10*time.Second) {
			syscall.Kill(pid, syscall.SIGKILL)
			if !processGone(pid, 10*time.Second) && err == nil {
				err = fmt.Errorf("target %d still running after the run", pid)
			}
		}
		copyLogs(filepath.Join(dataDir, "logs"), filepath.Join(rc.outDir, "logs"))
	}()

	c, err := acceptCtl(ln, exited, &spawnErr)
	if err != nil {
		return res, err
	}
	if d := time.Since(spawned); d > 5*time.Second {
		progressf("%s: target took %s to connect", filepath.Base(rc.outDir), d.Round(time.Second))
	}
	defer c.close()
	hello, err := c.do("", 30*time.Second)
	if err != nil {
		return res, fmt.Errorf("target hello: %w", err)
	}
	p, _ := hello["pid"].(float64)
	if p <= 0 {
		return res, fmt.Errorf("target hello has no pid: %v", hello)
	}
	pid = int(p)
	drainTUN(rc.tun)
	if err := sendFD(c.conn, tunFD); err != nil {
		return res, err
	}
	unix.Close(tunFD)
	tunFD = -1
	if _, err := c.do("", 2*time.Minute); err != nil {
		return res, fmt.Errorf("target start: %w", err)
	}

	load, err := rc.scenario.run(c, filepath.Base(rc.outDir))
	res.Load = load
	if err != nil {
		c.do("quit", 30*time.Second)
		return res, err
	}
	if _, err := c.do("quit", 30*time.Second); err != nil {
		return res, err
	}
	// samples.csv is complete only once the target exits.
	select {
	case <-exited:
	case <-time.After(30 * time.Second):
		return res, errors.New("target did not exit within 30s of quit")
	}
	if spawnErr != nil {
		return res, fmt.Errorf("target exited after quit: %w", spawnErr)
	}

	f, err := os.Open(samplesPath)
	if err != nil {
		return res, err
	}
	samples, err := parseSamples(f)
	f.Close()
	if err != nil {
		return res, err
	}
	res = result(rc.target, rc.serversBin, rc.device.Name+" "+rc.device.runtime, rc.limitMiB, samples, load)
	b, _ := json.MarshalIndent(res, "", "  ")
	return res, os.WriteFile(filepath.Join(rc.outDir, "result.json"), b, 0o644)
}

func startServers(bin string, n int, ip net.IP, logTo io.Writer) (serversOutput, func(), error) {
	cmd := exec.Command(bin, "servers", "-n", strconv.Itoa(n), "-listen", ip.String(), "-v")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return serversOutput{}, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return serversOutput{}, nil, err
	}
	cmd.Stderr = logTo
	if err := cmd.Start(); err != nil {
		return serversOutput{}, nil, err
	}
	stop := func() {
		stdin.Close()
		cmd.Wait()
	}
	var out serversOutput
	line, err := bufio.NewReader(stdout).ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(line, &out)
	}
	if err != nil {
		stop()
		return serversOutput{}, nil, fmt.Errorf("servers: %w", err)
	}
	return out, stop, nil
}

// ctl is the command connection to the target.
type ctl struct {
	conn *net.UnixConn
	r    *bufio.Reader
}

// targetConnectTimeout bounds a target's launch, in a warm-up or a run. A
// target normally starts within seconds, but its first launch in a freshly
// booted CI simulator can take minutes.
const targetConnectTimeout = 5 * time.Minute

// acceptCtl waits for the target to connect, or for it to exit first, in
// which case *exitErr holds why.
func acceptCtl(ln *net.UnixListener, exited <-chan struct{}, exitErr *error) (*ctl, error) {
	type accepted struct {
		c   *net.UnixConn
		err error
	}
	ch := make(chan accepted, 1)
	go func() {
		c, err := ln.AcceptUnix()
		ch <- accepted{c, err}
	}()
	select {
	case a := <-ch:
		if a.err != nil {
			return nil, a.err
		}
		return &ctl{conn: a.c, r: bufio.NewReader(a.c)}, nil
	case <-exited:
		return nil, fmt.Errorf("target exited before connecting: %v; see target.log", *exitErr)
	case <-time.After(targetConnectTimeout):
		return nil, fmt.Errorf("target did not connect within %s", targetConnectTimeout)
	}
}

// do sends cmd, unless it is empty, and reads the target's reply.
func (c *ctl) do(cmd string, timeout time.Duration) (map[string]any, error) {
	c.conn.SetDeadline(time.Now().Add(timeout))
	if cmd != "" {
		if _, err := fmt.Fprintln(c.conn, cmd); err != nil {
			return nil, err
		}
	}
	line, err := c.r.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("%q: %w", cmd, err)
	}
	word, body, _ := strings.Cut(strings.TrimSpace(line), " ")
	var v map[string]any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return nil, fmt.Errorf("%q: bad reply %q", cmd, line)
	}
	if word != "ok" {
		return v, fmt.Errorf("%q: %v", cmd, v["error"])
	}
	return v, nil
}

func (c *ctl) close() { c.conn.Close() }

func copyLogs(from, to string) {
	entries, err := os.ReadDir(from)
	if err != nil {
		return
	}
	os.MkdirAll(to, 0o755)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		src, err := os.Open(filepath.Join(from, e.Name()))
		if err != nil {
			continue
		}
		dst, err := os.Create(filepath.Join(to, e.Name()))
		if err == nil {
			io.Copy(dst, src)
			dst.Close()
		}
		src.Close()
	}
}

// waitCtx sleeps for d unless ctx ends first.
func waitCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func processGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

func progressf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "iosmem: "+format+"\n", args...)
}
