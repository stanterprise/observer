BEGIN;

-- Shared (not per-user) favorite flag; the Dashboard shows favorite projects.
ALTER TABLE projects ADD COLUMN IF NOT EXISTS favorite BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_projects_favorite ON projects (name, id) WHERE favorite;

COMMIT;
