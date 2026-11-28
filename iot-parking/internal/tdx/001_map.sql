CREATE TABLE IF NOT EXISTS tdx_tainan_batch_v1 (
    singleton boolean PRIMARY KEY CHECK (singleton),
    versions timestamptz[] NOT NULL
);
CREATE TABLE IF NOT EXISTS tdx_tainan_map_v1 (
    id text PRIMARY KEY,
    layer text NOT NULL CHECK (layer IN ('spot', 'segment')),
    point geometry(Point,4326) NOT NULL,
    record jsonb NOT NULL
);
CREATE INDEX IF NOT EXISTS tdx_tainan_map_point ON tdx_tainan_map_v1 USING gist(point);
