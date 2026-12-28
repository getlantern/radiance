//go:build !ios

package proxylessprobe

import (
	"context"
	"errors"
	"net"
	"net/http/httptrace"

	C "github.com/getlantern/common"
	"github.com/sagernet/quic-go"
	"github.com/sagernet/quic-go/http3"
)

func (pr *prober) fetchQUIC(ctx context.Context, path Path, t target, strategy string) download {
	pc, err := path.ListenPacketStrategy(ctx, strategy, t.addr)
	if err != nil {
		return download{outcome: openOutcome(err)}
	}
	// Chrome's Initials have an empty source connection ID, which quic-go leaves
	// to the owner of the Transport to match.
	tr := &quic.Transport{Conn: pc, ConnectionIDGenerator: quic.ZeroLengthConnectionIDGenerator{}}
	defer pc.Close()
	defer tr.Close()
	// quic-go's own ClientHello scrambling is an evasion no browser uses, so a
	// success with it wouldn't be the strategy's. Chrome's handshake is what
	// users send.
	conn, err := tr.Dial(ctx, net.UDPAddrFromAddrPort(t.addr), pr.tlsConfig(t.url.Hostname(), http3.NextProtoH3), &quic.Config{
		ChromeParrot: true,
		// The default gives up after 5 seconds of silence, whatever t.timeout allows.
		HandshakeIdleTimeout: t.timeout,
	})
	if err != nil {
		return download{outcome: quicHandshakeOutcome(ctx, err)}
	}
	defer conn.CloseWithError(0, "")
	first := &firstByte{now: pr.now}
	req, err := newRequest(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: first.mark}), t.url)
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeStalled}
	}
	// Without compression the body's bytes are the bytes transferred, and its
	// Content-Length stays set, as on the TCP path.
	resp, err := (&http3.Transport{DisableCompression: true}).NewClientConn(conn).RoundTrip(req)
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeStalled, firstByte: first.time()}
	}
	defer resp.Body.Close()
	dl := read(resp, t.want)
	dl.firstByte = first.time()
	return dl
}

func quicHandshakeOutcome(ctx context.Context, err error) string {
	var (
		handshake *quic.HandshakeTimeoutError
		idle      *quic.IdleTimeoutError
		stateless *quic.StatelessResetError
		transport *quic.TransportError
	)
	switch {
	case ctx.Err() != nil, errors.As(err, &handshake), errors.As(err, &idle):
		return C.ProxylessProbeOutcomeHandshakeTimeout
	case errors.As(err, &stateless), errors.As(err, &transport) && transport.Remote:
		return C.ProxylessProbeOutcomeHandshakeReset
	}
	return C.ProxylessProbeOutcomeHandshakeFailed
}
