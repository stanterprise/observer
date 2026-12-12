package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// DelayProxy forwards TCP connections to a target and delays every chunk of
// data by a fixed one-way latency in each direction. It neither limits the
// bandwidth nor serialises requests, so it behaves like a longer network path
// (the in-cluster round trip to a database) and not like a slow link.
type DelayProxy struct {
	ln     net.Listener
	target string
	delay  time.Duration

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

// NewDelayProxy listens on listen (use port 0 for a free port) and forwards to
// target.
func NewDelayProxy(listen, target string, delay time.Duration) (*DelayProxy, error) {
	if delay < 0 {
		return nil, errors.New("delay must not be negative")
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	return &DelayProxy{ln: ln, target: target, delay: delay, conns: map[net.Conn]struct{}{}}, nil
}

// Addr is the address the proxy listens on (host:port).
func (p *DelayProxy) Addr() string { return p.ln.Addr().String() }

// Serve accepts connections until Close is called; it then returns nil.
func (p *DelayProxy) Serve() error {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			p.mu.Lock()
			closed := p.closed
			p.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.handle(c)
		}()
	}
}

// Close stops accepting, closes every open connection and waits for the
// forwarding goroutines to finish.
func (p *DelayProxy) Close() error {
	p.mu.Lock()
	p.closed = true
	conns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	err := p.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	p.wg.Wait()
	return err
}

func (p *DelayProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *DelayProxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *DelayProxy) handle(client net.Conn) {
	upstream, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		_ = client.Close()
		return
	}
	if !p.track(client) {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	defer p.untrack(client)
	if !p.track(upstream) {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	defer p.untrack(upstream)
	for _, c := range []net.Conn{client, upstream} {
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.pipe(upstream, client) }()
	go func() { defer wg.Done(); p.pipe(client, upstream) }()
	wg.Wait()
	_ = client.Close()
	_ = upstream.Close()
}

type delayedChunk struct {
	at   time.Time
	data []byte
}

// pipe copies src to dst, releasing every chunk p.delay after it was read. When
// src ends, the chunks still queued are delivered first and the end of the
// stream is then propagated to dst; a read error tears both connections down.
func (p *DelayProxy) pipe(dst, src net.Conn) {
	queue := make(chan delayedChunk, 8192)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for c := range queue {
			if d := time.Until(c.at); d > 0 {
				time.Sleep(d)
			}
			if _, err := dst.Write(c.data); err != nil {
				for range queue { // keep the reader from blocking
				}
				return
			}
		}
	}()

	buf := make([]byte, 256<<10)
	var readErr error
	for {
		n, err := src.Read(buf)
		if n > 0 {
			b := make([]byte, n)
			copy(b, buf[:n])
			queue <- delayedChunk{at: time.Now().Add(p.delay), data: b}
		}
		if err != nil {
			readErr = err
			break
		}
	}
	close(queue)
	<-done
	if tc, ok := dst.(*net.TCPConn); ok && errors.Is(readErr, io.EOF) {
		_ = tc.CloseWrite() // half close: the other direction may still be draining
		return
	}
	_ = dst.Close()
	_ = src.Close()
}

// runDelayProxy implements the `delayproxy` subcommand.
func runDelayProxy(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("delayproxy", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:0", "address to listen on (port 0 picks a free port)")
	target := fs.String("target", "", "host:port to forward to")
	delay := fs.Duration("delay", time.Millisecond, "one-way delay added in each direction (round trip adds twice this)")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), `usage: loadgen delayproxy --target host:port [--listen 127.0.0.1:0] [--delay 1ms]

TCP proxy that delays every chunk by a fixed one-way latency in each direction
without limiting bandwidth. The first line on stdout is the actual listen
address (host:port); the proxy then runs until SIGINT/SIGTERM.

flags:
`)
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print delayproxy usage: %w", usageErr)
	}
	if *target == "" {
		return usagef("--target is required")
	}
	p, err := NewDelayProxy(*listen, *target, *delay)
	if err != nil {
		return fmt.Errorf("listen %s: %w", *listen, err)
	}
	w := bufio.NewWriter(os.Stdout)
	if _, err := fmt.Fprintln(w, p.Addr()); err != nil {
		return errors.Join(fmt.Errorf("write delayproxy address: %w", err), p.Close())
	}
	if err := w.Flush(); err != nil {
		return errors.Join(err, p.Close())
	}
	fmt.Fprintf(os.Stderr, "delayproxy: %s -> %s, one-way delay %s\n", p.Addr(), *target, *delay)

	errCh := make(chan error, 1)
	go func() { errCh <- p.Serve() }()
	select {
	case <-ctx.Done():
		return p.Close()
	case err := <-errCh:
		return errors.Join(err, p.Close())
	}
}
