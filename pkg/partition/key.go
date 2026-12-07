package partition

import (
	"fmt"

	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/proto"
)

// KeyFromProto returns the partition key of a keyed event from its request
// message:
//
//	test.begin, test.end        (test_case.run_id, test_case.id)
//	test.failure, test.error    (run_id, test_id)
//	step.begin, step.end        (step.run_id, ExtractTestID(step.test_case_id, step.run_id))
//	suite.begin, suite.end      (suite.run_id, suite.id)
//	run.start                   (run_id)
//
// Empty ids never fail: they hash like any other value and the processor
// decides what to do with such events. It returns an error wrapping
// ErrNotKeyed for run.end and the live types, ErrUnknownEventType for unknown
// types, and ErrInvalidMessage for a nil message or one that is not the
// request type of eventType.
func KeyFromProto(eventType string, msg proto.Message) (Key, error) {
	switch eventType {
	case TypeTestBegin:
		req, err := request[*events.TestBeginEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return testCaseKey(req.GetTestCase()), nil
	case TypeTestEnd:
		req, err := request[*events.TestEndEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return testCaseKey(req.GetTestCase()), nil
	case TypeTestFailure:
		req, err := request[*events.TestFailureEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return Key{RunID: req.GetRunId(), ID: req.GetTestId()}, nil
	case TypeTestError:
		req, err := request[*events.TestErrorEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return Key{RunID: req.GetRunId(), ID: req.GetTestId()}, nil
	case TypeStepBegin:
		req, err := request[*events.StepBeginEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return stepKey(req.GetStep()), nil
	case TypeStepEnd:
		req, err := request[*events.StepEndEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return stepKey(req.GetStep()), nil
	case TypeSuiteBegin:
		req, err := request[*events.SuiteBeginEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return suiteKey(req.GetSuite()), nil
	case TypeSuiteEnd:
		req, err := request[*events.SuiteEndEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return suiteKey(req.GetSuite()), nil
	case TypeRunStart:
		req, err := request[*events.ReportRunStartEventRequest](eventType, msg)
		if err != nil {
			return Key{}, err
		}
		return Key{RunID: req.GetRunId()}, nil
	}
	return Key{}, notKeyed(eventType)
}

// notKeyed explains why eventType has no key: it is either unknown or routed
// without one.
func notKeyed(eventType string) error {
	if _, ok := routeOf(eventType); !ok {
		return fmt.Errorf("%w: %q", ErrUnknownEventType, eventType)
	}
	return fmt.Errorf("%w: %s", ErrNotKeyed, eventType)
}

// request returns msg as the request type T of eventType. Nil interfaces and
// typed nil pointers are rejected.
func request[T proto.Message](eventType string, msg proto.Message) (T, error) {
	var zero T
	if msg == nil || !msg.ProtoReflect().IsValid() {
		return zero, fmt.Errorf("%w: nil message for %s event", ErrInvalidMessage, eventType)
	}
	req, ok := msg.(T)
	if !ok {
		return zero, fmt.Errorf("%w: %s event needs %T, got %T", ErrInvalidMessage, eventType, zero, msg)
	}
	return req, nil
}

// The entity getters are nil-safe, so a missing nested message yields an empty
// key instead of an error.

func testCaseKey(tc *entities.TestCaseRun) Key {
	return Key{RunID: tc.GetRunId(), ID: tc.GetId()}
}

func stepKey(step *entities.StepRun) Key {
	runID := step.GetRunId()
	return Key{RunID: runID, ID: ExtractTestID(step.GetTestCaseId(), runID)}
}

func suiteKey(suite *entities.TestSuiteRun) Key {
	return Key{RunID: suite.GetRunId(), ID: suite.GetId()}
}

// extraction says where the key fields live in the protojson payload of an
// event.
type extraction struct {
	container names // object holding the fields; zero: the payload itself
	runID     names
	id        names // zero: the key has no id (run.start)
	stripRun  bool  // apply ExtractTestID to the id (step events)
}

var (
	fieldRunID      = names{"run_id", "runId"}
	fieldID         = names{"id", "id"}
	fieldTestID     = names{"test_id", "testId"}
	fieldTestCaseID = names{"test_case_id", "testCaseId"}
	fieldTestCase   = names{"test_case", "testCase"}
	fieldStep       = names{"step", "step"}
	fieldSuite      = names{"suite", "suite"}
)

func extractionFor(eventType string) (extraction, error) {
	switch eventType {
	case TypeTestBegin, TypeTestEnd:
		return extraction{container: fieldTestCase, runID: fieldRunID, id: fieldID}, nil
	case TypeTestFailure, TypeTestError:
		return extraction{runID: fieldRunID, id: fieldTestID}, nil
	case TypeStepBegin, TypeStepEnd:
		return extraction{container: fieldStep, runID: fieldRunID, id: fieldTestCaseID, stripRun: true}, nil
	case TypeSuiteBegin, TypeSuiteEnd:
		return extraction{container: fieldSuite, runID: fieldRunID, id: fieldID}, nil
	case TypeRunStart:
		return extraction{runID: fieldRunID}, nil
	}
	return extraction{}, notKeyed(eventType)
}

// KeyFromJSON returns the same key as KeyFromProto from the protojson payload
// of an event (the envelope's data member), without decoding the message.
//
// It makes one pass over data and stops as soon as the key fields are found,
// so it costs a few small allocations however large the payload is. Field
// names may be the proto names (run_id, test_case) or the lowerCamelCase JSON
// names (runId, testCase). Absent and null fields are empty ids, as protojson
// omits empty strings; if a field appears more than once the first occurrence
// wins. Syntax is only validated along the scanned path, so malformed JSON
// after the key fields goes unnoticed.
//
// It returns an error wrapping ErrNotKeyed or ErrUnknownEventType like
// KeyFromProto, and one wrapping ErrInvalidMessage when data is not a JSON
// object or a key field has the wrong type.
func KeyFromJSON(eventType string, data []byte) (Key, error) {
	ex, err := extractionFor(eventType)
	if err != nil {
		return Key{}, err
	}
	s := scanner{data: data}
	runID, id, err := s.extract(ex)
	if err != nil {
		return Key{}, fmt.Errorf("%w: %s payload: %w", ErrInvalidMessage, eventType, err)
	}
	if ex.stripRun {
		id = ExtractTestID(id, runID)
	}
	return Key{RunID: runID, ID: id}, nil
}
