package main

import (
	"bytes"
	"crypto/rand"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func registerLoadgenTestCleanup(t testing.TB, description string, cleanup func() error) {
	t.Helper()
	t.Cleanup(func() {
		if err := cleanup(); err != nil {
			t.Errorf("%s: %v", description, err)
		}
	})
}

// echoServer accepts connections and echoes every byte back until the peer
// closes its writing side.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	registerLoadgenTestCleanup(t, "close echo listener", ln.Close)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() {
					if err := c.Close(); err != nil {
						t.Errorf("close echo connection: %v", err)
					}
				}()
				_, _ = io.Copy(c, c)
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func startProxy(t *testing.T, target string, delay time.Duration) *DelayProxy {
	t.Helper()
	p, err := NewDelayProxy("127.0.0.1:0", target, delay)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.Serve() }()
	t.Cleanup(func() {
		_ = p.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve returned %v after Close", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return after Close")
		}
	})
	return p
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// roundTrip writes msg and reads the echo back, returning the elapsed time.
func roundTrip(t *testing.T, c net.Conn, msg []byte) time.Duration {
	t.Helper()
	buf := make([]byte, len(msg))
	t0 := time.Now()
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	d := time.Since(t0)
	if !bytes.Equal(buf, msg) {
		t.Fatalf("echo mismatch: %q != %q", buf, msg)
	}
	return d
}

func TestDelayProxyAddsTheDelayInEachDirection(t *testing.T) {
	const delay = 20 * time.Millisecond
	p := startProxy(t, echoServer(t), delay)
	c := dial(t, p.Addr())

	roundTrip(t, c, []byte("warm"))
	var min = time.Hour
	for i := 0; i < 5; i++ {
		if d := roundTrip(t, c, []byte("ping")); d < min {
			min = d
		}
	}
	// A request crosses the proxy twice: once to the server and once back.
	if min < 2*delay {
		t.Fatalf("round trip %s is shorter than twice the one-way delay %s", min, delay)
	}
	if min > 2*delay+250*time.Millisecond {
		t.Fatalf("round trip %s is far above twice the one-way delay %s", min, delay)
	}
}

func TestDelayProxyZeroDelayIsTransparent(t *testing.T) {
	p := startProxy(t, echoServer(t), 0)
	c := dial(t, p.Addr())
	if d := roundTrip(t, c, []byte("hello")); d > time.Second {
		t.Fatalf("round trip %s through a zero-delay proxy", d)
	}
}

func TestDelayProxyKeepsLargePayloadsIntact(t *testing.T) {
	p := startProxy(t, echoServer(t), 2*time.Millisecond)
	c := dial(t, p.Addr())

	payload := make([]byte, 2<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Write(payload)
		errCh <- err
	}()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("2 MiB payload was corrupted by the proxy")
	}
}

// The delay applies to when data is released, not to how much data is in
// flight: a pipelined burst must not pay the delay per message.
func TestDelayProxyDoesNotSerialiseMessages(t *testing.T) {
	const delay = 25 * time.Millisecond
	p := startProxy(t, echoServer(t), delay)
	c := dial(t, p.Addr())
	roundTrip(t, c, []byte("warm"))

	const n = 40
	t0 := time.Now()
	go func() {
		for i := 0; i < n; i++ {
			_, _ = c.Write([]byte{byte(i)})
			time.Sleep(time.Millisecond)
		}
	}()
	got := make([]byte, n)
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(t0)
	for i := range got {
		if got[i] != byte(i) {
			t.Fatalf("byte %d = %d: order was not preserved", i, got[i])
		}
	}
	// Serialised, 40 messages would take 40 round trips (2 s); allow scheduling jitter.
	if elapsed > 20*delay {
		t.Fatalf("%d pipelined messages took %s: delays added up", n, elapsed)
	}
}

func TestDelayProxyPropagatesHalfClose(t *testing.T) {
	p := startProxy(t, echoServer(t), time.Millisecond)
	c := dial(t, p.Addr()).(*net.TCPConn)

	msg := []byte("last words")
	if _, err := c.Write(msg); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	// The echo server only finishes after it saw the end of our stream; the
	// proxy must have delivered the queued data and then the half-close, and
	// then relay the server's own close back.
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("got %q, want %q", got, msg)
	}
}

func TestDelayProxyHandlesConcurrentConnections(t *testing.T) {
	p := startProxy(t, echoServer(t), 2*time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := net.Dial("tcp", p.Addr())
			if err != nil {
				t.Error(err)
				return
			}
			defer func() {
				if err := c.Close(); err != nil {
					t.Errorf("close proxy connection: %v", err)
				}
			}()
			msg := bytes.Repeat([]byte{byte('a' + i)}, 1000)
			buf := make([]byte, len(msg))
			for j := 0; j < 5; j++ {
				if _, err := c.Write(msg); err != nil {
					t.Error(err)
					return
				}
				if _, err := io.ReadFull(c, buf); err != nil || !bytes.Equal(buf, msg) {
					t.Errorf("connection %d: echo mismatch (%v)", i, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestDelayProxyCloseEndsServeAndOpenConnections(t *testing.T) {
	p, err := NewDelayProxy("127.0.0.1:0", echoServer(t), time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- p.Serve() }()

	c := dial(t, p.Addr())
	roundTrip(t, c, []byte("open"))

	closed := make(chan error, 1)
	go func() { closed <- p.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return: forwarding goroutines leaked")
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve after Close = %v, want nil", err)
	}

	// The open connection was torn down.
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection still open after Close")
	}
	// And nothing listens any more.
	if conn, err := net.DialTimeout("tcp", p.Addr(), 500*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("proxy still accepts connections after Close")
	}
}

func TestDelayProxyUnreachableTargetClosesClient(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	_ = ln.Close() // nothing listens there any more

	p := startProxy(t, dead, time.Millisecond)
	c := dial(t, p.Addr())
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("read succeeded although the target is unreachable")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("client was left hanging instead of being closed")
	}
}

func TestNewDelayProxyRejectsBadArguments(t *testing.T) {
	if _, err := NewDelayProxy("127.0.0.1:0", "127.0.0.1:1", -time.Millisecond); err == nil {
		t.Fatal("negative delay accepted")
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	registerLoadgenTestCleanup(t, "close busy listener", busy.Close)
	if _, err := NewDelayProxy(busy.Addr().String(), "127.0.0.1:1", 0); err == nil {
		t.Fatal("listening on a busy port succeeded")
	}
}

func TestDelayProxyPortZeroPicksDistinctPorts(t *testing.T) {
	a := startProxy(t, "127.0.0.1:1", 0)
	b := startProxy(t, "127.0.0.1:1", 0)
	if a.Addr() == b.Addr() {
		t.Fatalf("two proxies share the address %s", a.Addr())
	}
	if _, port, err := net.SplitHostPort(a.Addr()); err != nil || port == "0" {
		t.Fatalf("Addr() = %q does not report the actual port", a.Addr())
	}
}
