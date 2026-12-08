-- Slice-scoped Releases (tagged version notes, prerelease/draft flags) and
-- downloadable binary/archive Release Assets stored in ObjectStore.

CREATE TABLE IF NOT EXISTS releases (
    id text PRIMARY KEY,
    slice_id text NOT NULL,
    account text NOT NULL,
    slice_name text NOT NULL,
    tag_name text NOT NULL,
    commit_id text NOT NULL DEFAULT ''::text,
    title text NOT NULL,
    body text NOT NULL DEFAULT ''::text,
    prerelease boolean NOT NULL DEFAULT false,
    draft boolean NOT NULL DEFAULT false,
    author_subject_id text NOT NULL,
    acting_subject_id text NOT NULL DEFAULT ''::text,
    controller_subject_id text NOT NULL DEFAULT ''::text,
    key_id text NOT NULL DEFAULT ''::text,
    daemon_id text NOT NULL DEFAULT ''::text,
    conversation_id text NOT NULL DEFAULT ''::text,
    published_at timestamp with time zone,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    UNIQUE (slice_id, tag_name)
);

CREATE INDEX IF NOT EXISTS idx_releases_slice_published
    ON releases (slice_id, published_at DESC, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS release_assets (
    id text PRIMARY KEY,
    release_id text NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
    name text NOT NULL,
    content_type text NOT NULL DEFAULT 'application/octet-stream'::text,
    size_bytes bigint NOT NULL DEFAULT 0,
    sha256 text NOT NULL,
    object_key text NOT NULL,
    download_count bigint NOT NULL DEFAULT 0,
    uploaded_by_subject_id text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    UNIQUE (release_id, name)
);

CREATE INDEX IF NOT EXISTS idx_release_assets_release
    ON release_assets (release_id, name ASC);
