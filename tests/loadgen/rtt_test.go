package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// linearRTT models a service whose round trip is the base latency plus the
// proxy delay crossed twice.
func linearRTT(base time.Duration, calls *int) func(context.Context, time.Duration) (time.Duration, error) {
	return func(_ context.Context, delay time.Duration) (time.Duration, error) {
		if calls != nil {
			*calls++
		}
		return base + 2*delay, nil
	}
}

func TestCalibrateDelayConverges(t *testing.T) {
	tests := []struct {
		name   string
		base   time.Duration
		target time.Duration
	}{
		{"fast local service", 200*time.Microsecond + 3*time.Microsecond, 3 * time.Millisecond},
		{"slower service", 1200 * time.Microsecond, 3 * time.Millisecond},
		{"zero base", 0, 3 * time.Millisecond},
		{"larger target", 150 * time.Microsecond, 10 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int
			tol := 100 * time.Microsecond
			delay, rtt, err := calibrateDelay(context.Background(), tt.target, tol, 8, linearRTT(tt.base, &calls), nil)
			if err != nil {
				t.Fatal(err)
			}
			if d := rtt - tt.target; d > tol || d < -tol {
				t.Fatalf("rtt %s is not within %s of %s", rtt, tol, tt.target)
			}
			if want := tt.base + 2*delay; rtt != want {
				t.Fatalf("returned rtt %s does not belong to returned delay %s (model: %s)", rtt, delay, want)
			}
			if calls > 4 {
				t.Fatalf("%d measurements for a linear model: the correction is not converging", calls)
			}
		})
	}
}

func TestCalibrateDelayStopsAsSoonAsTheTargetIsHit(t *testing.T) {
	var calls int
	// target/2 is already exact when the service has no latency of its own.
	delay, rtt, err := calibrateDelay(context.Background(), 4*time.Millisecond, 50*time.Microsecond, 8, linearRTT(0, &calls), nil)
	if err != nil || calls != 1 || delay != 2*time.Millisecond || rtt != 4*time.Millisecond {
		t.Fatalf("delay=%s rtt=%s calls=%d err=%v", delay, rtt, calls, err)
	}
}

func TestCalibrateDelayNeverGoesNegative(t *testing.T) {
	// The service alone is slower than the target: the best that can be done
	// is to add nothing.
	var tried []time.Duration
	measure := func(_ context.Context, delay time.Duration) (time.Duration, error) {
		tried = append(tried, delay)
		return 10*time.Millisecond + 2*delay, nil
	}
	delay, rtt, err := calibrateDelay(context.Background(), 3*time.Millisecond, 100*time.Microsecond, 6, measure, nil)
	if err != nil {
		t.Fatal(err)
	}
	if delay != 0 || rtt != 10*time.Millisecond {
		t.Fatalf("delay=%s rtt=%s, want 0 and 10ms", delay, rtt)
	}
	for _, d := range tried {
		if d < 0 {
			t.Fatalf("tried a negative delay %s", d)
		}
	}
}

func TestCalibrateDelayReturnsTheBestAttemptWhenItCannotConverge(t *testing.T) {
	// A noisy service: the third measurement is the closest one.
	rtts := []time.Duration{5 * time.Millisecond, 4 * time.Millisecond, 3200 * time.Microsecond, 6 * time.Millisecond}
	var i int
	var delays []time.Duration
	measure := func(_ context.Context, d time.Duration) (time.Duration, error) {
		delays = append(delays, d)
		r := rtts[i]
		i++
		return r, nil
	}
	delay, rtt, err := calibrateDelay(context.Background(), 3*time.Millisecond, 100*time.Microsecond, 4, measure, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rtt != 3200*time.Microsecond || delay != delays[2] {
		t.Fatalf("best = delay %s / rtt %s, want delay %s / rtt 3.2ms", delay, rtt, delays[2])
	}
}

func TestCalibrateDelayPropagatesMeasurementErrors(t *testing.T) {
	boom := errors.New("connection refused")
	_, _, err := calibrateDelay(context.Background(), time.Millisecond, 0, 3, func(context.Context, time.Duration) (time.Duration, error) {
		return 0, boom
	}, nil)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestCalibrateDelayLogs(t *testing.T) {
	var lines []string
	logf := func(format string, args ...any) { lines = append(lines, format) }
	if _, _, err := calibrateDelay(context.Background(), 3*time.Millisecond, 100*time.Microsecond, 8, linearRTT(300*time.Microsecond, nil), logf); err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "calibrate") {
		t.Fatalf("log lines %v", lines)
	}
}

func TestMeasureRTT(t *testing.T) {
	var pings int
	p := &pinger{ping: func(context.Context) error { pings++; return nil }, close: func() {}}
	d, err := measureRTT(context.Background(), p, 12)
	if err != nil || len(d) != 12 {
		t.Fatalf("samples=%d err=%v", len(d), err)
	}
	if pings != 12+5 {
		t.Fatalf("%d pings, want 12 measured + 5 warm-up", pings)
	}

	boom := errors.New("down")
	failAt := func(n int) *pinger {
		var c int
		return &pinger{ping: func(context.Context) error {
			c++
			if c == n {
				return boom
			}
			return nil
		}}
	}
	if _, err := measureRTT(context.Background(), failAt(2), 10); !errors.Is(err, boom) {
		t.Fatalf("warm-up failure: %v", err)
	}
	if _, err := measureRTT(context.Background(), failAt(9), 10); !errors.Is(err, boom) {
		t.Fatalf("measurement failure: %v", err)
	}
}

func TestRTTStatsAndMean(t *testing.T) {
	d := []time.Duration{4 * time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond, 1 * time.Millisecond}
	if m := mean(d); m != 2500*time.Microsecond {
		t.Fatalf("mean = %s", m)
	}
	if mean(nil) != 0 {
		t.Fatal("mean of nothing must be 0")
	}
	st := rttStats(d)
	if st.N != 4 || st.AvgMS != 2.5 || st.P50MS != 2 || st.MaxMS != 4 {
		t.Fatalf("stats %+v", st)
	}
}

func TestSplitHostPort(t *testing.T) {
	host, port, err := splitHostPort("127.0.0.1:5432")
	if err != nil || host != "127.0.0.1" || port != 5432 {
		t.Fatalf("got %q %d %v", host, port, err)
	}
	for _, bad := range []string{"localhost", "host:", "host:abc", "host:70000", ":::"} {
		if _, _, err := splitHostPort(bad); err == nil {
			t.Errorf("splitHostPort(%q) accepted", bad)
		}
	}
}

func TestFormatDelayRoundTrips(t *testing.T) {
	for _, d := range []time.Duration{0, 1500 * time.Microsecond, 1234567 * time.Nanosecond, 40 * time.Millisecond, 3 * time.Second} {
		s := formatDelay(d)
		back, err := time.ParseDuration(s)
		if err != nil || back != d.Round(time.Microsecond) {
			t.Errorf("formatDelay(%s) = %q parses to %s (%v)", d, s, back, err)
		}
	}
}

func TestWithProxyClosesTheProxyAfterwards(t *testing.T) {
	var addr string
	err := withProxy(echoServer(t), time.Millisecond, func(a string) error {
		addr = a
		c, err := net.DialTimeout("tcp", a, 2*time.Second)
		if err != nil {
			return err
		}
		defer func() {
			if err := c.Close(); err != nil {
				t.Errorf("close RTT test connection: %v", err)
			}
		}()
		roundTrip(t, c, []byte("x"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("proxy still listening after withProxy returned")
	}
	// The error of fn is passed through.
	boom := errors.New("fn failed")
	if err := withProxy(echoServer(t), 0, func(string) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if err := withProxy("127.0.0.1:1", -1, func(string) error { return nil }); err == nil {
		t.Fatal("negative delay accepted")
	}
}

func TestPingersRejectBadConfiguration(t *testing.T) {
	ctx := context.Background()
	if _, err := newPGPinger(ctx, "::not a dsn::", ""); err == nil || !strings.Contains(err.Error(), "dsn") {
		t.Fatalf("bad dsn: %v", err)
	}
	if _, err := newPGPinger(ctx, "postgres://u:p@127.0.0.1:1/db", "no-port"); err == nil {
		t.Fatal("bad host:port override accepted")
	}
}

func TestRunRTTUsage(t *testing.T) {
	var ue usageError
	for name, args := range map[string][]string{
		"nothing to measure": {},
		"bad n":              {"--pg-dsn", "postgres://u@127.0.0.1:1/db", "--n", "0"},
		"bad dsn":            {"--pg-dsn", "::bad::"},
		"bad mongo uri":      {"--mongo-uri", "notamongouri"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := runRTT(context.Background(), args); !errors.As(err, &ue) {
				t.Fatalf("err = %v, want a usage error", err)
			}
		})
	}
}
