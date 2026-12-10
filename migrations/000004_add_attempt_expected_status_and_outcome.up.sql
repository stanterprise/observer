ALTER TABLE test_attempts
    ADD COLUMN expected_status TEXT NOT NULL DEFAULT '',
    ADD COLUMN outcome TEXT NOT NULL DEFAULT '';
