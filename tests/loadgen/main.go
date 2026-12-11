// Command loadgen is the load and integrity harness of the Observer event
// pipeline (ingestion gRPC -> NATS JetStream -> processor -> PostgreSQL and
// MongoDB). It talks to the services and to the stores directly and imports no
// processor or repository package, so it measures any build and keeps compiling
// while the processor changes.
//
// Most runs are driven by scripts/loadtest/run.sh (mise run loadtest), which builds
// the services, starts the infrastructure in Docker, runs the phases below and
// prints a result table and one JSON line per run. By hand:
//
//	loadgen reset  --nats-url URL --dsn DSN --mongo-uri URI
//	loadgen send   --workload w1 --shards 2 --target host:port --out send.json
//	loadgen drain  --nats-url URL --send-result send.json --out drain.json
//	loadgen verify --send-result send.json --dsn DSN --nats-url URL
//
// The workloads are deterministic for a --seed: w1 (100 tests x 10 steps), w2
// (4 tests x 1000 steps), w3 (400 tests without steps), heavy (one test with
// --steps 20000 at --depth 30) and custom. "loadgen plan" prints the message
// count of any of them. send behaves like the Playwright reporter: N
// independent sequential shards, a 1 s deadline per RPC, up to 3 retries of the
// same request, then the message is dropped and counted.
//
// drain waits until every JetStream durable whose name starts with --consumer
// is empty (so the legacy durable and per-partition durables alike) and reads
// the dead-letter subject. verify regenerates the workload and checks the final
// PostgreSQL state, one PASS|FAIL line each: a.tests, b.steps,
// c.failures-attached, d.run-stats, e.run-end, f.dlq and g.backlog. Check c
// fails on a processor that attaches every failure to retry index 0;
// --expect-retry-fix=false reports it as a known baseline bug instead.
//
// "loadgen <command> --help" documents the flags of a command. The JSON line of
// a run is the Result type of report.go (schema observer.loadtest.result/v1).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

type command struct {
	name    string
	summary string
	run     func(ctx context.Context, args []string) error
}

var commands = []command{
	{"send", "drive the ingestion gRPC server with N independent sequential shards", runSend},
	{"drain", "wait until the processors have consumed everything (JetStream durables empty)", runDrain},
	{"verify", "check the final PostgreSQL state against the regenerated workload", runVerify},
	{"reset", "delete the JetStream stream, truncate PostgreSQL, drop the MongoDB step collections", runReset},
	{"plan", "print how many messages a workload produces (offline)", runPlan},
	{"delayproxy", "TCP proxy that adds a fixed one-way delay", runDelayProxy},
	{"rtt", "measure (or calibrate) the effective round trip time to PostgreSQL and MongoDB", runRTT},
	{"report", "merge the result files of one run into a table and one JSON line", runReport},
	{"wait", "wait until PostgreSQL, MongoDB, NATS or a gRPC service is ready", runWait},
	{"freeport", "print free loopback TCP ports", runFreePort},
}

func usage(w io.Writer) error {
	if _, err := fmt.Fprint(w, `loadgen - load and integrity harness for the Observer event pipeline

usage: loadgen <command> [flags]      (loadgen <command> --help for the flags)

commands:
`); err != nil {
		return err
	}
	for _, c := range commands {
		if _, err := fmt.Fprintf(w, "  %-11s %s\n", c.name, c.summary); err != nil {
			return err
		}
	}
	_, err := fmt.Fprint(w, `
Exit status: 0 success, 1 the run completed with a negative verdict (a check
failed, the drain timed out) or an error occurred, 2 usage error, 130 interrupted.

Most runs are driven by scripts/loadtest/run.sh (mise run loadtest).
`)
	return err
}

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 0 {
		if err := usage(os.Stderr); err != nil {
			return 1
		}
		return 2
	}
	name := args[0]
	if name == "-h" || name == "--help" || name == "help" {
		if name == "help" && len(args) > 1 {
			return run([]string{args[1], "--help"})
		}
		if err := usage(os.Stdout); err != nil {
			return 1
		}
		return 0
	}
	var cmd *command
	for i := range commands {
		if commands[i].name == name {
			cmd = &commands[i]
			break
		}
	}
	if cmd == nil {
		fmt.Fprintf(os.Stderr, "loadgen: unknown command %q\n\n", name)
		if err := usage(os.Stderr); err != nil {
			return 1
		}
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return exitCode(ctx, cmd.name, cmd.run(ctx, args[1:]))
}

// exitCode maps the outcome of a command to the process exit status.
func exitCode(ctx context.Context, name string, err error) int {
	var ue usageError
	switch {
	case err == nil, errors.Is(err, errHelp):
		return 0
	case errors.Is(err, errUsagePrinted):
		return 2
	case errors.Is(err, errFailed):
		return 1
	case errors.As(err, &ue):
		fmt.Fprintf(os.Stderr, "loadgen %s: %v\n", name, ue)
		return 2
	case ctx.Err() != nil && errors.Is(err, context.Canceled):
		fmt.Fprintf(os.Stderr, "loadgen %s: interrupted\n", name)
		return 130
	default:
		fmt.Fprintf(os.Stderr, "loadgen %s: %v\n", name, err)
		return 1
	}
}
