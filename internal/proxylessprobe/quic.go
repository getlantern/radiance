//go:build !ios

package proxylessprobe

import (
	"context"
	"errors"
	"net"
	"net/http/httptrace"
	"net/netip"
	"net/url"

	C "github.com/getlantern/common"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	M "github.com/sagernet/sing/common/metadata"
)

func (pr *prober) fetchQUIC(ctx context.Context, path Path, u *url.URL, want int64) download {
	host := u.Hostname()
	addr, err := resolve(ctx, path, host)
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeDialFailed}
	}
	p := port(u)
	pc, err := path.ListenPacket(ctx, M.SocksaddrFrom(addr, p))
	if err != nil {
		return download{outcome: C.ProxylessProbeOutcomeDialFailed}
	}
	tr := &quic.Transport{Conn: pc}
	defer pc.Close()
	defer tr.Close()
	conn, err := tr.Dial(ctx, net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, p)), pr.tlsConfig(host, http3.NextProtoH3), &quic.Config{})
	if err != nil {
		return download{outcome: handshakeOutcome(ctx, err, quicTimedOut)}
	}
	defer conn.CloseWithError(0, "")
	first := &firstByte{now: pr.now}
	req, err := newRequest(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: first.mark}), u)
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
	dl := pr.read(resp, want)
	dl.firstByte = first.time()
	return dl
}

// quicTimedOut reports whether err means no answer came back over UDP at all.
func quicTimedOut(err error) bool {
	var handshake *quic.HandshakeTimeoutError
	var idle *quic.IdleTimeoutError
	return errors.As(err, &handshake) || errors.As(err, &idle)
}

func resolve(ctx context.Context, path Path, host string) (netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap(), nil
	}
	addrs, err := path.Lookup(ctx, host)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, a := range addrs {
		if a.Unmap().Is4() {
			return a.Unmap(), nil
		}
	}
	if len(addrs) == 0 {
		return netip.Addr{}, errors.New("no addresses")
	}
	return addrs[0], nil
}
