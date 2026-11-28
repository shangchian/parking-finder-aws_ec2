-- The caller holds the city import lock and has just reconciled these rows.
WITH observations AS (
    SELECT w.id, w.expires_at, w.event_state, w.nearby_until, r.id AS original, r.point,
           r.record->>'reason' AS reason,
           (r.record->>'observedAt')::timestamptz AS observed,
           (r.record->>'validUntil')::timestamptz AS until,
           w.vacant_until, r.record->>'trustedUnavailable' = 'true' AS trusted
    FROM tdx_tainan_watches w JOIN tdx_tainan_map_v1 r ON r.id = w.spot_id
    WHERE NOT w.closed AND w.expires_at > $1
), evidence AS (
    SELECT *, COALESCE(trusted AND reason IN ('occupied','reserved') AND until > $1, false) AS occupied,
           COALESCE(reason = 'vacant' AND until > $1, false) AS vacant
    FROM observations
), episodes AS (
    SELECT *, COALESCE(occupied AND observed < vacant_until AND vacant_until > $1, false) AS newly_occupied
    FROM evidence
), coverage AS MATERIALIZED (
    SELECT e.*, CASE
        WHEN vacant THEN NULL
        WHEN occupied AND (newly_occupied OR nearby_until IS NOT NULL OR event_state = 'occupied')
        THEN COALESCE((
            SELECT max((m.record->>'validUntil')::timestamptz)
            FROM tdx_tainan_map_v1 m
            WHERE m.layer='spot' AND m.record->>'reason'='vacant' AND m.id<>e.original
              AND (m.record->>'validUntil')::timestamptz > $1
              AND ST_DWithin(m.point::geography,e.point::geography,500)
        ), '-infinity'::timestamptz)
        ELSE nearby_until END AS next_until
    FROM episodes e
), transitions AS (
    SELECT *, COALESCE(occupied AND NOT newly_occupied AND nearby_until <= $1 AND next_until > $1, false) AS reopened
    FROM coverage
), changed AS (
UPDATE tdx_tainan_watches w SET
    vacant_until = CASE WHEN t.vacant THEN t.until END,
    nearby_until = t.next_until,
    event_id = CASE WHEN t.newly_occupied OR t.reopened THEN gen_random_uuid() ELSE w.event_id END,
    event_until = CASE WHEN t.newly_occupied OR t.reopened THEN LEAST(t.expires_at, t.until, $1::timestamptz + interval '3 minutes') ELSE w.event_until END,
    event_state = CASE WHEN t.newly_occupied OR t.reopened THEN 'occupied'
                       WHEN t.vacant THEN 'original_available'
                       WHEN t.occupied AND w.event_state = 'occupied' THEN 'occupied'
                       ELSE 'unconfirmed' END
FROM transitions t WHERE t.id = w.id
RETURNING w.id, w.owner, w.event_id, w.event_until, t.newly_occupied, t.reopened
)
INSERT INTO tdx_push_outbox(event_id, watch_id, consent, expires_at, attempt_after, nearby_available)
SELECT c.event_id, c.id, d.consent, c.event_until, $1, c.reopened
FROM changed c JOIN tdx_push_devices d ON d.owner=c.owner
WHERE (c.newly_occupied OR c.reopened) AND d.consent IS NOT NULL AND d.token IS NOT NULL
ON CONFLICT(event_id) DO NOTHING;
