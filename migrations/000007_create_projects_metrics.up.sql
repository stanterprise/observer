BEGIN;

-- Organizational hierarchy. Nesting never implies metric inheritance or run ownership.
CREATE TABLE IF NOT EXISTS projects (
    id          TEXT PRIMARY KEY,
    parent_id   TEXT REFERENCES projects (id) ON DELETE RESTRICT,
    name        TEXT NOT NULL,
    description TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT projects_not_own_parent CHECK (parent_id IS NULL OR parent_id <> id)
);

CREATE INDEX IF NOT EXISTS idx_projects_parent ON projects (parent_id, name, id);

-- A Metric binds one predefined calculation type to one reusable saved Filter.
CREATE TABLE IF NOT EXISTS metrics (
    id                   TEXT PRIMARY KEY,
    project_id           TEXT NOT NULL REFERENCES projects (id) ON DELETE RESTRICT,
    filter_id            TEXT NOT NULL REFERENCES saved_filters (id) ON DELETE RESTRICT,
    type                 TEXT NOT NULL,
    name                 TEXT NOT NULL,
    description          TEXT,
    calculation_revision INTEGER NOT NULL DEFAULT 1 CHECK (calculation_revision > 0),
    sort_order           INTEGER NOT NULL DEFAULT 0,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_metrics_project ON metrics (project_id, sort_order, id);
CREATE INDEX IF NOT EXISTS idx_metrics_filter ON metrics (filter_id);

-- Immutable, append-only threshold policy versions.
CREATE TABLE IF NOT EXISTS metric_threshold_versions (
    id             TEXT PRIMARY KEY,
    metric_id      TEXT NOT NULL REFERENCES metrics (id) ON DELETE CASCADE,
    sequence       INTEGER NOT NULL CHECK (sequence > 0),
    effective_from TIMESTAMPTZ NOT NULL,
    disabled       BOOLEAN NOT NULL DEFAULT false,
    direction      TEXT,
    cutoff_a       DOUBLE PRECISION,
    cutoff_b       DOUBLE PRECISION,
    cutoff_c       DOUBLE PRECISION,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT metric_threshold_versions_sequence UNIQUE (metric_id, sequence),
    CONSTRAINT metric_threshold_versions_shape CHECK (
        (disabled AND direction IS NULL AND cutoff_a IS NULL AND cutoff_b IS NULL AND cutoff_c IS NULL)
        OR (NOT disabled AND direction IN ('higher', 'lower')
            AND cutoff_a IS NOT NULL AND cutoff_b IS NOT NULL AND cutoff_c IS NOT NULL)
    )
);

-- Disposable derived results written only by Query. Safe to truncate at any time.
CREATE TABLE IF NOT EXISTS metric_results (
    cache_key        TEXT PRIMARY KEY,
    metric_id        TEXT NOT NULL REFERENCES metrics (id) ON DELETE CASCADE,
    identity         JSONB NOT NULL,
    payload          JSONB NOT NULL,
    calculated_at    TIMESTAMPTZ NOT NULL,
    fresh_until      TIMESTAMPTZ NOT NULL,
    usable_until     TIMESTAMPTZ NOT NULL,
    last_accessed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_metric_results_usable_until ON metric_results (usable_until);
CREATE INDEX IF NOT EXISTS idx_metric_results_metric ON metric_results (metric_id, last_accessed_at DESC);

COMMIT;
