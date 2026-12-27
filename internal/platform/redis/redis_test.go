package redis

import (
	"context"
	"net"
	"testing"
	"time"
)

// stallListener accepts connections but never replies: the shape of a
// wedged store that is worse than a closed port, because the dial
// succeeds and the request then waits on a silent socket.
func stallListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		var held []net.Conn
		for {
			conn, err := ln.Accept()
			if err != nil {
				for _, c := range held {
					_ = c.Close()
				}
				return
			}
			held = append(held, conn)
		}
	}()
	return ln.Addr().String()
}

// TestClientHonoursContextDeadlinesOnStalledSockets pins the wiring the
// rate limiter depends on: a command under a 200 ms context deadline
// must return in about that time when the store accepts connections but
// never replies, instead of waiting out the default read timeout.
func TestClientHonoursContextDeadlinesOnStalledSockets(t *testing.T) {
	client := NewClient(stallListener(t), "", 0)
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := client.Ping(ctx).Err()
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("a stalled store answered the ping")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("ping under a 200 ms context took %v: the deadline never reached the socket", elapsed)
	}
}
