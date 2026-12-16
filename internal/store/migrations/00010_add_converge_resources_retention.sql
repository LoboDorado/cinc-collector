-- +goose Up
-- converge_runs.resources retention: "all" (the default) keeps every
-- resource a run reports; "changed" keeps only those whose status is
-- updated or failed. Checked in Go (internal/retention), not by a CHECK
-- constraint, as for converge_raw_messages.
ALTER TABLE retention_settings ADD COLUMN converge_resources TEXT NOT NULL DEFAULT 'all';

-- Runs the pruner trimmed under converge_resources "changed" in its latest
-- pass over the org.
ALTER TABLE retention_settings ADD COLUMN last_prune_resources_trimmed BIGINT NOT NULL DEFAULT 0;

-- What a run's stored resources hold: 'all' as the run reported them, or
-- 'changed', only the updated and failed ones. Every run stored before this
-- column existed holds all of them, which the default gives it. The pruner
-- trims only runs still marked 'all', which makes trimming idempotent.
ALTER TABLE converge_runs ADD COLUMN resources_kept TEXT NOT NULL DEFAULT 'all';

-- +goose Down
-- Trimmed runs stay trimmed: the resources they dropped are gone.
ALTER TABLE converge_runs DROP COLUMN resources_kept;
ALTER TABLE retention_settings DROP COLUMN last_prune_resources_trimmed;
ALTER TABLE retention_settings DROP COLUMN converge_resources;
