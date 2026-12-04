package main

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/sys/unix"
)

// openUTUN runs iosmem-tund through sudo and returns the utun it creates. The
// utun and its route last until every descriptor to it is closed.
func openUTUN(tund string) (fd int, name string, err error) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return -1, "", err
	}
	defer unix.Close(pair[0])
	child := os.NewFile(uintptr(pair[1]), "iosmem-tund")
	var stderr bytes.Buffer
	cmd := exec.Command("sudo", tund)
	cmd.Stdin, cmd.Stderr = child, &stderr
	err = cmd.Start()
	child.Close()
	if err != nil {
		return -1, "", err
	}
	buf, oob := make([]byte, 64), make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, recvErr := unix.Recvmsg(pair[0], buf, oob, 0)
	if err := cmd.Wait(); err != nil {
		return -1, "", fmt.Errorf("%s: %w: %s", tund, err, strings.TrimSpace(stderr.String()))
	}
	if recvErr != nil {
		return -1, "", recvErr
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) != 1 {
		return -1, "", fmt.Errorf("%s sent no descriptor", tund)
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		return -1, "", fmt.Errorf("%s sent no descriptor", tund)
	}
	// Darwin can't receive a descriptor close-on-exec, and a child that inherits
	// the utun keeps it up after iosmem exits.
	unix.CloseOnExec(fds[0])
	return fds[0], string(buf[:n]), nil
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
