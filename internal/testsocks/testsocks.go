// Package testsocks provides a SOCKS5 CONNECT proxy standing in for radiance's
// local bypass proxy in tests.
//
// Production runs a sing-box mixed inbound, and the bypass package's own tests
// use one. Callers that only need something on the far end of the proxy port
// take this instead, to keep the whole sing-box stack out of their test binary
// — it has to be pushed to a device on every android run.
package testsocks

import (
	"bufio"
	"io"
	"net"
	"testing"

	"github.com/getlantern/radiance/internal/localproxy"

	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/protocol/socks/socks5"
	"github.com/stretchr/testify/require"
)

// Listen starts a SOCKS5 CONNECT proxy and publishes it as the bypass endpoint for the test.
func Listen(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	t.Cleanup(localproxy.Publish(localproxy.Endpoints{Bypass: ln.Addr().(*net.TCPAddr).AddrPort()}))
	go serve(ln)
}

func serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handle(conn)
	}
}

func handle(conn net.Conn) {
	defer conn.Close()

	reader := bufio.NewReader(conn)
	if _, err := socks5.ReadAuthRequest(reader); err != nil {
		return
	}
	if err := socks5.WriteAuthResponse(conn, socks5.AuthResponse{Method: socks5.AuthTypeNotRequired}); err != nil {
		return
	}
	request, err := socks5.ReadRequest(reader)
	if err != nil {
		return
	}
	if request.Command != socks5.CommandConnect {
		socks5.WriteResponse(conn, socks5.Response{ReplyCode: socks5.ReplyCodeUnsupported})
		return
	}

	upstream, err := net.Dial("tcp", request.Destination.String())
	if err != nil {
		socks5.WriteResponse(conn, socks5.Response{ReplyCode: socks5.ReplyCodeForError(err)})
		return
	}
	defer upstream.Close()

	err = socks5.WriteResponse(conn, socks5.Response{
		ReplyCode: socks5.ReplyCodeSuccess,
		Bind:      M.SocksaddrFromNet(upstream.LocalAddr()),
	})
	if err != nil {
		return
	}

	done := make(chan struct{}, 2)
	// Copy from reader, not conn: it may hold bytes the client pipelined behind
	// the CONNECT request.
	go splice(upstream, reader, done)
	go splice(conn, upstream, done)
	<-done
	<-done
}

// splice copies src into dst, then half-closes dst when it supports it, so that
// an upstream waiting on EOF — an echo server, or an HTTP server reading a
// request body — sees the stream end rather than stalling until the test times
// out.
func splice(dst io.Writer, src io.Reader, done chan<- struct{}) {
	io.Copy(dst, src)
	if hc, ok := dst.(interface{ CloseWrite() error }); ok {
		hc.CloseWrite()
	}
	done <- struct{}{}
}
