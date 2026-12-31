BEGIN;

DROP INDEX IF EXISTS idx_run_stats_canonical_pending;
ALTER TABLE run_stats
    DROP COLUMN IF EXISTS canonical_finished_at,
    DROP COLUMN IF EXISTS canonical_timedout,
    DROP COLUMN IF EXISTS canonical_broken,
    DROP COLUMN IF EXISTS canonical_failed,
    DROP COLUMN IF EXISTS canonical_flaky,
    DROP COLUMN IF EXISTS canonical_passed,
    DROP COLUMN IF EXISTS canonical_executed;

COMMIT;
