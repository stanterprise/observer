BEGIN;

-- OQL completion walks distinct marker keys and values in byte order. Prefixes keep
-- index entries below the btree size limit even for unbounded marker text.
CREATE INDEX IF NOT EXISTS idx_run_markers_key_value_prefix
    ON run_markers (substr(key, 1, 256), substr(value, 1, 256));
CREATE INDEX IF NOT EXISTS idx_run_markers_basic_key_prefix
    ON run_markers (substr(key, 1, 256)) WHERE value = '';

COMMIT;
