CREATE TABLE tdx_external_watches (
    watch_id uuid PRIMARY KEY REFERENCES tdx_tainan_watches(id) ON DELETE CASCADE,
    version bigint NOT NULL DEFAULT 1,
    last_action uuid
);
