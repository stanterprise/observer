BEGIN;

DROP INDEX IF EXISTS idx_run_markers_basic_key_prefix;
DROP INDEX IF EXISTS idx_run_markers_key_value_prefix;

COMMIT;
