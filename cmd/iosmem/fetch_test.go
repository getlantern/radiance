package main

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listen serves each connection with handle until the test ends.
func listen(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(c)
		}
	}()
	return ln.Addr().String()
}

func TestFetchHeldConnectionSucceeds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go serveSink(ln)

	err = fetch(context.Background(), ln.Addr().String(), 64<<10, 200*time.Millisecond)
	assert.NoError(t, err)
}

func TestFetchCloseDuringHoldIsDropped(t *testing.T) {
	addr := listen(t, func(c net.Conn) {
		defer c.Close()
		n, err := readCount(c)
		if err != nil {
			return
		}
		c.Write(make([]byte, n))
	})

	err := fetch(context.Background(), addr, 1024, 2*time.Second)
	assert.ErrorIs(t, err, errDropped)
}

func TestFetchCloseBeforePayloadIsNotDropped(t *testing.T) {
	addr := listen(t, func(c net.Conn) {
		readCount(c)
		c.Close()
	})

	err := fetch(context.Background(), addr, 1024, 2*time.Second)
	require.Error(t, err)
	assert.False(t, errors.Is(err, errDropped), "a connection that never carried its payload failed, it wasn't dropped: %v", err)
}

func TestFetchStopsWhenContextEnds(t *testing.T) {
	addr := listen(t, func(c net.Conn) {
		defer c.Close()
		readCount(c)
		io.Copy(io.Discard, c)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := fetch(ctx, addr, 1024, 0)
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "a stalled transfer must end with its context")
}
