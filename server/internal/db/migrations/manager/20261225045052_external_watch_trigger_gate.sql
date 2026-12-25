-- Add optional zero-idle trigger gate (run_if) and wake delay (delay_seconds) to assistant_external_watches.
-- Existing rows default to NULL run_if and 0 delay_seconds so existing watch rules stay unchanged and N-1 compatible.
ALTER TABLE assistant_external_watches
    -- opaque: optional ExternalWatchRunIf JSON object validated by externalbindingadapt.WatchInput before every write; kept without a DDL CHECK on this existing table for N-1 expand-only compatibility
    ADD COLUMN IF NOT EXISTS run_if jsonb,
    ADD COLUMN IF NOT EXISTS delay_seconds integer NOT NULL DEFAULT 0;
