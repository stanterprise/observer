package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// appendFailureSQL and appendErrorSQL append one document to the failures / errors array of an
// attempt in ONE statement (see buildAppendDocumentSQL).
//
// Parameters: run id, test reference (the event's test id), execution id, attempt index, document
// (JSON), now.
var (
	appendFailureSQL = buildAppendDocumentSQL("failures")
	appendErrorSQL   = buildAppendDocumentSQL("errors")
)

// buildAppendDocumentSQL builds the statement that resolves the test (by external id or id, like
// the earlier resolveInternalTestID), finds the attempt by (execution, attempt index), appends the
// document to the given jsonb array column of the attempt unless an equal document is already
// there, and touches updated_at of the attempt and the test. Lock order: tests, then attempts.
//
// Idempotency: a redelivered event produces the same document, so a document already present is
// not appended again. "Same" means jsonb-equal, or, for documents that carry a timestamp, equal
// apart from the attachments (the attachment metadata of a redelivery is not stable: external
// uploads get new keys and upload times).
//
// The statement returns one row (test_found, attempt_found) so that the caller can tell "test not
// found" from "attempt not found"; when the attempt is missing nothing is modified.
func buildAppendDocumentSQL(column string) string {
	existing := "(CASE WHEN jsonb_typeof(a." + column + ") = 'array' THEN a." + column + " ELSE '[]'::jsonb END)"
	return `WITH d AS (
  SELECT ?::text AS run_id, ?::text AS test_ref, ?::text AS execution_id, ?::int AS attempt_index,
         ?::jsonb AS doc, ?::timestamptz AS now_at
), tgt AS (
  SELECT t.id FROM tests t, d
   WHERE t.run_id = d.run_id AND (t.external_test_id = d.test_ref OR t.id = d.test_ref)
   ORDER BY t.id LIMIT 1
), att AS (
  SELECT a.id FROM test_attempts a, d, tgt
   WHERE a.run_id = d.run_id AND a.test_id = tgt.id AND a.execution_id = d.execution_id
     AND a.attempt_index = d.attempt_index
), touch_test AS (
  UPDATE tests t SET updated_at = GREATEST(t.updated_at, d.now_at)
    FROM d, tgt
   WHERE t.run_id = d.run_id AND t.id = tgt.id AND EXISTS (SELECT 1 FROM att)
  RETURNING 1 AS ok
), upd AS (
  UPDATE test_attempts a SET
    ` + column + ` = (CASE WHEN EXISTS (
        SELECT 1 FROM jsonb_array_elements(` + existing + `) AS e(doc)
         WHERE e.doc = d.doc
            OR (d.doc -> 'timestamp' IS NOT NULL AND jsonb_typeof(e.doc) = 'object'
                AND (e.doc - 'attachments') = (d.doc - 'attachments')))
      THEN ` + existing + `
      ELSE ` + existing + ` || jsonb_build_array(d.doc) END),
    updated_at = GREATEST(a.updated_at, d.now_at)
    FROM d, att, (SELECT count(*) AS n FROM touch_test) after_test
   WHERE a.id = att.id
  RETURNING 1 AS ok
)
SELECT (SELECT count(*) FROM tgt) AS test_found, (SELECT count(*) FROM att) AS attempt_found`
}

// appendAttemptDocument runs one of the append statements for a failure or error document.
func (r *PostgresRepository) appendAttemptDocument(ctx context.Context, statement, runID, executionID, testID string, attemptIndex int32, doc interface{}) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshal attempt document: %w", err)
	}

	var found struct {
		TestFound    int64
		AttemptFound int64
	}
	if err := r.db.WithContext(ctx).
		Raw(statement, runID, testID, executionID, attemptIndex, string(raw), time.Now()).
		Scan(&found).Error; err != nil {
		return fmt.Errorf("append attempt document: %w", err)
	}
	if found.TestFound == 0 {
		return fmt.Errorf("test not found: runID=%s, testID=%s", runID, testID)
	}
	if found.AttemptFound == 0 {
		return fmt.Errorf("test attempt not found: runID=%s, executionID=%s, testID=%s, attemptIndex=%d", runID, executionID, testID, attemptIndex)
	}
	return nil
}
