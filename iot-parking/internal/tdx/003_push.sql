CREATE TABLE tdx_push_devices (
 owner bytea PRIMARY KEY,
 platform text NOT NULL CHECK (platform IN ('android','ios')),
 token text UNIQUE,
 revision bigint NOT NULL DEFAULT 0,
 consent uuid
);
CREATE TABLE tdx_push_outbox (
 event_id uuid PRIMARY KEY,
 watch_id uuid NOT NULL REFERENCES tdx_tainan_watches(id) ON DELETE CASCADE,
 consent uuid NOT NULL,
 expires_at timestamptz NOT NULL,
 attempt_after timestamptz NOT NULL,
 lease uuid,
 done boolean NOT NULL DEFAULT false
);
CREATE INDEX tdx_push_due ON tdx_push_outbox(attempt_after) WHERE NOT done;
