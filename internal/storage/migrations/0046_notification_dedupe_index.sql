-- DuckDB's ART scan planner uses single-column indexes. Replace the
-- composite (dedupe_key, created_at DESC) index with a single-column index on
-- dedupe_key so WHERE dedupe_key IN (...) lookups avoid full table scans.
DROP INDEX IF EXISTS idx_notification_records_dedupe;
CREATE INDEX IF NOT EXISTS idx_notification_records_dedupe_key ON notification_records(dedupe_key);
