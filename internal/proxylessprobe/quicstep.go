//go:build !ios

package proxylessprobe

import (
	"context"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	C "github.com/getlantern/common"
	"github.com/sagernet/quic-go/qlog"
	"github.com/sagernet/quic-go/qlogwriter"
	"github.com/sagernet/sing/common/pipe"
)

// longHeader is the first byte's bit that marks a QUIC packet with a long
// header, as every handshake packet has.
const longHeader = 0x80

// stepConn is the socket of one QUIC connection that starts on a proxied
// socket and, once moved, goes on over a direct one. Moving the socket rather
// than asking the QUIC library to migrate also works with sites that disable
// migration.
//
// Packets with a long header never go out on the direct socket. One resent
// after the move is dropped: a censor that saw it could block the connection
// for it.
type stepConn struct {
	proxied, direct net.PacketConn
	moved           atomic.Bool
	packets         chan stepPacket
	// toProxy feeds the goroutine that writes to proxied. A proxy shares its
	// connection with the user's traffic, so a write to it can wait on theirs,
	// even past its own socket's close, and quic-go waits for its writes.
	toProxy     chan stepWrite
	proxiedOnce sync.Once
	deadline    pipe.Deadline
	closeOnce   sync.Once
	closed      chan struct{}
}

// quicStepSettle is how long a connection stays on the proxy once its handshake
// is confirmed. Instagram's servers stall some connections that move sooner:
// 17 of 144 after 0 or 100 ms, and none of 72 after 500 ms.
const quicStepSettle = 500 * time.Millisecond

// confirmation is the quic.Config.Tracer output that reports when the QUIC
// handshake is confirmed: the site has the client's last handshake packet, and
// neither side needs another. Until then a connection mustn't move. quic-go has
// no other way to learn it, but it drops its handshake keys at that point.
type confirmation struct {
	once sync.Once
	done chan struct{}
}

func (c *confirmation) AddProducer() qlogwriter.Recorder { return c }

func (c *confirmation) SupportsSchemas(string) bool { return false }

func (c *confirmation) RecordEvent(event qlogwriter.Event) {
	if e, ok := event.(qlog.KeyDiscarded); ok && e.KeyType == qlog.KeyTypeClientHandshake {
		c.once.Do(func() { close(c.done) })
	}
}

func (c *confirmation) Close() error { return nil }

func afterSettle() <-chan time.Time { return time.After(quicStepSettle) }

// awaitMove waits until a connection can leave the proxy, once the channel
// settle returns when its handshake is confirmed is ready. It returns the
// attempt's outcome if ctx, or the connection's own conn, has ended by then,
// or "".
func awaitMove(ctx, conn context.Context, confirmed <-chan struct{}, settle func() <-chan time.Time) string {
	var settled <-chan time.Time
	for {
		select {
		case <-confirmed:
			confirmed, settled = nil, settle()
		case <-settled:
			if ctx.Err() == nil && conn.Err() == nil {
				return ""
			}
			settled = nil
		case <-conn.Done():
			return quicHandshakeOutcome(ctx, context.Cause(conn))
		case <-ctx.Done():
			return C.ProxylessProbeOutcomeHandshakeTimeout
		}
	}
}

type stepPacket struct {
	data []byte
	from net.Addr
}

type stepWrite struct {
	data []byte
	to   net.Addr
}

// newStepConn takes ownership of both sockets. from is the address its reads
// report, whichever socket a packet came in on.
func newStepConn(proxied, direct net.PacketConn, from net.Addr) *stepConn {
	c := &stepConn{
		proxied:  proxied,
		direct:   direct,
		packets:  make(chan stepPacket, 64),
		toProxy:  make(chan stepWrite, 64),
		deadline: pipe.MakeDeadline(),
		closed:   make(chan struct{}),
	}
	go c.receive(proxied, from)
	go c.receive(direct, from)
	go c.writeProxied()
	return c
}

func (c *stepConn) writeProxied() {
	for {
		select {
		case w := <-c.toProxy:
			// A failed write is a lost packet, which QUIC recovers from. If they
			// all fail, the handshake times out.
			_, _ = c.proxied.WriteTo(w.data, w.to)
		case <-c.closed:
			return
		}
	}
}

// closeProxied doesn't wait for the close, which a proxy can hold up as it
// can a write.
func (c *stepConn) closeProxied() {
	c.proxiedOnce.Do(func() { go c.proxied.Close() })
}

func (c *stepConn) receive(conn net.PacketConn, from net.Addr) {
	buf := make([]byte, 64<<10)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		select {
		case c.packets <- stepPacket{data: append([]byte(nil), buf[:n]...), from: from}:
		case <-c.closed:
			return
		}
	}
}

// move sends the packets that follow directly, and closes the proxied socket.
// The tunnel would take the silence of one left open as the proxy failing.
func (c *stepConn) move() {
	c.moved.Store(true)
	c.closeProxied()
}

func (c *stepConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case <-c.closed:
		return 0, nil, net.ErrClosed
	case <-c.deadline.Wait():
		return 0, nil, os.ErrDeadlineExceeded
	default:
	}
	select {
	case packet := <-c.packets:
		return copy(p, packet.data), packet.from, nil
	case <-c.closed:
		return 0, nil, net.ErrClosed
	case <-c.deadline.Wait():
		return 0, nil, os.ErrDeadlineExceeded
	}
}

func (c *stepConn) WriteTo(p []byte, to net.Addr) (int, error) {
	switch {
	case !c.moved.Load():
		select {
		case c.toProxy <- stepWrite{data: append([]byte(nil), p...), to: to}:
		default: // Dropped, as a full socket buffer would.
		}
		return len(p), nil
	case len(p) == 0 || p[0]&longHeader != 0:
		return len(p), nil
	}
	return c.direct.WriteTo(p, to)
}

func (c *stepConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.closeProxied()
		_ = c.direct.Close()
	})
	return nil
}

func (c *stepConn) LocalAddr() net.Addr { return c.direct.LocalAddr() }

func (c *stepConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *stepConn) SetReadDeadline(t time.Time) error {
	c.deadline.Set(t)
	return nil
}

func (c *stepConn) SetWriteDeadline(time.Time) error { return nil }

// listenStep opens the two sockets of a quicstep fetch of t. Neither sends
// anything yet.
func listenStep(ctx context.Context, path Path, t target) (*stepConn, error) {
	proxied, err := path.ListenPacketProxied(ctx, t.addr)
	if err != nil {
		return nil, err
	}
	direct, err := path.ListenPacketStrategy(ctx, C.ProxylessProbeStrategyPlain, t.addr)
	if err != nil {
		go proxied.Close() // As in closeProxied.
		return nil, err
	}
	return newStepConn(proxied, direct, net.UDPAddrFromAddrPort(t.addr)), nil
}
