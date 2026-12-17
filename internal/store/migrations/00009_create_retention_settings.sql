-- +goose Up
-- Report retention, set per org (GET/PUT /api/v0/retention, `cinc-collector
-- retention`). An org with no row keeps everything, as before this table
-- existed. 0 means "no limit" for every count and age. The ranges and the
-- raw_messages values are checked in Go (internal/retention), not by CHECK
-- constraints: SereneDB can't change a constraint in place, so widening a
-- range later would mean recreating the table.
--
-- The last_prune_* columns record the pruner's latest pass over the org,
-- whichever replica (or `cinc-collector retention prune`) ran it.
CREATE TABLE retention_settings (
    org                                   TEXT PRIMARY KEY,
    converge_keep_per_node                INT NOT NULL DEFAULT 0,
    converge_max_age_days                 INT NOT NULL DEFAULT 0,
    converge_raw_messages                 TEXT NOT NULL DEFAULT 'all',
    compliance_keep_per_node              INT NOT NULL DEFAULT 0,
    compliance_max_age_days               INT NOT NULL DEFAULT 0,
    updated_at                            TIMESTAMPTZ,
    updated_by                            TEXT,
    last_prune_at                         TIMESTAMPTZ,
    last_prune_converge_runs_deleted      BIGINT NOT NULL DEFAULT 0,
    last_prune_compliance_reports_deleted BIGINT NOT NULL DEFAULT 0,
    last_prune_raw_messages_cleared       BIGINT NOT NULL DEFAULT 0,
    last_prune_error                      TEXT
);

-- raw_messages "latest" and "none" keep a run but drop its raw message.
ALTER TABLE converge_runs ALTER COLUMN raw_message DROP NOT NULL;

-- retention:admin is a new permission. Every key that could administer keys
-- gains it, so the keys made from the admin preset before it existed (such
-- as cinc-dashboard's) can manage retention with no manual step. It's added
-- at the end of the list, which is where auth.Grants.Normalize puts it.
--
-- In SereneDB, a json_array_elements element must be read as `e.value`: the
-- bare alias `e` is a record there, and `e ->> 'permission'` is silently
-- NULL rather than an error.
UPDATE tokens
   SET grants = (left(rtrim(grants::text), -1) || ',{"permission":"retention:admin"}]')::json
 WHERE EXISTS (SELECT 1 FROM json_array_elements(tokens.grants) e WHERE e.value ->> 'permission' = 'keys:admin')
   AND NOT EXISTS (SELECT 1 FROM json_array_elements(tokens.grants) e WHERE e.value ->> 'permission' = 'retention:admin');

-- +goose Down
UPDATE tokens
   SET grants = COALESCE(
         (SELECT json_agg(e.value) FROM json_array_elements(tokens.grants) e
           WHERE e.value ->> 'permission' <> 'retention:admin'),
         '[]'::json)
 WHERE EXISTS (SELECT 1 FROM json_array_elements(tokens.grants) e WHERE e.value ->> 'permission' = 'retention:admin');

-- The column is NOT NULL again, so a run whose raw message was dropped gets
-- an empty object.
UPDATE converge_runs SET raw_message = '{}' WHERE raw_message IS NULL;
ALTER TABLE converge_runs ALTER COLUMN raw_message SET NOT NULL;

DROP TABLE retention_settings;
