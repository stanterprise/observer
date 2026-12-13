package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const drainSchema = "observer.loadgen.drain/v1"

// natsFlags select the JetStream stream and the durables to observe. The
// harness never looks at subjects: it observes durables by name prefix, so it
// works for the legacy single `processor` durable and for per-partition
// durables (`processor-pNN`) alike.
type natsFlags struct {
	url      string
	stream   string
	consumer string
	dlq      string
}

func addNATSFlags(fs *flag.FlagSet, defaultURL string) *natsFlags {
	nf := &natsFlags{}
	fs.StringVar(&nf.url, "nats-url", envOr(defaultURL, "NATS_URL"), "NATS server URL (env NATS_URL)")
	fs.StringVar(&nf.stream, "stream", envOr("tests_events", "NATS_STREAM"), "JetStream stream name (env NATS_STREAM)")
	fs.StringVar(&nf.consumer, "consumer", envOr("processor", "NATS_CONSUMER"), "durable consumer name prefix: every durable whose name starts with it is awaited (env NATS_CONSUMER)")
	fs.StringVar(&nf.dlq, "dlq-subject", envOr("tests.events.v1.dlq", "NATS_DLQ_SUBJECT"), "subject the processor dead-letters to (env NATS_DLQ_SUBJECT)")
	return nf
}

// connect opens a connection that survives server restarts.
func (nf *natsFlags) connect() (*nats.Conn, jetstream.JetStream, error) {
	nc, err := nats.Connect(nf.url,
		nats.Name("observer-loadgen"),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(200*time.Millisecond),
		nats.Timeout(5*time.Second),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("connect %s: %w", nf.url, err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, err
	}
	return nc, js, nil
}

// consumerState is the part of a durable's info that matters for draining.
type consumerState struct {
	Name        string `json:"name"`
	Pending     uint64 `json:"pending"`
	AckPending  int    `json:"ack_pending"`
	Redelivered int    `json:"redelivered"`
	Delivered   uint64 `json:"delivered_seq"`
	AckFloor    uint64 `json:"ack_floor_seq"`
	// Deliveries counts every delivery of the durable, repeated ones included
	// (the consumer sequence of the last delivered message).
	Deliveries uint64 `json:"deliveries"`
}

func (c consumerState) backlog() bool { return c.Pending > 0 || c.AckPending > 0 }

// streamSnapshot is a consistent-enough view of the stream and its durables.
type streamSnapshot struct {
	Msgs      uint64
	LastSeq   uint64
	Consumers []consumerState
}

func snapshotStream(ctx context.Context, stream jetstream.Stream) (streamSnapshot, error) {
	info, err := stream.Info(ctx)
	if err != nil {
		return streamSnapshot{}, err
	}
	snap := streamSnapshot{Msgs: info.State.Msgs, LastSeq: info.State.LastSeq}
	lister := stream.ListConsumers(ctx)
	for ci := range lister.Info() {
		snap.Consumers = append(snap.Consumers, consumerState{
			Name:        ci.Name,
			Pending:     ci.NumPending,
			AckPending:  ci.NumAckPending,
			Redelivered: ci.NumRedelivered,
			Delivered:   ci.Delivered.Stream,
			AckFloor:    ci.AckFloor.Stream,
			Deliveries:  ci.Delivered.Consumer,
		})
	}
	if err := lister.Err(); err != nil {
		return streamSnapshot{}, err
	}
	sort.Slice(snap.Consumers, func(i, j int) bool { return snap.Consumers[i].Name < snap.Consumers[j].Name })
	return snap, nil
}

// withPrefix selects the durables whose name starts with prefix.
func (s streamSnapshot) withPrefix(prefix string) []consumerState {
	var out []consumerState
	for _, c := range s.Consumers {
		if strings.HasPrefix(c.Name, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// redeliveries counts the deliveries beyond the first one of the durables whose
// name starts with prefix, given the number of distinct messages they consumed:
// polling num_redelivered misses messages that are redelivered and acked
// between two polls, the delivery counters do not. A stream message that no
// durable consumes makes the count too low, never too high.
func (s streamSnapshot) redeliveries(prefix string, distinct uint64) uint64 {
	var total uint64
	for _, c := range s.withPrefix(prefix) {
		total += c.Deliveries
	}
	if total <= distinct {
		return 0
	}
	return total - distinct
}

// dlqCount counts the messages stored on the DLQ subject (and below it). The
// dead letters live in the same stream as the events, so the stream's per
// subject message counts are the source of truth.
func dlqCount(ctx context.Context, stream jetstream.Stream, subject string) (uint64, error) {
	if subject == "" {
		return 0, nil
	}
	filters := []string{subject}
	if !strings.HasSuffix(subject, ">") && !strings.HasSuffix(subject, "*") {
		filters = append(filters, subject+".>")
	}
	var total uint64
	for _, f := range filters {
		info, err := stream.Info(ctx, jetstream.WithSubjectFilter(f))
		if err != nil {
			return 0, err
		}
		for _, n := range info.State.Subjects {
			total += n
		}
	}
	return total, nil
}

// waitStream returns the stream, waiting up to wait for it to be created.
func waitStream(ctx context.Context, js jetstream.JetStream, name string, wait time.Duration) (jetstream.Stream, error) {
	deadline := time.Now().Add(wait)
	for {
		s, err := js.Stream(ctx, name)
		if err == nil {
			return s, nil
		}
		if !errors.Is(err, jetstream.ErrStreamNotFound) || time.Now().After(deadline) {
			return nil, fmt.Errorf("stream %q: %w", name, err)
		}
		if !sleepCtx(ctx, 250*time.Millisecond) {
			return nil, ctx.Err()
		}
	}
}

// DrainResult is written by `drain --out`.
type DrainResult struct {
	Schema         string `json:"schema"`
	Stream         string `json:"stream"`
	ConsumerPrefix string `json:"consumer_prefix"`
	// Messages is the number of events the throughput refers to.
	Messages       int    `json:"messages"`
	StreamMessages uint64 `json:"stream_messages"`
	// DrainSeconds runs from the start of the drain command to the first poll
	// at which every durable had nothing pending (and stayed so).
	DrainSeconds float64 `json:"drain_seconds"`
	// ProcessingSeconds runs from the first observed consumption progress to
	// the same instant; it excludes the processors' start-up.
	ProcessingSeconds float64 `json:"processing_seconds"`
	// MsgPerSec is Messages/ProcessingSeconds.
	MsgPerSec float64 `json:"msg_per_s"`
	// E2ESeconds runs from the start of the send (--send-result) to the end of
	// the drain.
	E2ESeconds   float64 `json:"e2e_seconds,omitempty"`
	E2EMsgPerSec float64 `json:"e2e_msg_per_s,omitempty"`
	TimedOut     bool    `json:"timed_out"`
	DLQ          uint64  `json:"dlq"`
	Consumers    int     `json:"consumers"`
	// Redeliveries counts the deliveries beyond the first one over all durables
	// (after a crash the unacknowledged messages come back once per crash and
	// batch); PeakRedelivered is the highest number of messages waiting for a
	// redelivery that a poll happened to see, which short redeliveries escape.
	Redeliveries    uint64 `json:"redeliveries"`
	PeakRedelivered int    `json:"peak_redelivered"`
	StartUnixNano   int64  `json:"start_unix_nano"`
	EndUnixNano     int64  `json:"end_unix_nano"`
	// Backlog is the state of the durables when the drain gave up (timeout).
	Backlog []consumerState `json:"backlog,omitempty"`
}

// drainTracker turns a series of snapshots into the drain verdict. It is a
// plain state machine so that it can be tested without a NATS server.
type drainTracker struct {
	prefix  string
	expect  int
	stable  time.Duration
	started time.Time

	initialProgress uint64
	haveInitial     bool
	progressAt      time.Time
	quiescentAt     time.Time
	lastSeq         uint64
	lastConsumers   int
	peakRedelivered int
	consumers       int
	// done and finishedAt are set once the stable window elapsed.
	done       bool
	finishedAt time.Time
}

func newDrainTracker(prefix string, expect int, stable time.Duration, start time.Time) *drainTracker {
	return &drainTracker{prefix: prefix, expect: expect, stable: stable, started: start}
}

// observe feeds one snapshot taken at now; it returns true once drained.
func (d *drainTracker) observe(now time.Time, s streamSnapshot) bool {
	cs := s.withPrefix(d.prefix)
	d.consumers = len(cs)

	var pending uint64
	var ackPending, redelivered int
	var progress uint64
	for _, c := range cs {
		pending += c.Pending
		ackPending += c.AckPending
		redelivered += c.Redelivered
		progress += c.Delivered + c.AckFloor
	}
	if redelivered > d.peakRedelivered {
		d.peakRedelivered = redelivered
	}
	if len(cs) > 0 {
		if !d.haveInitial {
			d.haveInitial, d.initialProgress = true, progress
			if progress > 0 {
				// The durable was already consuming when first seen.
				d.progressAt = now
			}
		} else if d.progressAt.IsZero() && progress > d.initialProgress {
			d.progressAt = now
		}
	}

	quiescent := len(cs) >= d.expect && len(cs) > 0 && pending == 0 && ackPending == 0
	// A durable that appears (a processor registering its partitions one by
	// one) or disappears restarts the stable window just like a growing stream.
	unchanged := s.LastSeq == d.lastSeq && len(cs) == d.lastConsumers
	if quiescent && unchanged && !d.quiescentAt.IsZero() {
		if now.Sub(d.quiescentAt) >= d.stable {
			d.done, d.finishedAt = true, d.quiescentAt
		}
	} else if quiescent {
		// First quiescent poll, or the stream or the durables changed.
		d.quiescentAt = now
	} else {
		d.quiescentAt = time.Time{}
	}
	d.lastSeq, d.lastConsumers = s.LastSeq, len(cs)
	if quiescent && d.stable <= 0 {
		d.done, d.finishedAt = true, now
	}
	return d.done
}

// drainSeconds and processingSeconds measure up to the end of the drain.
func (d *drainTracker) drainSeconds() float64 {
	return d.finishedAt.Sub(d.started).Seconds()
}

func (d *drainTracker) processingSeconds() float64 {
	if d.progressAt.IsZero() || d.progressAt.After(d.finishedAt) {
		return d.drainSeconds()
	}
	return d.finishedAt.Sub(d.progressAt).Seconds()
}

type drainFlags struct {
	nats       *natsFlags
	timeout    time.Duration
	stable     time.Duration
	poll       time.Duration
	expect     int
	messages   int
	sendResult string
	out        string
	quiet      bool
}

func runDrain(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("drain", flag.ContinueOnError)
	f := &drainFlags{}
	f.nats = addNATSFlags(fs, "nats://localhost:4222")
	fs.DurationVar(&f.timeout, "timeout", 10*time.Minute, "give up after this long")
	fs.DurationVar(&f.stable, "stable", time.Second, "the drained state must hold this long")
	fs.DurationVar(&f.poll, "poll", 50*time.Millisecond, "polling interval")
	fs.IntVar(&f.expect, "expect-consumers", 1, "wait for at least this many durables matching the prefix")
	fs.IntVar(&f.messages, "messages", 0, "events to compute msg/s with (default: acked messages of --send-result, else the stream's messages without dead letters)")
	fs.StringVar(&f.sendResult, "send-result", "", "result file of `send`: gives the message count and the start of the send (end-to-end time)")
	fs.StringVar(&f.out, "out", "", "write the result JSON to this file")
	fs.BoolVar(&f.quiet, "quiet", false, "no progress lines")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), `usage: loadgen drain [flags]

Waits until the processors have consumed everything: polls every JetStream
durable of the stream whose name starts with --consumer until num_pending == 0
and num_ack_pending == 0 for all of them (and the state has held for --stable).
Reports the time to drain, msg/s and the dead-letter count. Durables may come
and go and processors may be killed and restarted meanwhile: durables outlive
their processors and unacked messages are redelivered, so the drain simply
keeps waiting. Exits 1 on timeout.

flags:
`)
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print drain usage: %w", usageErr)
	}
	res, err := drain(ctx, f, os.Stderr)
	if res != nil {
		if err := printDrainSummary(os.Stdout, res); err != nil {
			return fmt.Errorf("write drain summary: %w", err)
		}
		if f.out != "" {
			if werr := writeJSONFile(f.out, res); werr != nil {
				return fmt.Errorf("write %s: %w", f.out, werr)
			}
		}
	}
	if err != nil {
		return err
	}
	if res.TimedOut {
		return errFailed
	}
	return nil
}

func drain(ctx context.Context, f *drainFlags, logw io.Writer) (*DrainResult, error) {
	var send SendResult
	if f.sendResult != "" {
		if err := readJSONFile(f.sendResult, &send); err != nil {
			return nil, err
		}
	}
	nc, js, err := f.nats.connect()
	if err != nil {
		return nil, err
	}
	defer nc.Close()
	stream, err := waitStream(ctx, js, f.nats.stream, 30*time.Second)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	tr := newDrainTracker(f.nats.consumer, f.expect, f.stable, start)
	res := &DrainResult{Schema: drainSchema, Stream: f.nats.stream, ConsumerPrefix: f.nats.consumer, StartUnixNano: start.UnixNano()}

	last, timedOut, err := pollDrain(ctx, stream, f, tr, logw)
	if err != nil {
		return nil, err
	}
	res.Consumers = tr.consumers
	res.PeakRedelivered = tr.peakRedelivered
	res.StreamMessages = last.Msgs
	if timedOut {
		now := time.Now()
		res.TimedOut = true
		res.EndUnixNano = now.UnixNano()
		res.DrainSeconds = round(now.Sub(start).Seconds(), 3)
		for _, c := range last.withPrefix(f.nats.consumer) {
			if c.backlog() {
				res.Backlog = append(res.Backlog, c)
			}
		}
		if _, err := fmt.Fprintf(logw, "drain: timed out after %s with %d durable(s) matching %q\n", f.timeout, tr.consumers, f.nats.consumer); err != nil {
			return nil, fmt.Errorf("write drain timeout log: %w", err)
		}
		return res, nil
	}
	res.EndUnixNano = tr.finishedAt.UnixNano()
	res.DrainSeconds = round(tr.drainSeconds(), 3)
	res.ProcessingSeconds = round(tr.processingSeconds(), 3)

	cctx, ccancel := context.WithTimeout(ctx, 10*time.Second)
	defer ccancel()
	dlq, err := dlqCount(cctx, stream, f.nats.dlq)
	if err != nil {
		if _, logErr := fmt.Fprintf(logw, "drain: cannot count dead letters: %v\n", err); logErr != nil {
			return nil, fmt.Errorf("write dead-letter warning: %w", logErr)
		}
	}
	res.DLQ = dlq
	if last.Msgs > dlq {
		res.Redeliveries = last.redeliveries(f.nats.consumer, last.Msgs-dlq)
	}

	switch {
	case f.messages > 0:
		res.Messages = f.messages
	case send.Acked > 0:
		res.Messages = send.Acked
	case last.Msgs > dlq:
		res.Messages = int(last.Msgs - dlq)
	}
	if res.ProcessingSeconds > 0 {
		res.MsgPerSec = round(float64(res.Messages)/res.ProcessingSeconds, 1)
	}
	if send.StartUnixNano > 0 {
		e2e := time.Duration(res.EndUnixNano - send.StartUnixNano)
		res.E2ESeconds = round(e2e.Seconds(), 3)
		if e2e > 0 {
			res.E2EMsgPerSec = round(float64(res.Messages)/e2e.Seconds(), 1)
		}
	}
	return res, nil
}

// pollDrain polls the stream until tr reports it drained (timedOut=false) or
// f.timeout elapsed (timedOut=true). Transient polling errors, for example
// while the NATS connection recovers, are retried.
func pollDrain(ctx context.Context, stream jetstream.Stream, f *drainFlags, tr *drainTracker, logw io.Writer) (last streamSnapshot, timedOut bool, err error) {
	dctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	lastLog := tr.started
	failures := 0
	for {
		pctx, pcancel := context.WithTimeout(dctx, 5*time.Second)
		snap, perr := snapshotStream(pctx, stream)
		pcancel()
		now := time.Now()
		switch {
		case perr == nil:
			failures = 0
			last = snap
			if tr.observe(now, snap) {
				return last, false, nil
			}
		case dctx.Err() == nil:
			failures++
			if _, err := fmt.Fprintf(logw, "drain: poll failed (%d): %v\n", failures, perr); err != nil {
				return last, false, fmt.Errorf("write drain polling warning: %w", err)
			}
			if failures >= 100 {
				return last, false, fmt.Errorf("polling stream %q: %w", f.nats.stream, perr)
			}
		}
		if ctx.Err() != nil {
			return last, false, ctx.Err()
		}
		if dctx.Err() != nil {
			return last, true, nil
		}
		if !f.quiet && now.Sub(lastLog) >= 2*time.Second {
			lastLog = now
			var p uint64
			var a int
			for _, c := range last.withPrefix(f.nats.consumer) {
				p += c.Pending
				a += c.AckPending
			}
			if _, err := fmt.Fprintf(logw, "drain: %d durable(s), pending=%d ack_pending=%d redelivered_peak=%d (%.0fs)\n",
				tr.consumers, p, a, tr.peakRedelivered, now.Sub(tr.started).Seconds()); err != nil {
				return last, false, fmt.Errorf("write drain progress: %w", err)
			}
		}
		sleepCtx(dctx, f.poll)
	}
}

func printDrainSummary(w io.Writer, r *DrainResult) error {
	if r.TimedOut {
		if _, err := fmt.Fprintf(w, "DRAIN  TIMED OUT after %.1fs: %d durable(s) matching %q, stream holds %s messages\n",
			r.DrainSeconds, r.Consumers, r.ConsumerPrefix, thousands(int(r.StreamMessages))); err != nil {
			return err
		}
		for _, c := range r.Backlog {
			if _, err := fmt.Fprintf(w, "DRAIN    %s pending=%d ack_pending=%d redelivered=%d\n", c.Name, c.Pending, c.AckPending, c.Redelivered); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := fmt.Fprintf(w, "DRAIN  messages=%s drain=%.2fs processing=%.2fs  %.0f msg/s\n",
		thousands(r.Messages), r.DrainSeconds, r.ProcessingSeconds, r.MsgPerSec); err != nil {
		return err
	}
	if r.E2ESeconds > 0 {
		if _, err := fmt.Fprintf(w, "DRAIN  end-to-end %.2fs  %.0f msg/s (send start .. drained)\n", r.E2ESeconds, r.E2EMsgPerSec); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "DRAIN  dlq=%d durables=%d redeliveries=%d (peak waiting %d) stream_messages=%s\n",
		r.DLQ, r.Consumers, r.Redeliveries, r.PeakRedelivered, thousands(int(r.StreamMessages)))
	return err
}
