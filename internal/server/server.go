package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/observer/internal/publisher"
	"github.com/stanterprise/observer/internal/storage"
	"github.com/stanterprise/observer/internal/telemetry"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	events "github.com/stanterprise/proto-go/testsystem/v1/events"
	observer "github.com/stanterprise/proto-go/testsystem/v1/observer"
	grpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

const maxGRPCRecvMsgSize = 40 * 1024 * 1024

type EventServer struct {
	observer.UnimplementedTestEventCollectorServer
	logger    *slog.Logger
	publisher *publisher.NATSPublisher
	storage   storage.Driver
}

// New returns a new EventServer. If logger is nil, a no-op logger is used.
func New(logger *slog.Logger) *EventServer {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}
	return &EventServer{logger: logger, publisher: nil}
}

// NewWithPublisher returns a new EventServer with NATS publisher support.
// If logger is nil, a no-op logger is used. The publisher parameter is optional.
func NewWithPublisher(logger *slog.Logger, pub *publisher.NATSPublisher) *EventServer {
	return NewWithPublisherAndStorage(logger, pub, nil)
}

func NewWithPublisherAndStorage(logger *slog.Logger, pub *publisher.NATSPublisher, driver storage.Driver) *EventServer {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}
	return &EventServer{logger: logger, publisher: pub, storage: driver}
}

// noopWriter implements io.Writer but drops logs when no logger provided.
type noopWriter struct{}

func (n *noopWriter) Write(p []byte) (int, error) { return len(p), nil }

func validateTestID(id string) error {
	if id == "" {
		return errors.New("test_id is required")
	}
	return nil
}

func (s *EventServer) ReportTestBegin(ctx context.Context, in *events.TestBeginEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.TestCase == nil {
		return nil, status.Error(codes.InvalidArgument, "test_case is required")
	}
	if err := validateTestID(in.TestCase.Id); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	s.logger.Debug("test start", "run_id", in.TestCase.RunId, "title", in.TestCase.Name, "metadata_count", len(in.TestCase.Metadata))

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.prepareAttachments(ctx, in.TestCase.Attachments, storage.AttachmentScope{RunID: in.TestCase.RunId, TestID: in.TestCase.Id, AttemptIndex: in.TestCase.RetryIndex}); err != nil {
			return nil, err
		}
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeTestBegin, in); err != nil {
			s.logger.Error("publish to NATS failed", "id", in.TestCase.Id, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Test begin received"}, nil
}

func (s *EventServer) ReportTestEnd(ctx context.Context, in *events.TestEndEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.TestCase == nil {
		return nil, status.Error(codes.InvalidArgument, "test_case is required")
	}
	if err := validateTestID(in.TestCase.Id); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	s.logger.Debug("test end", "id", in.TestCase.Id, "status", in.TestCase.Status)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.prepareAttachments(ctx, in.TestCase.Attachments, storage.AttachmentScope{RunID: in.TestCase.RunId, TestID: in.TestCase.Id, AttemptIndex: in.TestCase.RetryIndex}); err != nil {
			return nil, err
		}
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeTestEnd, in); err != nil {
			s.logger.Error("publish to NATS failed", "id", in.TestCase.Id, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Test end received"}, nil
}

func (s *EventServer) ReportStepBegin(ctx context.Context, in *events.StepBeginEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.Step == nil {
		return nil, status.Error(codes.InvalidArgument, "step is required")
	}
	if in.Step.Id == "" {
		return nil, status.Error(codes.InvalidArgument, "step.id is required")
	}
	s.logger.Debug("step start", "id", in.Step.Id, "title", in.Step.Title, "category", in.Step.Category)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		scope := storage.AttachmentScope{RunID: in.Step.RunId, TestID: partition.ExtractTestID(in.Step.TestCaseId, in.Step.RunId), AttemptIndex: in.Step.RetryIndex, StepID: in.Step.Id}
		if err := s.prepareAttachments(ctx, in.Step.Attachments, scope); err != nil {
			return nil, err
		}
		if err := s.prepareStepMetadataAttachments(ctx, in.Step.Metadata, scope); err != nil {
			return nil, err
		}
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeStepBegin, in); err != nil {
			s.logger.Error("publish to NATS failed", "id", in.Step.Id, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Step begin received"}, nil
}

func (s *EventServer) ReportStepEnd(ctx context.Context, in *events.StepEndEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.Step == nil {
		return nil, status.Error(codes.InvalidArgument, "step is required")
	}
	if in.Step.Id == "" {
		return nil, status.Error(codes.InvalidArgument, "step.id is required")
	}
	s.logger.Debug("step end", "id", in.Step.Id, "status", in.Step.Status)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		scope := storage.AttachmentScope{RunID: in.Step.RunId, TestID: partition.ExtractTestID(in.Step.TestCaseId, in.Step.RunId), AttemptIndex: in.Step.RetryIndex, StepID: in.Step.Id}
		if err := s.prepareAttachments(ctx, in.Step.Attachments, scope); err != nil {
			return nil, err
		}
		if err := s.prepareStepMetadataAttachments(ctx, in.Step.Metadata, scope); err != nil {
			return nil, err
		}
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeStepEnd, in); err != nil {
			s.logger.Error("publish to NATS failed", "id", in.Step.Id, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Step end received"}, nil
}

func (s *EventServer) ReportSuiteBegin(ctx context.Context, in *events.SuiteBeginEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.Suite == nil {
		return nil, status.Error(codes.InvalidArgument, "suite is required")
	}
	if in.Suite.Id == "" {
		return nil, status.Error(codes.InvalidArgument, "suite.id is required")
	}
	s.logger.Debug("suite start", "id", in.Suite.Id, "name", in.Suite.Name)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeSuiteBegin, in); err != nil {
			s.logger.Error("publish to NATS failed", "id", in.Suite.Id, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Suite begin received"}, nil
}

func (s *EventServer) ReportSuiteEnd(ctx context.Context, in *events.SuiteEndEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.Suite == nil {
		return nil, status.Error(codes.InvalidArgument, "suite is required")
	}
	if in.Suite.Id == "" {
		return nil, status.Error(codes.InvalidArgument, "suite.id is required")
	}
	s.logger.Debug("suite end", "id", in.Suite.Id, "status", in.Suite.Status)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeSuiteEnd, in); err != nil {
			s.logger.Error("publish to NATS failed", "id", in.Suite.Id, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Suite end received"}, nil
}

func (s *EventServer) ReportTestFailure(ctx context.Context, in *events.TestFailureEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.TestId == "" {
		return nil, status.Error(codes.InvalidArgument, "test_id is required")
	}
	s.logger.Info("test failure", "test_id", in.TestId, "message", in.FailureMessage)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.prepareAttachments(ctx, in.Attachments, storage.AttachmentScope{RunID: in.RunId, TestID: in.TestId, AttemptIndex: in.RetryIndex}); err != nil {
			return nil, err
		}
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeTestFailure, in); err != nil {
			s.logger.Error("publish to NATS failed", "test_id", in.TestId, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Test failure received"}, nil
}

func (s *EventServer) ReportTestError(ctx context.Context, in *events.TestErrorEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.TestId == "" {
		return nil, status.Error(codes.InvalidArgument, "test_id is required")
	}
	s.logger.Info("test error", "test_id", in.TestId, "message", in.ErrorMessage)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.prepareAttachments(ctx, in.Attachments, storage.AttachmentScope{RunID: in.RunId, TestID: in.TestId, AttemptIndex: in.RetryIndex}); err != nil {
			return nil, err
		}
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeTestError, in); err != nil {
			s.logger.Error("publish to NATS failed", "test_id", in.TestId, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Test error received"}, nil
}

func (s *EventServer) prepareAttachments(ctx context.Context, attachments []*common.Attachment, scope storage.AttachmentScope) error {
	if s.storage == nil || s.storage.Name() != "s3" {
		return nil
	}
	for _, attachment := range attachments {
		if attachment == nil {
			return status.Error(codes.InvalidArgument, "attachment is required")
		}
		if storageKey, isReference, err := storage.ParseS3ReferenceURI(attachment.GetUri()); err != nil {
			return status.Error(codes.InvalidArgument, "invalid S3 attachment reference")
		} else if isReference {
			if err := storage.ValidateStorageKeyScope(storageKey, scope); err != nil {
				return status.Error(codes.InvalidArgument, "S3 attachment reference is outside its scope")
			}
			continue
		}
		content, ok := attachment.GetPayload().(*common.Attachment_Content)
		if !ok {
			continue
		}
		metadata, err := s.storage.Upload(ctx, scope, attachment.Name, attachment.MimeType, bytes.NewReader(content.Content))
		if err != nil {
			s.logger.Error("failed to upload attachment before NATS publish", "run_id", scope.RunID, "test_id", scope.TestID, "error", err)
			return status.Error(codes.Unavailable, "attachment storage unavailable")
		}
		if metadata == nil {
			s.logger.Error("S3 upload returned no attachment metadata", "run_id", scope.RunID, "test_id", scope.TestID)
			return status.Error(codes.Unavailable, "attachment storage unavailable")
		}
		attachment.Payload = &common.Attachment_Uri{Uri: storage.S3ReferenceURIWithMetadata(storage.S3AttachmentReference{
			StorageKey: metadata.StorageKey,
			Size:       metadata.Size,
		})}
	}
	return nil
}

type stepMetadataAttachment struct {
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	MimeType    string `json:"mime_type"`
	Body        string `json:"body"`
	Encoding    string `json:"encoding"`
	URI         string `json:"uri"`
}

func (s *EventServer) prepareStepMetadataAttachments(ctx context.Context, metadata map[string]string, scope storage.AttachmentScope) error {
	if s.storage == nil || s.storage.Name() != "s3" {
		return nil
	}
	for _, key := range []string{"attachments", "attachments_json", "step.attachments", "pw:attachments"} {
		raw := metadata[key]
		if raw == "" {
			continue
		}

		isArray := strings.HasPrefix(strings.TrimSpace(raw), "[")
		var attachments []stepMetadataAttachment
		if isArray {
			if err := json.Unmarshal([]byte(raw), &attachments); err != nil {
				return status.Error(codes.InvalidArgument, "invalid step attachment metadata")
			}
		} else {
			var attachment stepMetadataAttachment
			if err := json.Unmarshal([]byte(raw), &attachment); err != nil {
				return status.Error(codes.InvalidArgument, "invalid step attachment metadata")
			}
			attachments = []stepMetadataAttachment{attachment}
		}

		changed := false
		for i := range attachments {
			attachment := &attachments[i]
			if attachment.Body == "" {
				continue
			}
			content := []byte(attachment.Body)
			if attachment.Encoding == "base64" {
				decoded, err := base64.StdEncoding.DecodeString(attachment.Body)
				if err != nil {
					return status.Error(codes.InvalidArgument, "invalid base64 step attachment")
				}
				content = decoded
			}
			mimeType := attachment.MimeType
			if mimeType == "" {
				mimeType = attachment.ContentType
			}
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			uploaded, err := s.storage.Upload(ctx, scope, attachment.Name, mimeType, bytes.NewReader(content))
			if err != nil {
				s.logger.Error("failed to upload step attachment before NATS publish", "run_id", scope.RunID, "test_id", scope.TestID, "step_id", scope.StepID, "error", err)
				return status.Error(codes.Unavailable, "attachment storage unavailable")
			}
			if uploaded == nil {
				s.logger.Error("S3 upload returned no step attachment metadata", "run_id", scope.RunID, "test_id", scope.TestID, "step_id", scope.StepID)
				return status.Error(codes.Unavailable, "attachment storage unavailable")
			}
			attachment.Body = ""
			attachment.Encoding = ""
			attachment.URI = storage.S3ReferenceURIWithMetadata(storage.S3AttachmentReference{
				StorageKey: uploaded.StorageKey,
				Size:       uploaded.Size,
			})
			changed = true
		}
		if changed {
			var encoded []byte
			var err error
			if isArray {
				encoded, err = json.Marshal(attachments)
			} else {
				encoded, err = json.Marshal(attachments[0])
			}
			if err != nil {
				return status.Error(codes.Internal, "failed to encode step attachment metadata")
			}
			metadata[key] = string(encoded)
		}
	}
	return nil
}

func (s *EventServer) ReportStdError(ctx context.Context, in *events.StdErrorEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.TestId == "" {
		return nil, status.Error(codes.InvalidArgument, "test_id is required")
	}
	s.logger.Debug("stderr", "test_id", in.TestId, "length", len(in.Message))

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeStdError, in); err != nil {
			s.logger.Error("publish to NATS failed", "test_id", in.TestId, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Stderr received"}, nil
}

func (s *EventServer) ReportStdOutput(ctx context.Context, in *events.StdOutputEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.TestId == "" {
		return nil, status.Error(codes.InvalidArgument, "test_id is required")
	}
	s.logger.Debug("stdout", "test_id", in.TestId, "length", len(in.Message))

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeStdOutput, in); err != nil {
			s.logger.Error("publish to NATS failed", "test_id", in.TestId, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Stdout received"}, nil
}

func (s *EventServer) ReportRunEnd(ctx context.Context, in *events.TestRunEndEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.RunId == "" {
		return nil, status.Error(codes.InvalidArgument, "run_id is required")
	}
	s.logger.Info("run end", "run_id", in.RunId, "status", in.FinalStatus)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeRunEnd, in); err != nil {
			s.logger.Error("publish to NATS failed", "run_id", in.RunId, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Run end received"}, nil
}

func (s *EventServer) Heartbeat(ctx context.Context, in *events.HeartbeatEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.SourceId == "" {
		return nil, status.Error(codes.InvalidArgument, "source_id is required")
	}
	s.logger.Debug("heartbeat", "source_id", in.SourceId, "timestamp", in.Timestamp)

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeHeartbeat, in); err != nil {
			s.logger.Error("publish to NATS failed", "source_id", in.SourceId, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Heartbeat received"}, nil
}

func (s *EventServer) ReportRunStart(ctx context.Context, in *events.ReportRunStartEventRequest) (*observer.AckResponse, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	if in.RunId == "" {
		return nil, status.Error(codes.InvalidArgument, "run_id is required")
	}
	if len(in.TestSuites) == 0 {
		return nil, status.Error(codes.InvalidArgument, "test_suites is required")
	}
	s.logger.Info("map test run", "run_id", in.RunId, "suite_count", len(in.TestSuites))

	// Publish to NATS if publisher is configured
	if s.publisher != nil {
		if err := s.publisher.Publish(ctx, eventmodel.EventTypeRunStart, in); err != nil {
			s.logger.Error("publish to NATS failed", "run_id", in.RunId, "error", err)
			return nil, status.Error(codes.Internal, "failed to publish event")
		}
	}

	return &observer.AckResponse{Success: true, Message: "Map test run received"}, nil
}

// NewGRPCServer creates an unauthenticated gRPC server for local mode.
func NewGRPCServer(logger *slog.Logger) *grpc.Server {
	return newGRPCServer(logger, "")
}

// NewAuthenticatedGRPCServer creates a gRPC server that requires a shared
// bearer key for non-health, non-reflection RPCs.
func NewAuthenticatedGRPCServer(logger *slog.Logger, key string) (*grpc.Server, error) {
	if !validIngestionAuthKey(key) {
		return nil, errors.New("ingestion auth key must be at least 32 printable, non-whitespace bytes")
	}
	return newGRPCServer(logger, key), nil
}

func validIngestionAuthKey(key string) bool {
	if len(key) < 32 || strings.TrimSpace(key) != key || len(strings.Fields(key)) != 1 {
		return false
	}
	for _, char := range key {
		if char < 0x21 || char > 0x7e {
			return false
		}
	}
	return true
}

func newGRPCServer(logger *slog.Logger, key string) *grpc.Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}
	// Order: recovery (outermost) → logging → metrics → auth → handler. The
	// metrics interceptor defers RequestFinished, so a panic that recovery
	// catches still balances the in-flight gauge.
	unaryInterceptors := []grpc.UnaryServerInterceptor{
		recoveryInterceptor(logger),
		loggingInterceptor(logger),
		metricsInterceptor(),
	}
	streamInterceptors := []grpc.StreamServerInterceptor{}
	if key != "" {
		unaryInterceptors = append(unaryInterceptors, ingestionAuthUnaryInterceptor(key))
		streamInterceptors = append(streamInterceptors, ingestionAuthStreamInterceptor(key))
	}
	return grpc.NewServer(
		grpc.MaxRecvMsgSize(maxGRPCRecvMsgSize),
		grpc.ChainUnaryInterceptor(unaryInterceptors...),
		grpc.ChainStreamInterceptor(streamInterceptors...),
	)
}

func ingestionAuthUnaryInterceptor(key string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !requiresIngestionAuth(info.FullMethod) || hasValidBearerKey(ctx, key) {
			return handler(ctx, req)
		}
		return nil, status.Error(codes.Unauthenticated, "valid bearer token required")
	}
}

func ingestionAuthStreamInterceptor(key string) grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !requiresIngestionAuth(info.FullMethod) || hasValidBearerKey(stream.Context(), key) {
			return handler(srv, stream)
		}
		return status.Error(codes.Unauthenticated, "valid bearer token required")
	}
}

func requiresIngestionAuth(fullMethod string) bool {
	return !strings.HasPrefix(fullMethod, "/grpc.health.v1.Health/") &&
		!strings.HasPrefix(fullMethod, "/grpc.reflection.v1.ServerReflection/") &&
		!strings.HasPrefix(fullMethod, "/grpc.reflection.v1alpha.ServerReflection/")
}

func hasValidBearerKey(ctx context.Context, key string) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	values := md.Get("authorization")
	if len(values) != 1 {
		return false
	}
	parts := strings.Fields(values[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || len(parts[1]) != len(key) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(parts[1]), []byte(key)) == 1
}

// recoveryInterceptor catches panics in gRPC handlers and returns Internal error.
func recoveryInterceptor(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp interface{}, err error) {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("panic in grpc handler",
					"method", info.FullMethod,
					"panic", r,
					"stack", string(debug.Stack()))
				err = status.Errorf(codes.Internal, "internal server error")
			}
		}()
		return handler(ctx, req)
	}
}

// metricsInterceptor tracks the in-flight event RPCs in
// observer_ingestion_inflight_requests. Health and reflection calls are not
// counted. Publish timing and results are recorded by the publisher.
func metricsInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		if !requiresIngestionAuth(info.FullMethod) {
			return handler(ctx, req)
		}
		m := telemetry.Ingestion()
		m.RequestStarted()
		defer m.RequestFinished()
		return handler(ctx, req)
	}
}

// loggingInterceptor logs all gRPC calls with duration and status.
func loggingInterceptor(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		duration := time.Since(start)

		code := codes.OK
		if err != nil {
			code = status.Code(err)
		}

		peer, _ := peer.FromContext(ctx)
		level := slog.LevelDebug
		if err != nil {
			level = slog.LevelWarn
		}
		logger.Log(ctx, level, "grpc call",
			"method", info.FullMethod,
			"duration_ms", duration.Milliseconds(),
			"status", code.String(),
			"peer", peer.Addr.String())

		return resp, err
	}
}

// RegisterServices registers the gRPC services without database or publisher.
// Kept for backward compatibility with ingestion service. Reflection is opt-in.
func RegisterServices(s *grpc.Server, logger *slog.Logger, _ interface{}) *EventServer {
	srv := New(logger)
	observer.RegisterTestEventCollectorServer(s, srv)

	// Register health service
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(s, healthServer)

	return srv
}

// RegisterReflection enables gRPC reflection for explicitly configured
// development environments. Do not enable it on publicly exposed services.
func RegisterReflection(s *grpc.Server) {
	reflection.Register(s)
}

// RegisterServicesWithPublisher registers the gRPC services with NATS publisher support.
func RegisterServicesWithPublisher(s *grpc.Server, logger *slog.Logger, _ interface{}, pub *publisher.NATSPublisher) *EventServer {
	srv := NewWithPublisher(logger, pub)
	observer.RegisterTestEventCollectorServer(s, srv)

	// Register health service
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(s, healthServer)

	return srv
}

func RegisterServicesWithPublisherAndStorage(s *grpc.Server, logger *slog.Logger, pub *publisher.NATSPublisher, driver storage.Driver) *EventServer {
	srv := NewWithPublisherAndStorage(logger, pub, driver)
	observer.RegisterTestEventCollectorServer(s, srv)

	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(s, healthServer)

	return srv
}
