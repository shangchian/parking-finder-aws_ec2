CREATE EXTENSION IF NOT EXISTS postgis;
CREATE TABLE IF NOT EXISTS spot_status_history (
  id      bigserial PRIMARY KEY,
  sid     text NOT NULL,
  status  text NOT NULL CHECK (status in ('vacant','occupied')),
  ts      timestamptz NOT NULL,
  geom    geometry(Point, 4326),
  battery integer,
  payload jsonb
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_spot_ts ON spot_status_history (sid, ts);
CREATE INDEX IF NOT EXISTS ix_spot_ts_desc ON spot_status_history (sid, ts DESC);
