package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// The utun matches the TUN radiance builds under a Network Extension: the
// address in radiance's tunPrefix4, the 4064-byte MTU sing-box picks there, and
// radiance's fake-IP range. The target refuses a TUN with another address or
// MTU, and a run fails if the sink resolves outside the fake-IP range.
const (
	utunLocalAddr   = "10.10.1.1"
	utunPeerAddr    = "10.10.1.2"
	utunNetmask     = "255.255.255.252"
	utunMTU         = "4064"
	utunFakeIPRange = "198.18.0.0/15"
)

const (
	sysprotoControl = 2 // SYSPROTO_CONTROL
	utunOptIfname   = 2 // UTUN_OPT_IFNAME
)

// utunFDEnv holds the number of the utun descriptor a root iosmem hands down.
const utunFDEnv = "IOSMEM_UTUN_FD"

// ngroupsMax is NGROUPS_MAX: setgroups fails with more groups than this, and
// admin accounts often belong to more.
const ngroupsMax = 16

var utunName = regexp.MustCompile(`^utun[0-9]+$`)

// asSudoUser creates the utun as root, then runs this iosmem again with the
// same arguments as the user who ran sudo, hands it the utun, and exits with
// its status.
func asSudoUser() error {
	cred, home, name, err := sudoUser()
	if err != nil {
		return err
	}
	if err := checkHost(); err != nil {
		return err
	}
	progressf("creating the utun")
	fd, err := createUTUN()
	if err != nil {
		return err
	}
	tun := os.NewFile(uintptr(fd), "utun")
	self, err := os.Executable()
	if err != nil {
		tun.Close()
		return err
	}
	cmd := exec.Command(self, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{tun}
	// ExtraFiles start at descriptor 3.
	cmd.Env = append(userEnv(home, name), utunFDEnv+"=3")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	sigs := make(chan os.Signal, 1)
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		// Handling an ignored signal would stop the user's iosmem ignoring it.
		if !signal.Ignored(s) {
			signal.Notify(sigs, s)
		}
	}
	err = cmd.Start()
	tun.Close()
	if err != nil {
		return err
	}
	go func() {
		for s := range sigs {
			cmd.Process.Signal(s)
		}
	}()
	err = cmd.Wait()
	if exit, ok := err.(*exec.ExitError); ok {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			os.Exit(128 + int(ws.Signal()))
		}
		os.Exit(max(exit.ExitCode(), 1))
	}
	return err
}

// sudoUser returns the credentials, home directory and name of the user who
// ran sudo.
func sudoUser() (*syscall.Credential, string, string, error) {
	uid, uerr := strconv.ParseUint(os.Getenv("SUDO_UID"), 10, 32)
	gid, gerr := strconv.ParseUint(os.Getenv("SUDO_GID"), 10, 32)
	if uerr != nil || gerr != nil || uid == 0 {
		return nil, "", "", errors.New("run iosmem through sudo from your own account, not as root")
	}
	u, err := user.LookupId(strconv.FormatUint(uid, 10))
	if err != nil {
		return nil, "", "", err
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil, "", "", err
	}
	cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: setgroupsList(gid, ids)}
	return cred, u.HomeDir, u.Username, nil
}

// setgroupsList returns gid followed by the other ids, capped at ngroupsMax.
func setgroupsList(gid uint64, ids []string) []uint32 {
	groups := []uint32{uint32(gid)}
	for _, id := range ids {
		g, err := strconv.ParseUint(id, 10, 32)
		if err == nil && g != gid && len(groups) < ngroupsMax {
			groups = append(groups, uint32(g))
		}
	}
	return groups
}

func userEnv(home, name string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "HOME", "USER", "LOGNAME", utunFDEnv:
		default:
			env = append(env, kv)
		}
	}
	return append(env, "HOME="+home, "USER="+name, "LOGNAME="+name)
}

// createUTUN returns a utun that the kernel destroys, along with its routes,
// once the last descriptor to it is closed.
func createUTUN() (int, error) {
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, sysprotoControl)
	if err != nil {
		return -1, fmt.Errorf("control socket: %w", err)
	}
	unix.CloseOnExec(fd)
	name, err := connectUTUN(fd)
	if err == nil {
		err = command("/sbin/ifconfig", name, "inet", utunLocalAddr, utunPeerAddr,
			"netmask", utunNetmask, "mtu", utunMTU, "up")
	}
	if err == nil {
		err = command("/sbin/route", "-q", "-n", "add", "-net", utunFakeIPRange, "-interface", name)
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func connectUTUN(fd int) (string, error) {
	info := &unix.CtlInfo{}
	copy(info.Name[:], "com.apple.net.utun_control")
	if err := unix.IoctlCtlInfo(fd, info); err != nil {
		return "", fmt.Errorf("utun control lookup: %w", err)
	}
	if err := unix.Connect(fd, &unix.SockaddrCtl{ID: info.Id, Unit: 0}); err != nil {
		return "", fmt.Errorf("creating utun: %w", err)
	}
	return utunIfname(fd)
}

func utunIfname(fd int) (string, error) {
	name, err := unix.GetsockoptString(fd, sysprotoControl, utunOptIfname)
	if err != nil {
		return "", fmt.Errorf("utun name: %w", err)
	}
	if !utunName.MatchString(name) {
		return "", fmt.Errorf("unexpected utun name %q", name)
	}
	return name, nil
}

// inheritedUTUN returns the utun named by utunFDEnv.
func inheritedUTUN() (int, error) {
	v := os.Getenv(utunFDEnv)
	if v == "" {
		return -1, errors.New("creating the utun needs root; run iosmem with sudo")
	}
	os.Unsetenv(utunFDEnv)
	fd, err := strconv.Atoi(v)
	if err != nil {
		return -1, fmt.Errorf("%s=%q: %w", utunFDEnv, v, err)
	}
	if _, err := utunIfname(fd); err != nil {
		return -1, fmt.Errorf("descriptor %d is not a utun: %w", fd, err)
	}
	// A child that inherits the utun keeps it up after iosmem exits.
	unix.CloseOnExec(fd)
	return fd, nil
}

func command(path string, args ...string) error {
	out, err := exec.Command(path, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// checkHost refuses a host where the utun would take over an address another
// interface already reaches, or would let packets written to it be forwarded
// off the host.
func checkHost() error {
	for _, name := range []string{"net.inet.ip.forwarding", "net.inet6.ip6.forwarding"} {
		fwd, err := unix.SysctlUint32(name)
		if err != nil {
			return fmt.Errorf("reading %s: %w", name, err)
		}
		if fwd != 0 {
			return fmt.Errorf("%s is on; turn it off first", name)
		}
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return err
	}
	local, peer := net.ParseIP(utunLocalAddr), net.ParseIP(utunPeerAddr)
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && (ipn.Contains(local) || ipn.Contains(peer)) {
			return fmt.Errorf("%s is already reachable through %s; stop the host VPN or leave that network first", utunLocalAddr, ipn)
		}
	}
	return nil
}

// sendFD passes fd over c with SCM_RIGHTS.
func sendFD(c *net.UnixConn, fd int) error {
	_, _, err := c.WriteMsgUnix([]byte("tun"), unix.UnixRights(fd), nil)
	return err
}

// defaultInterface returns the host's default-route interface, which the
// target reports as the device's network, and its IPv4 address, which the
// servers listen on.
func defaultInterface() (*net.Interface, net.IP, error) {
	out, err := exec.Command("/sbin/route", "-n", "get", "default").Output()
	if err != nil {
		return nil, nil, fmt.Errorf("route get default: %w", err)
	}
	var name string
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && k == "interface" {
			name = strings.TrimSpace(v)
		}
	}
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, nil, fmt.Errorf("default interface %q: %w", name, err)
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, nil, err
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
			return iface, ipn.IP, nil
		}
	}
	return nil, nil, fmt.Errorf("default interface %s has no IPv4 address", name)
}
