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
	"github.com/sagernet/quic-go/qlogwriter"
)

func (pr *prober) fetchQUIC(ctx context.Context, path Path, t target, strategy string) download {
	var (
		pc        net.PacketConn
		step      *stepConn
		confirmed = &confirmation{done: make(chan struct{})}
		err       error
		config    = &quic.Config{
			// quic-go's own ClientHello scrambling is an evasion no browser uses, so a
			// success with it wouldn't be the strategy's. Chrome's handshake is what
			// users send.
			ChromeParrot: true,
			// The default gives up after 5 seconds of silence, whatever t.timeout allows.
			HandshakeIdleTimeout: t.timeout,
		}
	)
	if strategy == C.ProxylessProbeStrategyQUICStep {
		if step, err = listenStep(ctx, path, t); err == nil {
			pc = step
			// quic-go waits for a write in progress before it returns, and a
			// proxy's can outlast ctx.
			defer context.AfterFunc(ctx, func() { _ = step.Close() })()
		}
		config.Tracer = func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace { return confirmed }
		// The proxy may carry smaller packets than the direct path, and no censor
		// sees the handshake, so it needn't look like Chrome's.
		config.ChromeParrot = false
		config.InitialPacketSize = 1200
		config.DisablePathMTUDiscovery = true
	} else {
		pc, err = path.ListenPacketStrategy(ctx, strategy, t.addr)
	}
	if err != nil {
		return download{outcome: openOutcome(err)}
	}
	// Chrome's Initials have an empty source connection ID, which quic-go leaves
	// to the owner of the Transport to match.
	tr := &quic.Transport{Conn: pc, ConnectionIDGenerator: quic.ZeroLengthConnectionIDGenerator{}}
	defer pc.Close()
	defer tr.Close()
	conn, err := tr.Dial(ctx, net.UDPAddrFromAddrPort(t.addr), pr.tlsConfig(t.url.Hostname(), http3.NextProtoH3), config)
	if err != nil {
		return download{outcome: quicHandshakeOutcome(ctx, err)}
	}
	defer conn.CloseWithError(0, "")
	if step != nil {
		select {
		case <-confirmed.done:
		case <-conn.Context().Done():
			return download{outcome: quicHandshakeOutcome(ctx, context.Cause(conn.Context()))}
		case <-ctx.Done():
			return download{outcome: C.ProxylessProbeOutcomeHandshakeTimeout}
		}
		step.move()
	}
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
