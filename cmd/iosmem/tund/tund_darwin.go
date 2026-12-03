// Command iosmem-tund creates the utun that cmd/iosmem's simulated extension
// reads, and passes its descriptor to the caller.
//
// Creating and addressing a utun needs root, so it is installed root-owned and
// run through sudo; it takes no arguments and reads no environment. Standard
// input must be a Unix socket: the descriptor goes back over it with
// SCM_RIGHTS, with the interface name as the message. The utun gets the fixed
// address the extension's tunnel uses, which routes its /30 peer, and a route
// for the fake-IP range; the host's other traffic never enters it. The kernel
// destroys the utun, and its routes, once the last descriptor to it is closed.
package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

// These match radiance's TUN under a Network Extension: tunPrefix4 in
// vpn/boxoptions_default.go, the 4064-byte MTU sing-box picks there, and the
// fake-IP range in vpn/dnsoptions.go. cmd/iosmem/target refuses a TUN whose
// address or MTU differ, and a run fails if the sink doesn't resolve into the
// fake-IP range, so a change on radiance's side fails loudly instead of
// measuring a different interface.
const (
	localAddr   = "10.10.1.1"
	peerAddr    = "10.10.1.2"
	netmask     = "255.255.255.252"
	mtu         = "4064"
	fakeIPRange = "198.18.0.0/15"
)

const (
	sysprotoControl = 2 // SYSPROTO_CONTROL
	utunOptIfname   = 2 // UTUN_OPT_IFNAME
)

var utunName = regexp.MustCompile(`^utun[0-9]+$`)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "iosmem-tund:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 1 {
		return fmt.Errorf("takes no arguments")
	}
	if sa, err := unix.Getsockname(0); err != nil {
		return fmt.Errorf("standard input must be a Unix socket: %w", err)
	} else if _, ok := sa.(*unix.SockaddrUnix); !ok {
		return fmt.Errorf("standard input must be a Unix socket")
	}
	if err := checkHost(); err != nil {
		return err
	}

	fd, name, err := openUTUN()
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := command("/sbin/ifconfig", name, "inet", localAddr, peerAddr,
		"netmask", netmask, "mtu", mtu, "up"); err != nil {
		return fmt.Errorf("configuring %s: %w", name, err)
	}
	if err := command("/sbin/route", "-q", "-n", "add", "-net", fakeIPRange,
		"-interface", name); err != nil {
		return fmt.Errorf("routing %s to %s: %w", fakeIPRange, name, err)
	}
	return unix.Sendmsg(0, []byte(name), unix.UnixRights(fd), nil, 0)
}

func openUTUN() (int, string, error) {
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, sysprotoControl)
	if err != nil {
		return -1, "", fmt.Errorf("control socket: %w", err)
	}
	info := &unix.CtlInfo{}
	copy(info.Name[:], "com.apple.net.utun_control")
	if err := unix.IoctlCtlInfo(fd, info); err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("utun control lookup: %w", err)
	}
	if err := unix.Connect(fd, &unix.SockaddrCtl{ID: info.Id, Unit: 0}); err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("creating utun: %w", err)
	}
	name, err := unix.GetsockoptString(fd, sysprotoControl, utunOptIfname)
	if err != nil {
		unix.Close(fd)
		return -1, "", fmt.Errorf("utun name: %w", err)
	}
	if !utunName.MatchString(name) {
		unix.Close(fd)
		return -1, "", fmt.Errorf("unexpected utun name %q", name)
	}
	return fd, name, nil
}

func command(path string, args ...string) error {
	out, err := exec.Command(path, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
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
	local, peer := net.ParseIP(localAddr), net.ParseIP(peerAddr)
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && (ipn.Contains(local) || ipn.Contains(peer)) {
			return fmt.Errorf("%s is already reachable through %s; stop the host VPN or leave that network first", localAddr, ipn)
		}
	}
	return nil
}
