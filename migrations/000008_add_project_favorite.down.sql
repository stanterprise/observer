BEGIN;

DROP INDEX IF EXISTS idx_projects_favorite;
ALTER TABLE projects DROP COLUMN IF EXISTS favorite;

COMMIT;
