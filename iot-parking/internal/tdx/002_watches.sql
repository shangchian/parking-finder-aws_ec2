CREATE TABLE tdx_tainan_watches (
    id uuid PRIMARY KEY,
    owner bytea NOT NULL,
    spot_id text NOT NULL,
    expires_at timestamptz NOT NULL,
    closed boolean NOT NULL DEFAULT false,
    vacant_until timestamptz,
    event_id uuid UNIQUE,
    event_until timestamptz,
    event_state text
);
CREATE UNIQUE INDEX tdx_tainan_active_owner ON tdx_tainan_watches(owner) WHERE NOT closed;
CREATE INDEX tdx_tainan_candidate ON tdx_tainan_map_v1 USING gist ((point::geography))
WHERE layer = 'spot' AND record->>'reason' = 'vacant';
