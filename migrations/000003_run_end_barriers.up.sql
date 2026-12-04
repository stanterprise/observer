BEGIN;

-- One barrier per (run, execution): run.end is finalized only after the run.end marker of every
-- partition has been handled. There is deliberately no foreign key to runs: the markers may be
-- handled before run.start created the run row (the finalize creates the placeholder).
CREATE TABLE IF NOT EXISTS run_end_barriers (
    run_id              TEXT        NOT NULL,
    execution_id        TEXT        NOT NULL,
    partitions_expected INTEGER     NOT NULL CHECK (partitions_expected > 0),
    first_marker_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    payload             JSONB       NOT NULL,
    finalized_at        TIMESTAMPTZ,
    partial             BOOLEAN     NOT NULL DEFAULT FALSE,
    PRIMARY KEY (run_id, execution_id)
);

CREATE TABLE IF NOT EXISTS run_end_barrier_arrivals (
    run_id       TEXT        NOT NULL,
    execution_id TEXT        NOT NULL,
    partition    INTEGER     NOT NULL CHECK (partition >= 0),
    arrived_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, execution_id, partition),
    FOREIGN KEY (run_id, execution_id) REFERENCES run_end_barriers (run_id, execution_id) ON DELETE CASCADE
);

-- The sweeper scans only the barriers that are still open, oldest first.
CREATE INDEX IF NOT EXISTS idx_run_end_barriers_open ON run_end_barriers (first_marker_at) WHERE finalized_at IS NULL;

COMMIT;
