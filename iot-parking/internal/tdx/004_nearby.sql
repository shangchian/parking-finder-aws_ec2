-- NULL before a qualifying occupancy episode; -infinity while the area is empty.
ALTER TABLE tdx_tainan_watches ADD COLUMN nearby_until timestamptz;
ALTER TABLE tdx_push_outbox ADD COLUMN nearby_available boolean NOT NULL DEFAULT false;
