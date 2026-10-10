-- Preserve last complete sync separately from the latest attempt. Legacy
-- snapshots are unverified until the first successful paginated fetch.
ALTER TABLE sync_state ADD COLUMN snapshot_status TEXT NOT NULL DEFAULT 'unavailable'
    CHECK (snapshot_status IN ('complete', 'partial', 'unavailable'));
ALTER TABLE sync_state ADD COLUMN last_attempt TEXT;
ALTER TABLE sync_state ADD COLUMN sync_error TEXT;
