package postgres

// CanonicalTestStatusSQL returns a scalar SQL expression with the read-path status of the logical
// test row aliased test (a tests row). It is the SQL twin of hydrateTestFromAttempts: the attempt
// execution with the latest activity is selected (ties keep the execution with the lowest attempt
// index, then the lowest execution ID), and its attempts are aggregated with Observer's outcome
// rules. A test without attempts keeps its stored status. Metrics use it so that aggregate outcomes
// agree with the run detail views; it is PostgreSQL-only.
func CanonicalTestStatusSQL(test string) string {
	attempts := "test_attempts ca WHERE ca.run_id = " + test + ".run_id AND ca.test_id = " + test + ".id"
	latestExecution := "(SELECT ce.execution_id FROM test_attempts ce WHERE ce.run_id = " + test + ".run_id AND ce.test_id = " + test + ".id" +
		" GROUP BY ce.execution_id" +
		` ORDER BY max(COALESCE(ce.updated_at, ce.finished_at, ce.started_at, ce.created_at)) DESC NULLS LAST, min(ce.attempt_index), ce.execution_id COLLATE "C" LIMIT 1)`
	selected := "(SELECT ca.status, ca.outcome, ca.created_at, ca.attempt_index FROM " + attempts +
		" AND ca.execution_id = " + latestExecution + ")"
	return "(CASE WHEN EXISTS (SELECT 1 FROM " + attempts + ") THEN " + sqlAttemptAggregate(selected) +
		" ELSE COALESCE(" + test + ".status, '') END)"
}
