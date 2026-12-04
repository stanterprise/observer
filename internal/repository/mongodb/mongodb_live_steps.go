package mongodb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// ErrInvalidArgument marks a call that can never succeed (missing run, test or
// step id, ordinal out of range). It is permanent, so callers can acknowledge
// the event instead of retrying it.
var ErrInvalidArgument = errors.New("invalid live step argument")

var errLiveStepsNotConfigured = errors.New("live steps collection is not configured")

// LiveStepKey identifies the live step buffer of one test attempt. Steps never
// depend on test.begin having been processed: the attempt is part of the
// buffer key, so any step event can be written on its own.
type LiveStepKey struct {
	RunID        string
	ExecutionID  string
	TestID       string
	AttemptIndex int32
}

// BufferKey returns the "b" value shared by every step document of the test
// attempt: "<run>:execution:<exec>:<test>:a<attempt>" ("<run>:<test>:a<attempt>"
// when there is no execution id), with '.' and '$' in the test id escaped like
// the legacy buffer key.
func (k LiveStepKey) BufferKey() string {
	return liveStepBufferID(k.RunID, k.ExecutionID, k.TestID) + ":a" + strconv.FormatInt(int64(k.AttemptIndex), 10)
}

func (k LiveStepKey) validate() error {
	if k.RunID == "" {
		return fmt.Errorf("%w: runID is required", ErrInvalidArgument)
	}
	if k.TestID == "" {
		return fmt.Errorf("%w: testID is required", ErrInvalidArgument)
	}
	return nil
}

// LiveStepEnd is the payload of a step.end event. Empty fields are ignored, so
// they never erase data written by the begin half.
type LiveStepEnd struct {
	StepID string

	// ParentStepID is an optional hint, only used when step.end arrives before
	// step.begin and therefore creates the document. The begin event always
	// determines the parent of a begun step.
	ParentStepID string

	Status      string
	Metadata    map[string]interface{}
	Error       string
	Errors      []string
	Duration    *int64
	Attachments []map[string]interface{}
}

// liveStepUpdate is a ready-to-send upsert of one step document.
type liveStepUpdate struct {
	filter bson.D
	update bson.D
}

func liveStepDocID(bufferKey, stepID string) string {
	return bufferKey + "#" + stepID
}

func liveStepOrdinal(ordinal uint64) (int64, error) {
	if ordinal > math.MaxInt64 {
		return 0, fmt.Errorf("%w: ordinal %d exceeds int64", ErrInvalidArgument, ordinal)
	}
	return int64(ordinal), nil
}

// metadataEntries converts a metadata map to the stored [{k,v}] list, sorted by
// key so the stored value is deterministic.
func metadataEntries(metadata map[string]interface{}) []m.LiveStepMetaEntry {
	keys := make([]string, 0, len(metadata))
	for key := range metadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	entries := make([]m.LiveStepMetaEntry, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, m.LiveStepMetaEntry{Key: key, Value: metadata[key]})
	}
	return entries
}

func appendNonEmpty(doc bson.D, key, value string) bson.D {
	if value == "" {
		return doc
	}
	return append(doc, bson.E{Key: key, Value: value})
}

// buildLiveStepBeginUpdate builds the step.begin upsert:
//
//	{$set: begin fields + ua + ttl_at, $min: {o}, $setOnInsert: {b, sid, ca}}
//
// Empty begin fields are not written, so a repeated or late begin never erases
// data and the result does not depend on the order events are applied in.
func buildLiveStepBeginUpdate(bufferKey string, step *m.StepDocument, ordinal int64, now, ttlAt time.Time) liveStepUpdate {
	set := make(bson.D, 0, 18)
	set = append(set,
		bson.E{Key: "bs", Value: true},
		bson.E{Key: "p", Value: step.ParentStepID},
		bson.E{Key: "ua", Value: now},
		bson.E{Key: "ttl_at", Value: ttlAt},
	)
	set = appendNonEmpty(set, "ti", step.Title)
	set = appendNonEmpty(set, "ds", step.Description)
	if step.StartTime != nil {
		set = append(set, bson.E{Key: "st", Value: *step.StartTime})
	}
	set = appendNonEmpty(set, "ty", step.Type)
	set = appendNonEmpty(set, "w", step.WorkerIndex)
	set = appendNonEmpty(set, "cat", step.Category)
	set = appendNonEmpty(set, "loc", step.Location)
	if len(step.Tags) > 0 {
		set = append(set, bson.E{Key: "tg", Value: step.Tags})
	}
	set = appendNonEmpty(set, "bst", step.Status)
	if len(step.Metadata) > 0 {
		set = append(set, bson.E{Key: "bmd", Value: metadataEntries(step.Metadata)})
	}
	set = appendNonEmpty(set, "berr", step.Error)
	if len(step.Errors) > 0 {
		set = append(set, bson.E{Key: "berrs", Value: step.Errors})
	}
	if len(step.Attachments) > 0 {
		set = append(set, bson.E{Key: "batt", Value: step.Attachments})
	}
	if step.Duration != nil {
		set = append(set, bson.E{Key: "bdur", Value: *step.Duration})
	}

	return liveStepUpdate{
		filter: bson.D{{Key: "_id", Value: liveStepDocID(bufferKey, step.ID)}},
		update: bson.D{
			{Key: "$set", Value: set},
			{Key: "$min", Value: bson.D{{Key: "o", Value: ordinal}}},
			{Key: "$setOnInsert", Value: bson.D{
				{Key: "b", Value: bufferKey},
				{Key: "sid", Value: step.ID},
				{Key: "ca", Value: now},
			}},
		},
	}
}

// buildLiveStepEndUpdate builds the step.end upsert, the same shape as the
// begin upsert but writing the end half of the document.
func buildLiveStepEndUpdate(bufferKey string, end LiveStepEnd, ordinal int64, now, ttlAt time.Time) liveStepUpdate {
	set := make(bson.D, 0, 10)
	set = append(set,
		bson.E{Key: "es", Value: true},
		bson.E{Key: "ua", Value: now},
		bson.E{Key: "ttl_at", Value: ttlAt},
	)
	set = appendNonEmpty(set, "est", end.Status)
	if len(end.Metadata) > 0 {
		set = append(set, bson.E{Key: "emd", Value: metadataEntries(end.Metadata)})
	}
	set = appendNonEmpty(set, "eerr", end.Error)
	if len(end.Errors) > 0 {
		set = append(set, bson.E{Key: "eerrs", Value: end.Errors})
	}
	if len(end.Attachments) > 0 {
		set = append(set, bson.E{Key: "eatt", Value: end.Attachments})
	}
	if end.Duration != nil {
		set = append(set, bson.E{Key: "dur", Value: *end.Duration})
	}

	onInsert := bson.D{
		{Key: "b", Value: bufferKey},
		{Key: "sid", Value: end.StepID},
		{Key: "ca", Value: now},
	}
	if end.ParentStepID != "" && end.ParentStepID != end.StepID {
		onInsert = append(onInsert, bson.E{Key: "p", Value: end.ParentStepID})
	}

	return liveStepUpdate{
		filter: bson.D{{Key: "_id", Value: liveStepDocID(bufferKey, end.StepID)}},
		update: bson.D{
			{Key: "$set", Value: set},
			{Key: "$min", Value: bson.D{{Key: "o", Value: ordinal}}},
			{Key: "$setOnInsert", Value: onInsert},
		},
	}
}

// UpsertLiveStepBegin records a step.begin event in the live_steps collection
// with one O(1) upsert of the step's own document.
//
// The write is idempotent (redelivery is a no-op) and order-insensitive (it
// yields the same document whether it is applied before or after the matching
// step.end). ordinal must be the JetStream stream sequence of the message: it
// is stable across redelivery, and $min keeps the smallest, so siblings are
// flushed in begin order. step is not modified.
func (r *MongoRepository) UpsertLiveStepBegin(ctx context.Context, key LiveStepKey, step *m.StepDocument, ordinal uint64) error {
	if err := key.validate(); err != nil {
		return err
	}
	if step == nil || step.ID == "" {
		return fmt.Errorf("%w: step id is required", ErrInvalidArgument)
	}
	o, err := liveStepOrdinal(ordinal)
	if err != nil {
		return err
	}
	if r.steps == nil {
		return errLiveStepsNotConfigured
	}

	now := r.now()
	update := buildLiveStepBeginUpdate(key.BufferKey(), step, o, now, now.Add(r.opts.StepBufferTTL))
	if err := r.upsertLiveStep(ctx, update); err != nil {
		return fmt.Errorf("upsert live step begin: %w", err)
	}
	return nil
}

// UpsertLiveStepEnd records a step.end event in the live_steps collection with
// one O(1) upsert. It has the same idempotency, ordering and ordinal contract as
// UpsertLiveStepBegin; an end that arrives first creates the document and the
// begin completes it later.
func (r *MongoRepository) UpsertLiveStepEnd(ctx context.Context, key LiveStepKey, end LiveStepEnd, ordinal uint64) error {
	if err := key.validate(); err != nil {
		return err
	}
	if end.StepID == "" {
		return fmt.Errorf("%w: step id is required", ErrInvalidArgument)
	}
	o, err := liveStepOrdinal(ordinal)
	if err != nil {
		return err
	}
	if r.steps == nil {
		return errLiveStepsNotConfigured
	}

	now := r.now()
	update := buildLiveStepEndUpdate(key.BufferKey(), end, o, now, now.Add(r.opts.StepBufferTTL))
	if err := r.upsertLiveStep(ctx, update); err != nil {
		return fmt.Errorf("upsert live step end: %w", err)
	}
	return nil
}

// upsertLiveStep applies the upsert, retrying once on a duplicate-key error:
// two concurrent upserts of the same _id can race on insert, and the loser
// succeeds as a plain update.
func (r *MongoRepository) upsertLiveStep(ctx context.Context, update liveStepUpdate) error {
	opts := options.Update().SetUpsert(true)
	_, err := r.steps.UpdateOne(ctx, update.filter, update.update, opts)
	if err != nil && mongo.IsDuplicateKeyError(err) {
		_, err = r.steps.UpdateOne(ctx, update.filter, update.update, opts)
	}
	return err
}

// RefreshLiveStepsTTL pushes the expiry of every step document of the test
// attempt out to now+TTL, so a long-running test does not lose its early steps
// to the TTL index while later steps keep arriving. It is meant to be called
// freely (for example on every step event): it is rate-limited per test
// attempt to one real refresh per TTL/3, and the first call for a test in this
// process (a new test, or a takeover from another processor) always refreshes.
// Deadlines are only ever extended. A failed refresh is not remembered, so the
// next call retries it.
func (r *MongoRepository) RefreshLiveStepsTTL(ctx context.Context, key LiveStepKey) error {
	if err := key.validate(); err != nil {
		return err
	}
	if r.steps == nil {
		return errLiveStepsNotConfigured
	}

	bufferKey := key.BufferKey()
	now := r.now()
	if !r.refresh.allow(bufferKey, now) {
		return nil
	}

	_, err := r.steps.UpdateMany(ctx,
		bson.D{{Key: "b", Value: bufferKey}},
		bson.D{{Key: "$max", Value: bson.D{{Key: "ttl_at", Value: now.Add(r.opts.StepBufferTTL)}}}},
	)
	if err != nil {
		r.refresh.forget(bufferKey)
		return fmt.Errorf("refresh live steps ttl: %w", err)
	}
	return nil
}

// DeleteLiveSteps removes the test attempt's step documents (and, while the
// legacy buffer is draining, its legacy live_step_buffers document). Callers
// delete only after the steps were committed to the relational store; the TTL
// index is the backstop for buffers that are never deleted. Deleting nothing is
// not an error.
func (r *MongoRepository) DeleteLiveSteps(ctx context.Context, key LiveStepKey) error {
	if err := key.validate(); err != nil {
		return err
	}
	if r.steps == nil {
		return errLiveStepsNotConfigured
	}

	bufferKey := key.BufferKey()
	defer r.refresh.forget(bufferKey)

	legacyDone := make(chan error, 1)
	go func() {
		legacyDone <- r.deleteLegacyBuffer(ctx, key)
	}()

	_, err := r.steps.DeleteMany(ctx, bson.D{{Key: "b", Value: bufferKey}})
	legacyErr := <-legacyDone
	if err != nil {
		return fmt.Errorf("delete live steps: %w", err)
	}
	return legacyErr
}

func (r *MongoRepository) deleteLegacyBuffer(ctx context.Context, key LiveStepKey) error {
	if r.collection == nil {
		return nil
	}
	_, err := r.collection.DeleteOne(ctx, bson.D{
		{Key: "_id", Value: liveStepBufferID(key.RunID, key.ExecutionID, key.TestID)},
		{Key: "attempt_index", Value: key.AttemptIndex},
	})
	if err != nil {
		return fmt.Errorf("delete legacy live step buffer: %w", err)
	}
	return nil
}

// HeavyFlushWaiters reports how many LoadLiveSteps calls are currently blocked
// on the heavy-flush gate. It is meant for a telemetry gauge.
func (r *MongoRepository) HeavyFlushWaiters() int { return r.gate.waiting() }

// HeavyFlushActive reports how many heavy flushes currently hold a gate slot,
// that is, hold a large decoded step tree in memory.
func (r *MongoRepository) HeavyFlushActive() int { return r.gate.holders() }
