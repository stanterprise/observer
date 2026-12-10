ALTER TABLE test_attempts
    DROP COLUMN IF EXISTS outcome,
    DROP COLUMN IF EXISTS expected_status;
