package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// tunDNS is the DNS server address sing-box gives the TUN: the address after
// the TUN's own in its /30.
const tunDNS = "10.10.1.2:53"

var fakeIPRange = netip.MustParsePrefix("198.18.0.0/15")

// scenario drives the target through a connected tunnel that has carried
// traffic, then a sub-second burst of connections to one domain.
type scenario struct {
	settle      time.Duration // after connecting, for probes and rule-set downloads
	warmWorkers int
	warmFor     time.Duration
	warmBytes   int
	idle        time.Duration
	burstConns  int
	burstSpread time.Duration // the burst's connections start evenly over this
	burstBytes  int
	burstHold   time.Duration // how long each burst connection stays open
	drain       time.Duration
}

// defaultScenario reproduces a burst that got the extension killed: 52
// connections to one domain within about 130 ms.
var defaultScenario = scenario{
	settle:      20 * time.Second,
	warmWorkers: 8,
	warmFor:     30 * time.Second,
	warmBytes:   1 << 20,
	idle:        15 * time.Second,
	burstConns:  52,
	burstSpread: 130 * time.Millisecond,
	burstBytes:  64 << 10,
	burstHold:   5 * time.Second,
	drain:       10 * time.Second,
}

func (s scenario) run(c *ctl) (loadStats, error) {
	var st loadStats
	var firstErr sync.Once
	fail := func(err error) {
		firstErr.Do(func() { st.FirstError = err.Error() })
	}
	ctx := context.Background()
	phase := func(name string) error {
		_, err := c.do("phase "+name, 10*time.Second)
		return err
	}

	if err := phase("connect"); err != nil {
		return st, err
	}
	if _, err := c.do("connect", 2*time.Minute); err != nil {
		return st, err
	}
	if err := waitConnected(c); err != nil {
		return st, err
	}
	if err := phase("settle"); err != nil {
		return st, err
	}
	waitCtx(ctx, s.settle)

	ip, err := resolveSink(ctx)
	if err != nil {
		return st, err
	}
	if err := phase("warmup"); err != nil {
		return st, err
	}
	wctx, cancel := context.WithTimeout(ctx, s.warmFor)
	var wg sync.WaitGroup
	for range s.warmWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for wctx.Err() == nil {
				if err := fetch(wctx, ip, s.warmBytes, 0); err != nil {
					if wctx.Err() == nil {
						atomic.AddInt64(&st.WarmFailed, 1)
						fail(err)
						// Refused dials fail at once; retrying at once would
						// turn the warm-up into a dial flood.
						waitCtx(wctx, 100*time.Millisecond)
					}
					continue
				}
				atomic.AddInt64(&st.WarmOK, 1)
			}
		}()
	}
	wg.Wait()
	cancel()

	if err := phase("idle"); err != nil {
		return st, err
	}
	waitCtx(ctx, s.idle)

	if err := phase("burst"); err != nil {
		return st, err
	}
	step := s.burstSpread / time.Duration(max(s.burstConns-1, 1))
	for i := range s.burstConns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fetch(ctx, ip, s.burstBytes, s.burstHold); err != nil {
				atomic.AddInt64(&st.BurstFailed, 1)
				fail(err)
				return
			}
			atomic.AddInt64(&st.BurstOK, 1)
		}()
		if i < s.burstConns-1 {
			time.Sleep(step)
		}
	}
	wg.Wait()

	if err := phase("drain"); err != nil {
		return st, err
	}
	waitCtx(ctx, s.drain)
	if st.WarmOK == 0 {
		return st, fmt.Errorf("no warm-up fetch succeeded: %s", st.FirstError)
	}
	return st, nil
}

func waitConnected(c *ctl) error {
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		v, err := c.do("status", 10*time.Second)
		if err != nil {
			return err
		}
		if v["status"] == "connected" {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.New("tunnel did not connect within a minute")
}

// resolveSink looks the sink domain up through the tunnel's DNS, which
// answers with a fake IP that routes into the TUN.
func resolveSink(ctx context.Context) (string, error) {
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "udp", tunDNS)
		},
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addrs, err := r.LookupNetIP(ctx, "ip4", sinkDomain)
	if err != nil {
		return "", fmt.Errorf("resolving %s through the tunnel: %w", sinkDomain, err)
	}
	for _, a := range addrs {
		if fakeIPRange.Contains(a) {
			return a.String(), nil
		}
	}
	return "", fmt.Errorf("%s resolved to %v, not a fake IP", sinkDomain, addrs)
}

// fetch asks the sink for n bytes over a new connection through the tunnel,
// reads them, and keeps the connection open for hold.
func fetch(ctx context.Context, ip string, n int, hold time.Duration) error {
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, "443"))
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30*time.Second + hold))
	if _, err := fmt.Fprintf(conn, "%d\n", n); err != nil {
		return err
	}
	if _, err := io.CopyN(io.Discard, conn, int64(n)); err != nil {
		return err
	}
	waitCtx(ctx, hold)
	return nil
}
