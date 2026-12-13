package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/x/mongo/driver/connstring"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
)

// runFreePort implements `freeport`: it prints n distinct free loopback TCP
// ports, one per line. All listeners are held until every port is chosen so
// that the ports are distinct.
func runFreePort(_ context.Context, args []string) error {
	fs := flag.NewFlagSet("freeport", flag.ContinueOnError)
	n := fs.Int("n", 1, "number of ports")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), "usage: loadgen freeport [-n N]\n\nPrints N distinct free loopback TCP ports, one per line.\n\nflags:\n")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print freeport usage: %w", usageErr)
	}
	if *n < 1 || *n > 1000 {
		return usagef("-n must be within 1..1000")
	}
	lns := make([]net.Listener, 0, *n)
	defer func() {
		for _, l := range lns {
			_ = l.Close()
		}
	}()
	for i := 0; i < *n; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		lns = append(lns, l)
	}
	for _, l := range lns {
		fmt.Println(l.Addr().(*net.TCPAddr).Port)
	}
	return nil
}

// probe is one readiness check of `wait`.
type probe struct {
	name string
	run  func(ctx context.Context) error
}

// runWait implements `wait`: it blocks until every given service answers.
func runWait(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	pgDSN := fs.String("pg-dsn", "", "PostgreSQL DSN: SELECT 1")
	mongoURI := fs.String("mongo-uri", "", "MongoDB URI: ping")
	natsURL := fs.String("nats-url", "", "NATS URL: connect and read the JetStream account")
	grpcAddr := fs.String("grpc", "", "gRPC address: standard health check")
	httpURL := fs.String("http", "", "HTTP URL that must answer 2xx")
	durables := fs.Int("durables", 0, "with --nats-url: wait until at least this many durables of --stream start with --consumer (the processors have registered)")
	stream := fs.String("stream", envOr("tests_events", "NATS_STREAM"), "JetStream stream name for --durables (env NATS_STREAM)")
	consumer := fs.String("consumer", envOr("processor", "NATS_CONSUMER"), "durable name prefix for --durables (env NATS_CONSUMER)")
	timeout := fs.Duration("timeout", 60*time.Second, "give up after this long")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), "usage: loadgen wait [--pg-dsn DSN] [--mongo-uri URI] [--nats-url URL [--durables N]] [--grpc ADDR] [--http URL] [--timeout 60s]\n\nWaits until every given service is ready; exits 1 on timeout.\n\nflags:\n")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print wait usage: %w", usageErr)
	}
	if *durables < 0 {
		return usagef("--durables must be >= 0")
	}
	if *durables > 0 && *natsURL == "" {
		return usagef("--durables needs --nats-url")
	}
	var probes []probe
	if *pgDSN != "" {
		probes = append(probes, probe{"postgres", func(ctx context.Context) error { return probePG(ctx, *pgDSN) }})
	}
	if *mongoURI != "" {
		probes = append(probes, probe{"mongodb", func(ctx context.Context) error { return probeMongo(ctx, *mongoURI) }})
	}
	if *natsURL != "" {
		probes = append(probes, probe{"nats", func(ctx context.Context) error { return probeNATS(ctx, *natsURL) }})
	}
	if *durables > 0 {
		nf := &natsFlags{url: *natsURL, stream: *stream, consumer: *consumer}
		probes = append(probes, probe{"durables", func(ctx context.Context) error { return probeDurables(ctx, nf, *durables) }})
	}
	if *grpcAddr != "" {
		probes = append(probes, probe{"grpc", func(ctx context.Context) error { return probeGRPC(ctx, *grpcAddr) }})
	}
	if *httpURL != "" {
		probes = append(probes, probe{"http", func(ctx context.Context) error { return probeHTTP(ctx, *httpURL) }})
	}
	if len(probes) == 0 {
		return usagef("nothing to wait for")
	}
	deadline := time.Now().Add(*timeout)
	for _, p := range probes {
		for {
			pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := p.run(pctx)
			cancel()
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%s not ready after %s: %w", p.name, *timeout, err)
			}
			if !sleepCtx(ctx, 200*time.Millisecond) {
				return ctx.Err()
			}
		}
		fmt.Fprintf(os.Stderr, "wait: %s ready\n", p.name)
	}
	return nil
}

func probePG(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	_, err = conn.Exec(ctx, "SELECT 1")
	return err
}

func probeMongo(ctx context.Context, uri string) error {
	if _, err := connstring.Parse(uri); err != nil {
		return err
	}
	p, err := newMongoPinger(ctx, uri, "")
	if err != nil {
		return err
	}
	defer p.close()
	return p.ping(ctx)
}

func probeNATS(ctx context.Context, url string) error {
	nf := &natsFlags{url: url}
	nc, js, err := nf.connect()
	if err != nil {
		return err
	}
	defer nc.Close()
	_, err = js.AccountInfo(ctx)
	return err
}

// probeDurables succeeds once at least want durables of the stream have a name
// starting with the consumer prefix: processors register their durables when
// they start, so this tells that they are up without knowing their subjects.
func probeDurables(ctx context.Context, nf *natsFlags, want int) error {
	nc, js, err := nf.connect()
	if err != nil {
		return err
	}
	defer nc.Close()
	stream, err := js.Stream(ctx, nf.stream)
	if err != nil {
		return err
	}
	snap, err := snapshotStream(ctx, stream)
	if err != nil {
		return err
	}
	if got := len(snap.withPrefix(nf.consumer)); got < want {
		return fmt.Errorf("%d of %d durables named %s* exist", got, want, nf.consumer)
	}
	return nil
}

func probeGRPC(ctx context.Context, addr string) error {
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = cc.Close() }()
	resp, err := grpc_health_v1.NewHealthClient(cc).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		return err
	}
	if resp.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		return errors.New("status " + resp.GetStatus().String())
	}
	return nil
}

func probeHTTP(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return errors.New("HTTP " + strconv.Itoa(resp.StatusCode) + " " + strings.TrimSpace(resp.Status))
	}
	return nil
}
