package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/x/mongo/driver/connstring"
)

const rttSchema = "observer.loadgen.rtt/v1"

// RTTStats summarises the round trip of a trivial request.
type RTTStats struct {
	N     int     `json:"n"`
	AvgMS float64 `json:"avg_ms"`
	P50MS float64 `json:"p50_ms"`
	P99MS float64 `json:"p99_ms"`
	MaxMS float64 `json:"max_ms"`
	// DelayMS is the one-way proxy delay calibrated for this service
	// (--calibrate only).
	DelayMS float64 `json:"calibrated_delay_ms,omitempty"`
}

// RTTResult is written by `rtt --out`.
type RTTResult struct {
	Schema   string    `json:"schema"`
	TargetMS float64   `json:"target_ms,omitempty"`
	PG       *RTTStats `json:"pg,omitempty"`
	Mongo    *RTTStats `json:"mongo,omitempty"`
}

func rttStats(d []time.Duration) *RTTStats {
	p := summarize(d)
	return &RTTStats{N: p.Count, AvgMS: p.Mean, P50MS: p.P50, P99MS: p.P99, MaxMS: p.Max}
}

// pinger performs one round trip to a service and releases its connection.
type pinger struct {
	ping  func(ctx context.Context) error
	close func()
}

// newPGPinger connects to PostgreSQL (hostPort, when set, replaces the address
// in the DSN) and pings with a simple-protocol `SELECT 1`: exactly one round
// trip per call.
func newPGPinger(ctx context.Context, dsn, hostPort string) (*pinger, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres dsn: %w", err)
	}
	if hostPort != "" {
		host, port, err := splitHostPort(hostPort)
		if err != nil {
			return nil, err
		}
		cfg.Host, cfg.Port, cfg.Fallbacks = host, port, nil
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	return &pinger{
		ping: func(ctx context.Context) error {
			_, err := conn.Exec(ctx, "SELECT 1")
			return err
		},
		close: func() { _ = conn.Close(context.Background()) },
	}, nil
}

// newMongoPinger connects to MongoDB (hostPort, when set, replaces the host in
// the URI) and pings with the `ping` command on admin.
func newMongoPinger(ctx context.Context, uri, hostPort string) (*pinger, error) {
	opts := options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second)
	if hostPort != "" {
		opts.SetHosts([]string{hostPort}).SetDirect(true)
	}
	cl, err := mongo.Connect(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("connect mongodb: %w", err)
	}
	admin := cl.Database("admin")
	return &pinger{
		ping: func(ctx context.Context) error {
			return admin.RunCommand(ctx, bson.D{{Key: "ping", Value: 1}}).Err()
		},
		close: func() {
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = cl.Disconnect(cctx)
		},
	}, nil
}

func splitHostPort(hp string) (string, uint16, error) {
	host, port, err := net.SplitHostPort(hp)
	if err != nil {
		return "", 0, fmt.Errorf("address %q: %w", hp, err)
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", 0, fmt.Errorf("address %q: bad port: %w", hp, err)
	}
	return host, uint16(n), nil
}

// measureRTT times n sequential pings after a short warm-up.
func measureRTT(ctx context.Context, p *pinger, n int) ([]time.Duration, error) {
	for i := 0; i < 5; i++ {
		if err := p.ping(ctx); err != nil {
			return nil, err
		}
	}
	out := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		t0 := time.Now()
		if err := p.ping(ctx); err != nil {
			return nil, err
		}
		out = append(out, time.Since(t0))
	}
	return out, nil
}

func mean(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	var sum time.Duration
	for _, x := range d {
		sum += x
	}
	return sum / time.Duration(len(d))
}

// calibrateDelay searches the one-way proxy delay whose measured round trip is
// within tol of target. measure reports the mean round trip observed with a
// given one-way delay. It returns the closest delay found and its round trip.
func calibrateDelay(ctx context.Context, target, tol time.Duration, maxIter int,
	measure func(ctx context.Context, delay time.Duration) (time.Duration, error),
	logf func(format string, args ...any)) (time.Duration, time.Duration, error) {
	abs := func(d time.Duration) time.Duration {
		if d < 0 {
			return -d
		}
		return d
	}
	delay := target / 2
	bestDelay, bestRTT := delay, time.Duration(0)
	for i := 0; i < maxIter; i++ {
		rtt, err := measure(ctx, delay)
		if err != nil {
			return 0, 0, err
		}
		if logf != nil {
			logf("calibrate: one-way delay %s -> rtt %s (target %s)", delay, rtt.Round(10*time.Microsecond), target)
		}
		if i == 0 || abs(target-rtt) < abs(target-bestRTT) {
			bestDelay, bestRTT = delay, rtt
		}
		if abs(target-rtt) <= tol {
			break
		}
		// The round trip crosses the proxy twice, so half of the error is
		// corrected per direction.
		delay += (target - rtt) / 2
		if delay < 0 {
			delay = 0
		}
	}
	return bestDelay, bestRTT, nil
}

// withProxy runs fn against an in-process delay proxy in front of target.
func withProxy(target string, delay time.Duration, fn func(addr string) error) error {
	p, err := NewDelayProxy("127.0.0.1:0", target, delay)
	if err != nil {
		return err
	}
	go func() { _ = p.Serve() }()
	defer func() { _ = p.Close() }()
	return fn(p.Addr())
}

type rttService struct {
	name string
	// target is the service address (host:port) as configured.
	target string
	open   func(ctx context.Context, hostPort string) (*pinger, error)
}

func runRTT(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("rtt", flag.ContinueOnError)
	pgDSN := fs.String("pg-dsn", envOr("", "POSTGRES_DSN", "DATABASE_URL"), "PostgreSQL DSN (env POSTGRES_DSN)")
	mongoURI := fs.String("mongo-uri", envOr("", "MONGODB_URI", "MONGO_URI"), "MongoDB URI (env MONGODB_URI)")
	n := fs.Int("n", 200, "round trips measured per service")
	out := fs.String("out", "", "write the result JSON to this file")
	calibrate := fs.Duration("calibrate", 0, "instead of measuring, find the one-way proxy delay per service whose measured round trip is this long")
	tol := fs.Duration("tolerance", 100*time.Microsecond, "calibration tolerance")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), `usage: loadgen rtt [--pg-dsn DSN] [--mongo-uri URI] [--n 200] [--out FILE]
       loadgen rtt --calibrate 3ms ...

Measures the effective round-trip time (trivial SELECT 1 / ping) to PostgreSQL
and MongoDB at the given addresses; point it at the delay proxies to report the
effective RTT a processor sees. With --calibrate it prints, per service, the
one-way delay a delay proxy needs to add so that the measured RTT matches the
target, as "pg=<duration>" and "mongo=<duration>" lines on stdout (each followed
by a "pg_delay_ms=<float>" / "mongo_delay_ms=<float>" line for scripts).

flags:
`)
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print rtt usage: %w", usageErr)
	}
	if *n < 1 {
		return usagef("--n must be >= 1")
	}
	var services []rttService
	if *pgDSN != "" {
		cfg, err := pgx.ParseConfig(*pgDSN)
		if err != nil {
			return usagef("--pg-dsn: %v", err)
		}
		services = append(services, rttService{
			name:   "pg",
			target: net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))),
			open: func(ctx context.Context, hp string) (*pinger, error) {
				return newPGPinger(ctx, *pgDSN, hp)
			},
		})
	}
	if *mongoURI != "" {
		cs, err := connstring.Parse(*mongoURI)
		if err != nil || len(cs.Hosts) == 0 {
			return usagef("--mongo-uri: cannot parse %q: %v", *mongoURI, err)
		}
		services = append(services, rttService{
			name:   "mongo",
			target: cs.Hosts[0],
			open: func(ctx context.Context, hp string) (*pinger, error) {
				return newMongoPinger(ctx, *mongoURI, hp)
			},
		})
	}
	if len(services) == 0 {
		return usagef("give --pg-dsn and/or --mongo-uri")
	}

	res := RTTResult{Schema: rttSchema}
	for _, svc := range services {
		var st *RTTStats
		var err error
		if *calibrate > 0 {
			res.TargetMS = millis(*calibrate)
			st, err = calibrateService(ctx, svc, *calibrate, *tol, *n)
		} else {
			st, err = measureService(ctx, svc, *n)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", svc.name, err)
		}
		switch svc.name {
		case "pg":
			res.PG = st
		case "mongo":
			res.Mongo = st
		}
		if *calibrate > 0 {
			fmt.Printf("%s=%s\n", svc.name, formatDelay(time.Duration(st.DelayMS*float64(time.Millisecond))))
			fmt.Printf("%s_delay_ms=%.3f\n", svc.name, st.DelayMS)
		} else {
			fmt.Printf("RTT    %-6s avg=%.2fms p50=%.2fms p99=%.2fms max=%.2fms (n=%d)\n",
				svc.name, st.AvgMS, st.P50MS, st.P99MS, st.MaxMS, st.N)
		}
	}
	if *out != "" {
		if err := writeJSONFile(*out, res); err != nil {
			return fmt.Errorf("write %s: %w", *out, err)
		}
	}
	return nil
}

// formatDelay renders a duration that time.ParseDuration reads back exactly
// (microsecond resolution).
func formatDelay(d time.Duration) string {
	d = d.Round(time.Microsecond)
	return strings.TrimSpace(d.String())
}

func measureService(ctx context.Context, svc rttService, n int) (*RTTStats, error) {
	p, err := svc.open(ctx, "")
	if err != nil {
		return nil, err
	}
	defer p.close()
	d, err := measureRTT(ctx, p, n)
	if err != nil {
		return nil, err
	}
	return rttStats(d), nil
}

func calibrateService(ctx context.Context, svc rttService, target, tol time.Duration, n int) (*RTTStats, error) {
	if n > 100 {
		n = 100
	}
	measure := func(ctx context.Context, delay time.Duration) (time.Duration, error) {
		var avg time.Duration
		err := withProxy(svc.target, delay, func(addr string) error {
			p, err := svc.open(ctx, addr)
			if err != nil {
				return err
			}
			defer p.close()
			d, err := measureRTT(ctx, p, n)
			if err != nil {
				return err
			}
			avg = mean(d)
			return nil
		})
		return avg, err
	}
	logf := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, svc.name+": "+format+"\n", args...)
	}
	delay, rtt, err := calibrateDelay(ctx, target, tol, 8, measure, logf)
	if err != nil {
		return nil, err
	}
	if diff := rtt - target; diff > 500*time.Microsecond || diff < -500*time.Microsecond {
		return nil, errors.New("calibration did not converge: measured " + rtt.String() + " for target " + target.String())
	}
	return &RTTStats{N: n, AvgMS: millis(rtt), DelayMS: millis(delay)}, nil
}
