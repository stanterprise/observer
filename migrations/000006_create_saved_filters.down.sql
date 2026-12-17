BEGIN;

DROP INDEX IF EXISTS idx_saved_filters_created_at;
DROP TABLE IF EXISTS saved_filters;

COMMIT;
