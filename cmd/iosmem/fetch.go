package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

// errDropped means a connection carried its payload and then closed before
// its hold ended.
var errDropped = errors.New("closed during hold")

// fetch asks the sink at addr for n bytes over a new connection, reads them,
// and keeps the connection open for hold. Its error wraps errDropped if the
// connection closes during the hold.
func fetch(ctx context.Context, addr string, n int, hold time.Duration) error {
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := fmt.Fprintf(conn, "%d\n", n); err != nil {
		return err
	}
	if _, err := io.CopyN(io.Discard, conn, int64(n)); err != nil {
		return err
	}
	if hold <= 0 {
		return nil
	}
	// The sink sends nothing after the payload, so reading until the deadline
	// sees the connection close if anything closes it.
	conn.SetDeadline(time.Now().Add(hold))
	_, err = io.Copy(io.Discard, conn)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("%w: %v", errDropped, err)
}
