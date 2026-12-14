package partition

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"

	"github.com/nats-io/nats.go/jetstream"
)

// MismatchError reports that a stream is already in use with a different
// partition count than this process is configured for. Changing the count
// reroutes keys to other partitions, so it needs a drained stream and all
// services restarted together; running on regardless would break per-test
// ordering. Functions return it as *MismatchError; errors.As matches both
// *MismatchError and MismatchError targets.
type MismatchError struct {
	Stream string
	Have   int // partition count recorded on the stream
	Want   int // partition count this process is configured for
}

func (e MismatchError) Error() string {
	return fmt.Sprintf("stream %q is partitioned %d ways (%s=%d) but this service is configured for %d partitions; "+
		"changing the partition count requires draining the stream and restarting all services together",
		e.Stream, e.Have, StreamMetaPartitions, e.Have, e.Want)
}

// As lets errors.As match a MismatchError target as well as a *MismatchError
// one, whichever form is in the error chain.
func (e MismatchError) As(target any) bool {
	switch t := target.(type) {
	case *MismatchError:
		*t = e
		return true
	case **MismatchError:
		*t = &e
		return true
	}
	return false
}

// StreamPartitions returns the partition count recorded in the metadata of
// stream. ok is false when the stream has no such metadata (it has not been
// claimed yet). It fails for a stream that does not exist (the error wraps
// jetstream.ErrStreamNotFound) and for a recorded value that is not an
// integer in [1, MaxPartitions].
func StreamPartitions(ctx context.Context, js jetstream.JetStream, stream string) (n int, ok bool, err error) {
	if js == nil {
		return 0, false, errors.New("partition: nil JetStream")
	}
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return 0, false, fmt.Errorf("get stream %q: %w", stream, err)
	}
	return partitionsOf(stream, s.CachedInfo())
}

func partitionsOf(stream string, info *jetstream.StreamInfo) (int, bool, error) {
	if info == nil {
		return 0, false, fmt.Errorf("stream %q: no stream info", stream)
	}
	v, present := info.Config.Metadata[StreamMetaPartitions]
	if !present {
		return 0, false, nil
	}
	n, err := strconv.ParseUint(v, 10, 31)
	if err != nil || n < 1 || n > MaxPartitions {
		return 0, false, fmt.Errorf("stream %q: invalid %s metadata %q, want an integer in [1, %d]",
			stream, StreamMetaPartitions, v, MaxPartitions)
	}
	return int(n), true, nil
}

// EnsureStreamPartitions makes sure stream is used with the given number of
// partitions, failing fast when another count is already recorded. It is meant
// to run at startup of every service that publishes or consumes the stream.
//
//   - Metadata absent: observer.partitions is set with the stream's full
//     current configuration, so nothing else changes, and read back to confirm
//     it was stored. Concurrent callers that record the same count succeed.
//   - Metadata equal: nothing is changed.
//   - Metadata different: a *MismatchError is returned.
//   - Stream missing: the error wraps jetstream.ErrStreamNotFound.
//
// partitions must be in [1, MaxPartitions]. Stream configuration has no
// compare-and-swap, so two services that start on an unclaimed stream at the
// same instant with different counts may both pass; the next start of either
// one fails. The update also resubmits the configuration read a moment earlier
// and would overwrite a change an operator made in between.
func EnsureStreamPartitions(ctx context.Context, js jetstream.JetStream, stream string, partitions int) error {
	if partitions < 1 || partitions > MaxPartitions {
		return fmt.Errorf("partition count %d out of range [1, %d]", partitions, MaxPartitions)
	}
	if js == nil {
		return errors.New("partition: nil JetStream")
	}
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return fmt.Errorf("get stream %q: %w", stream, err)
	}
	info := s.CachedInfo()
	have, ok, err := partitionsOf(stream, info)
	if err != nil {
		return err
	}
	if ok {
		return checkCount(stream, have, partitions)
	}

	cfg := info.Config
	cfg.Metadata = maps.Clone(cfg.Metadata)
	if cfg.Metadata == nil {
		cfg.Metadata = make(map[string]string, 1)
	}
	cfg.Metadata[StreamMetaPartitions] = strconv.Itoa(partitions)
	if _, err := js.UpdateStream(ctx, cfg); err != nil {
		// Another service may have recorded its count between our read and
		// the update; if it is the same count there is nothing left to do.
		if have, ok, rerr := StreamPartitions(ctx, js, stream); rerr == nil && ok {
			return checkCount(stream, have, partitions)
		}
		return fmt.Errorf("record %s on stream %q: %w", StreamMetaPartitions, stream, err)
	}

	have, ok, err = StreamPartitions(ctx, js, stream)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("stream %q: %s was not stored; JetStream metadata needs nats-server 2.10 or newer",
			stream, StreamMetaPartitions)
	}
	return checkCount(stream, have, partitions)
}

func checkCount(stream string, have, want int) error {
	if have != want {
		return &MismatchError{Stream: stream, Have: have, Want: want}
	}
	return nil
}
