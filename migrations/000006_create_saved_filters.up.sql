BEGIN;

CREATE TABLE IF NOT EXISTS saved_filters (
    id         TEXT PRIMARY KEY,
    name       TEXT,
    scope      TEXT NOT NULL,
    oql        TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_saved_filters_created_at ON saved_filters (created_at DESC, id);

COMMIT;
