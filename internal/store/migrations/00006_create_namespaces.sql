-- +goose Up
-- Owner namespaces for InSpec profiles (a profile is <namespace>/<name>, as
-- chef-client's compliance: 'owner/name' syntax names it). Namespaces are
-- created by an admin before anything can be published to them, and keys'
-- profiles:write / profiles:delete grants name the namespaces they cover.
CREATE TABLE namespaces (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org         TEXT NOT NULL,
    name        TEXT NOT NULL,
    description TEXT,
    created_by  TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org, name)
);

-- +goose Down
DROP TABLE namespaces;
