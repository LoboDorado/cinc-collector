-- +goose Up
-- Keys gain explicit permissions (auth.Grants, as JSON), an optional
-- expiry, a description, and a record of who created them. JSON rather than
-- a grants table keeps authentication to one row read, and SereneDB's
-- array-type support is unconfirmed (see 00002_create_nodes.sql).
ALTER TABLE tokens ADD COLUMN grants JSON NOT NULL DEFAULT '[]';
ALTER TABLE tokens ADD COLUMN expires_at TIMESTAMPTZ;
ALTER TABLE tokens ADD COLUMN description TEXT;
ALTER TABLE tokens ADD COLUMN created_by TEXT;

-- Every key that already exists keeps exactly what it could do before
-- permissions existed: ingest, read everything, and upload or delete any
-- profile. It does not gain the two new admin permissions. Narrow each one
-- to what it needs afterwards with `cinc-collector token update`.
UPDATE tokens SET grants = '[{"permission":"reports:write"},{"permission":"reports:read"},{"permission":"profiles:read"},{"permission":"profiles:write","namespaces":["*"]},{"permission":"profiles:delete","namespaces":["*"]}]';

-- +goose Down
ALTER TABLE tokens DROP COLUMN created_by;
ALTER TABLE tokens DROP COLUMN description;
ALTER TABLE tokens DROP COLUMN expires_at;
ALTER TABLE tokens DROP COLUMN grants;
