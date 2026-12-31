BEGIN;

-- Canonical (read-path) test outcome counts maintained by the run_stats recompute, so metrics scale
-- with runs instead of tests. NULL means "not computed yet"; the processor backfills existing rows.
-- canonical_finished_at is the runs.finished_at the counts were computed against (NULL while the
-- run is active), so readers can tell whether the counts reflect the latest finalized run.
ALTER TABLE run_stats
    ADD COLUMN IF NOT EXISTS canonical_executed INTEGER,
    ADD COLUMN IF NOT EXISTS canonical_passed INTEGER,
    ADD COLUMN IF NOT EXISTS canonical_flaky INTEGER,
    ADD COLUMN IF NOT EXISTS canonical_failed INTEGER,
    ADD COLUMN IF NOT EXISTS canonical_broken INTEGER,
    ADD COLUMN IF NOT EXISTS canonical_timedout INTEGER,
    ADD COLUMN IF NOT EXISTS canonical_finished_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_run_stats_canonical_pending ON run_stats (run_id) WHERE canonical_executed IS NULL;

COMMIT;
