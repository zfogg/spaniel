-- Index lint_warnings(trace_id) so per-trace lint deduplication
-- (InsertMissingTraceLints) uses an ART index scan instead of scanning the
-- entire lint_warnings table.
CREATE INDEX IF NOT EXISTS idx_lint_warnings_trace_id ON lint_warnings(trace_id);
