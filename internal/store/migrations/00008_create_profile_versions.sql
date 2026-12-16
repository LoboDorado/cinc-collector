-- +goose Up
-- Profiles become <namespace>/<name>, each with its versions. This replaces
-- `profiles`, whose UNIQUE (org, name, version) had no namespace in it:
-- SereneDB can't alter a constraint, so the table is recreated and its rows
-- copied over. `metadata` holds the profile's inspec.yml as JSON; title,
-- summary and maintainer are copied out of it for listing.
CREATE TABLE profile_versions (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org              TEXT NOT NULL,
    namespace        TEXT NOT NULL,
    name             TEXT NOT NULL,
    version          TEXT NOT NULL,
    title            TEXT,
    summary          TEXT,
    maintainer       TEXT,
    sha256           TEXT NOT NULL,
    storage_key      TEXT NOT NULL,
    size_bytes       BIGINT NOT NULL,
    metadata         JSON NOT NULL DEFAULT '{}',
    uploaded_by      UUID REFERENCES tokens(id),
    uploaded_by_user TEXT,
    uploaded_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org, namespace, name, version)
);

-- Profiles uploaded before namespaces existed go into a "default"
-- namespace, created for each org that has any. Their tarballs stay where
-- they are: storage_key is copied as is.
INSERT INTO namespaces (org, name, description, created_by)
SELECT DISTINCT org, 'default', 'Profiles uploaded before namespaces existed', 'migration 00008'
  FROM profiles;

INSERT INTO profile_versions (
    id, org, namespace, name, version, title, summary, sha256,
    storage_key, size_bytes, metadata, uploaded_by, uploaded_at
)
SELECT id, org, 'default', name, version, title, summary, sha256,
       storage_key, size_bytes, metadata, uploaded_by, uploaded_at
  FROM profiles;

DROP TABLE profiles;

-- +goose Down
CREATE TABLE profiles (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    org          TEXT NOT NULL,
    name         TEXT NOT NULL,
    version      TEXT NOT NULL,
    title        TEXT,
    summary      TEXT,
    owner        TEXT,
    sha256       TEXT NOT NULL,
    storage_key  TEXT NOT NULL,
    size_bytes   BIGINT NOT NULL,
    metadata     JSON NOT NULL DEFAULT '{}',
    uploaded_by  UUID REFERENCES tokens(id),
    uploaded_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (org, name, version)
);
-- Only the default namespace's versions fit the old shape without
-- colliding; anything else is dropped with profile_versions.
INSERT INTO profiles (
    id, org, name, version, title, summary, owner, sha256,
    storage_key, size_bytes, metadata, uploaded_by, uploaded_at
)
SELECT id, org, name, version, title, summary, namespace, sha256,
       storage_key, size_bytes, metadata, uploaded_by, uploaded_at
  FROM profile_versions
 WHERE namespace = 'default';
DROP TABLE profile_versions;
DELETE FROM namespaces WHERE name = 'default' AND created_by = 'migration 00008';
