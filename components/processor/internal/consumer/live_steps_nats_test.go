package consumer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	eventmodel "github.com/stanterprise/observer/internal/event"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/publisher"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
)

// Partitioned publisher -> two competing consumer instances -> PostgreSQL +
// MongoDB, with retries across two shard executions.
func TestLiveStepsNATSEndToEnd(t *testing.T) {
	url := natsTestURL(t)
	s := startRealStores(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	const parts = 16
	stream := fmt.Sprintf("live_steps_e2e_%d", time.Now().UnixNano())
	prefix := stream + ".events"

	pub, err := publisher.NewNATSPublisher(publisher.NATSConfig{URL: url, StreamName: stream, SubjectPrefix: prefix, Partitions: parts}, logger)
	if err != nil {
		t.Fatal(err)
	}
	registerConsumerTestCleanup(t, "close NATS publisher", pub.Close)
	_, js := connectJS(t, url)
	t.Cleanup(func() { _ = js.DeleteStream(context.Background(), stream) })

	ctx, cancel := context.WithCancel(context.Background())
	var dones []chan error
	var statsDones []chan struct{}
	for i := 0; i < 2; i++ {
		c := s.consumer(nil)
		_, jsi := connectJS(t, url)
		cfg := engineConfig{
			Stream: stream, ConsumerName: "processor", Prefix: prefix, DLQSubject: prefix + ".dlq", Partitions: parts,
			Workers: 8, AckWait: 10 * time.Second, NakSchedule: []time.Duration{50 * time.Millisecond, 200 * time.Millisecond},
			MaxDeliver: 5, ShutdownTimeout: 10 * time.Second, HandlerTimeout: 30 * time.Second,
		}
		eng := newEngine(jsi, cfg, c.dispatchEvent, logger, nil)
		sd := make(chan struct{})
		statsDones = append(statsDones, sd)
		go func() { defer close(sd); c.stats.Run(ctx) }()
		d := make(chan error, 1)
		dones = append(dones, d)
		go func() { d <- eng.run(ctx) }()
	}
	defer func() {
		cancel()
		for i := range dones {
			<-statsDones[i]
			if err := <-dones[i]; err != nil {
				t.Errorf("engine: %v", err)
			}
		}
	}()

	const runID = "e2e-steps-run"
	pubCtx, pubCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer pubCancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	type attempt struct {
		status common.TestStatus
		steps  int
	}
	type testPlan struct {
		id       string
		attempts []attempt
		final    string
	}
	shards := []string{"shard-1", "shard-2"}
	var plans []testPlan
	execOf := map[string]string{}
	for _, exec := range shards {
		for i := 0; i < 6; i++ {
			id := fmt.Sprintf("%s-pass-%d", exec, i)
			plans = append(plans, testPlan{id, []attempt{{common.TestStatus_PASSED, 5 + i}}, "PASSED"})
			execOf[id] = exec
		}
		flaky := exec + "-flaky"
		plans = append(plans, testPlan{flaky, []attempt{{common.TestStatus_FAILED, 4}, {common.TestStatus_PASSED, 7}}, "FLAKY"})
		execOf[flaky] = exec
		bad := exec + "-bad"
		plans = append(plans, testPlan{bad, []attempt{{common.TestStatus_FAILED, 3}, {common.TestStatus_FAILED, 3}}, "FAILED"})
		execOf[bad] = exec
	}

	for _, exec := range shards {
		suite := &entities.TestSuiteRun{Id: "suite", RunId: runID, Name: "root"}
		must(pub.Publish(pubCtx, eventmodel.EventTypeRunStart, &events.ReportRunStartEventRequest{RunId: runID, ExecutionId: exec, Name: "e2e", TestSuites: []*entities.TestSuiteRun{suite}}))
	}
	for _, p := range plans {
		exec := execOf[p.id]
		for ai, a := range p.attempts {
			tc := func(st common.TestStatus) *entities.TestCaseRun {
				return &entities.TestCaseRun{Id: p.id, Name: p.id, RunId: runID, ExecutionId: exec, TestSuiteId: "suite", Status: st, RetryIndex: int32(ai)}
			}
			must(pub.Publish(pubCtx, eventmodel.EventTypeTestBegin, &events.TestBeginEventRequest{TestCase: tc(common.TestStatus_RUNNING)}))
			// Nested pairs: step k is a child of k-1 for the first half, the rest are roots.
			step := func(k int, st common.TestStatus) *entities.StepRun {
				parent := ""
				if k > 0 && k < a.steps/2 {
					parent = fmt.Sprintf("%s-a%d-s%d", p.id, ai, k-1)
				}
				return &entities.StepRun{Id: fmt.Sprintf("%s-a%d-s%d", p.id, ai, k), RunId: runID, ExecutionId: exec,
					TestCaseId: runID + "-" + p.id, ParentStepId: parent, Title: fmt.Sprintf("step %d", k), RetryIndex: int32(ai), Status: st}
			}
			for k := 0; k < a.steps; k++ {
				must(pub.Publish(pubCtx, eventmodel.EventTypeStepBegin, &events.StepBeginEventRequest{Step: step(k, common.TestStatus_RUNNING)}))
			}
			for k := a.steps - 1; k >= 0; k-- {
				must(pub.Publish(pubCtx, eventmodel.EventTypeStepEnd, &events.StepEndEventRequest{Step: step(k, common.TestStatus_PASSED)}))
			}
			must(pub.Publish(pubCtx, eventmodel.EventTypeTestEnd, &events.TestEndEventRequest{TestCase: tc(a.status)}))
		}
	}
	for _, exec := range shards {
		must(pub.Publish(pubCtx, eventmodel.EventTypeRunEnd, &events.TestRunEndEventRequest{RunId: runID, ExecutionId: exec, FinalStatus: common.TestStatus_FAILED}))
	}

	totalAttempts := 0
	for _, p := range plans {
		totalAttempts += len(p.attempts)
	}
	eventually(t, 90*time.Second, "all attempts finished", func() bool {
		var n int64
		_ = s.gorm.Model(&m.TestAttempt{}).Where("run_id = ? AND status IN ('PASSED','FAILED')", runID).Count(&n).Error
		if testing.Verbose() {
			var all int64
			_ = s.gorm.Model(&m.TestAttempt{}).Where("run_id = ?", runID).Count(&all).Error
			t.Logf("attempts finished %d / present %d / want %d", n, all, totalAttempts)
		}
		return n == int64(totalAttempts)
	})

	for _, p := range plans {
		var test m.Test
		if err := s.gorm.First(&test, "run_id = ? AND id = ?", runID, p.id).Error; err != nil {
			t.Fatalf("%s: %v", p.id, err)
		}
		if test.Status != p.final {
			t.Errorf("%s status = %s, want %s", p.id, test.Status, p.final)
		}
		for ai, a := range p.attempts {
			raw, at := s.attemptSteps(t, runID, execOf[p.id], p.id, int32(ai))
			if at.Status != a.status.String() {
				t.Errorf("%s attempt %d status = %s, want %s", p.id, ai, at.Status, a.status)
			}
			if raw == nil {
				t.Errorf("%s attempt %d has no steps", p.id, ai)
				continue
			}
			// Publish order is preserved: top-level steps are s0 (with its chain), then half..n-1.
			var evs []stepEv
			for k := 0; k < a.steps; k++ {
				parent := ""
				if k > 0 && k < a.steps/2 {
					parent = fmt.Sprintf("%s-a%d-s%d", p.id, ai, k-1)
				}
				e := &entities.StepRun{Id: fmt.Sprintf("%s-a%d-s%d", p.id, ai, k), ParentStepId: parent, Title: fmt.Sprintf("step %d", k), Status: common.TestStatus_PASSED}
				evs = append(evs, stepEv{begin: true, seq: uint64(k + 1), step: e}, stepEv{seq: uint64(1000 + a.steps - k), step: e})
			}
			if n, _ := assertStepsMatch(t, raw, evs); n != a.steps {
				t.Errorf("%s attempt %d has %d steps, want %d", p.id, ai, n, a.steps)
			}
			if s.buffered(t, runID, execOf[p.id], p.id, int32(ai)) {
				t.Errorf("%s attempt %d left step documents behind", p.id, ai)
			}
		}
	}
}
