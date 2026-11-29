BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM run_markers WHERE value <> '')
       OR EXISTS (SELECT 1 FROM run_markers GROUP BY run_id HAVING count(*) > 1) THEN
        RAISE EXCEPTION 'Cannot downgrade multiple or structured Markers without data loss; restore a backup or explicitly remediate collections first';
    END IF;
END;
$$;

UPDATE runs SET metadata = COALESCE(metadata, '{}'::jsonb) - 'MARKER' - 'marker';
UPDATE runs SET metadata = jsonb_set(metadata, '{MARKER}', to_jsonb(run_markers.key))
FROM run_markers WHERE runs.id = run_markers.run_id;

DROP TABLE IF EXISTS run_markers;
DROP FUNCTION IF EXISTS guard_run_marker_insert();
DROP FUNCTION IF EXISTS reject_run_marker_update();

COMMIT;
