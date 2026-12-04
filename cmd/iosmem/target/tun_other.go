//go:build !unix

package main

import (
	"errors"
	"net"
)

func receiveTUN(*net.UnixConn) (int, error) { return -1, errors.New("unsupported platform") }
