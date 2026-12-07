//go:build unix

package main

import (
	"errors"
	"net"
	"syscall"
)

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
