BEGIN;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM runs
        WHERE jsonb_typeof(CASE WHEN metadata ? 'MARKER' THEN metadata->'MARKER'
                               ELSE metadata->'marker' END) NOT IN ('string', 'null')
    ) THEN
        RAISE EXCEPTION 'Non-string historical Marker payloads require explicit remediation before migration';
    END IF;
END;
$$;

CREATE TABLE IF NOT EXISTS run_markers (
    id BIGSERIAL PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    key TEXT COLLATE "C" NOT NULL CHECK (key <> ''),
    value TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_run_markers_run_id ON run_markers (run_id);
CREATE INDEX IF NOT EXISTS idx_run_markers_pair_digest ON run_markers (md5(key), md5(value));

-- Digests narrow lookups only. Exact identity remains the complete text pair.
CREATE OR REPLACE FUNCTION guard_run_marker_insert() RETURNS trigger AS $$
BEGIN
    -- A no-op write also forces stale repeatable-read snapshots to retry.
    UPDATE runs SET id = id WHERE id = NEW.run_id;
    IF EXISTS (
        SELECT 1 FROM run_markers
        WHERE run_id = NEW.run_id
          AND md5(key) = md5(NEW.key) AND md5(value) = md5(NEW.value)
          AND key = NEW.key COLLATE "C" AND value = NEW.value COLLATE "C"
    ) THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER run_marker_insert_guard BEFORE INSERT ON run_markers
FOR EACH ROW EXECUTE FUNCTION guard_run_marker_insert();

CREATE OR REPLACE FUNCTION reject_run_marker_update() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'Marker associations are immutable; remove and add instead';
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER run_marker_update_guard BEFORE UPDATE ON run_markers
FOR EACH ROW EXECUTE FUNCTION reject_run_marker_update();

INSERT INTO run_markers (run_id, key, value)
SELECT id, literal, '' FROM (
    SELECT id, CASE WHEN metadata ? 'MARKER' THEN metadata->>'MARKER'
                    ELSE metadata->>'marker' END AS literal
    FROM runs
) historical
WHERE literal IS NOT NULL AND literal !~ '^[[:space:]]*$';

COMMIT;
