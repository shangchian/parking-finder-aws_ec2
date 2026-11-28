package tdx

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed 001_map.sql
var migration string

//go:embed 002_watches.sql
var watchMigration string

//go:embed 003_push.sql
var pushMigration string

//go:embed 004_nearby.sql
var nearbyMigration string

//go:embed 005_external_watches.sql
var externalMigration string

//go:embed watch_update.sql
var updateWatches string

func reconcile(next Row, old Row) Row {
	if old.ObservedAt == nil {
		return next
	}
	if next.ObservedAt != nil && next.ObservedAt.After(*old.ObservedAt) {
		return next
	}
	if next.ObservedAt == nil || next.ObservedAt.Before(*old.ObservedAt) {
		// Incomplete or regressing evidence revokes eligibility, but retains the
		// last observation watermark so that replay cannot resurrect the vacancy.
		next.ObservedAt = old.ObservedAt
		next.ValidUntil = nil
		next.Reason = "unknown"
		next.Available = nil
		next.Facts = "unconfirmed"
		return next
	}
	if old.Facts != next.Facts || old.Reason == "conflict" {
		next.Reason = "conflict"
		next.Available = nil
	}
	if old.ValidUntil == nil || (next.ValidUntil != nil && old.ValidUntil.Before(*next.ValidUntil)) {
		next.ValidUntil = old.ValidUntil
	}
	return next
}

// Import runs the internal map, watch and push updates in a single transaction.
func Import(ctx context.Context, pool *pgxpool.Pool, s Snapshot, window time.Duration, now time.Time) (int, error) {
	return importSnapshot(ctx, pool, s, window, now, "", true)
}

// ImportMap commits only map rows and their source watermarks.
func ImportMap(ctx context.Context, pool *pgxpool.Pool, s Snapshot, window time.Duration, now time.Time) (int, error) {
	return importSnapshot(ctx, pool, s, window, now, "", false)
}

// ImportMapLayer atomically advances just the selected layer; it never runs
// internal watches and never reconciles the other layer against missing rows.
func ImportMapLayer(ctx context.Context, pool *pgxpool.Pool, part LayerSnapshot, window time.Duration, now time.Time) (int, error) {
	if part.Layer != "spot" && part.Layer != "segment" {
		return 0, fmt.Errorf("invalid map layer %q", part.Layer)
	}
	return importSnapshot(ctx, pool, part.Snapshot, window, now, part.Layer, false)
}

func importSnapshot(ctx context.Context, pool *pgxpool.Pool, s Snapshot, window time.Duration, now time.Time, selected string, withWatches bool) (int, error) {
	data, err := s.rows(selected, window, now)
	if err != nil {
		return 0, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(73624611)"); err != nil {
		return 0, err
	}
	visible, err := storeSnapshot(ctx, tx, s, data, now, selected, withWatches)
	if err != nil {
		return 0, err
	}
	return visible, tx.Commit(ctx)
}

// The caller holds the city import lock. A mirror can apply a contiguous set
// of snapshots and its delivery receipts in the same transaction.
func storeSnapshot(ctx context.Context, tx pgx.Tx, s Snapshot, data []Row, now time.Time, selected string, withWatches bool) (int, error) {
	var installed bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass(current_schema() || '.tdx_tainan_batch_v1') IS NOT NULL").Scan(&installed); err != nil {
		return 0, err
	}
	if !installed {
		if _, err := tx.Exec(ctx, migration); err != nil {
			return 0, err
		}
	}
	var previous []time.Time
	err := tx.QueryRow(ctx, "SELECT versions FROM tdx_tainan_batch_v1 WHERE singleton").Scan(&previous)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	// Keep the four-element array readable by the legacy full importer, even
	// when only one layer has ever published. Zero time precedes any TDX feed.
	versions := make([]time.Time, 4)
	if err == nil {
		if len(previous) != len(versions) {
			return 0, errors.New("invalid Tainan batch watermarks")
		}
		copy(versions, previous)
	}
	for i, feed := range s.feeds() {
		if feed.SourceTime == "" {
			continue
		}
		v := instant(feed.SourceTime)
		// A mirrored spot carries the names associated with its own catalog.
		// A newer, independently delivered segment catalog must not stall it.
		if selected == "spot" && withWatches && i == 2 {
			continue
		}
		if v.Before(versions[i]) {
			return 0, fmt.Errorf("older Tainan snapshot on feed %d", i)
		}
		// Road names accompany spots. Check them against the committed road
		// catalog without advancing the segment layer's version.
		if selected != "spot" || i != 2 {
			versions[i] = *v
		}
	}
	result, err := tx.Query(ctx, "SELECT record FROM tdx_tainan_map_v1 WHERE $1 = '' OR layer = $1", selected)
	if err != nil {
		return 0, err
	}
	old := map[string]Row{}
	for result.Next() {
		var row Row
		if err = result.Scan(&row); err != nil {
			result.Close()
			return 0, err
		}
		old[row.ID] = row
	}
	result.Close()
	if err = result.Err(); err != nil {
		return 0, err
	}
	visible := 0
	for i, row := range data {
		if o, ok := old[row.ID]; ok {
			data[i] = reconcile(row, o)
			delete(old, row.ID)
		}
		if row.Lat != 0 {
			visible++
		}
	}
	for _, row := range old {
		// An ID can vanish during static revisions. Retain its watermark with
		// empty geometry so a later replay cannot turn it into a fresh vacancy.
		cutoff := versions[1]
		if row.Level == "segment" {
			cutoff = versions[3]
		}
		if row.ObservedAt == nil || cutoff.After(*row.ObservedAt) {
			row.ObservedAt = &cutoff
		}
		row.Lng, row.Lat = 0, 0
		row.ValidUntil = nil
		row.Available = nil
		row.Reason = "unlocated"
		row.Facts = "unconfirmed"
		data = append(data, row)
	}
	if _, err = tx.Exec(ctx, "CREATE TEMP TABLE tdx_stage(id text, layer text, lng double precision, lat double precision, record jsonb) ON COMMIT DROP"); err != nil {
		return 0, err
	}
	_, err = tx.CopyFrom(ctx, pgx.Identifier{"tdx_stage"}, []string{"id", "layer", "lng", "lat", "record"}, pgx.CopyFromSlice(len(data), func(i int) ([]any, error) {
		row := data[i]

		js, e := json.Marshal(row)
		return []any{row.ID, row.Level, row.Lng, row.Lat, js}, e
	}))
	if err != nil {
		return 0, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO tdx_tainan_map_v1 AS current(id,layer,point,record)
 SELECT id,layer,CASE WHEN lat=0 THEN ST_GeomFromText('POINT EMPTY',4326)
 ELSE ST_SetSRID(ST_MakePoint(lng,lat),4326) END,record FROM tdx_stage
 ON CONFLICT(id) DO UPDATE SET point=excluded.point,record=excluded.record
 WHERE current.record IS DISTINCT FROM excluded.record`); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO tdx_tainan_batch_v1 VALUES(true,$1) ON CONFLICT(singleton) DO UPDATE SET versions=excluded.versions`, versions); err != nil {
		return 0, err
	}
	if withWatches {
		if err = syncInternalWatches(ctx, tx, now); err != nil {
			return 0, err
		}
	}
	return visible, nil
}

func syncInternalWatches(ctx context.Context, tx pgx.Tx, now time.Time) error {
	var installed bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass(current_schema() || '.tdx_tainan_watches') IS NOT NULL").Scan(&installed); err != nil {
		return err
	}
	if !installed {
		if _, err := tx.Exec(ctx, watchMigration); err != nil {
			return err
		}
	}
	if err := tx.QueryRow(ctx, "SELECT to_regclass(current_schema() || '.tdx_push_devices') IS NOT NULL").Scan(&installed); err != nil {
		return err
	}
	if !installed {
		if _, err := tx.Exec(ctx, pushMigration); err != nil {
			return err
		}
	}
	// Upgrade existing internal installations inside the same city import lock.
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_attribute
 WHERE attrelid='tdx_tainan_watches'::regclass AND attname='nearby_until' AND NOT attisdropped)`).Scan(&installed); err != nil {
		return err
	}
	if !installed {
		if _, err := tx.Exec(ctx, nearbyMigration); err != nil {
			return err
		}
	}
	if err := tx.QueryRow(ctx, "SELECT to_regclass(current_schema() || '.tdx_external_watches') IS NOT NULL").Scan(&installed); err != nil {
		return err
	}
	if !installed {
		if _, err := tx.Exec(ctx, externalMigration); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, updateWatches, now); err != nil {
		return err
	}
	// Keep closed IDs past the retry window, then collect them on city sync.
	if _, err := tx.Exec(ctx, "DELETE FROM tdx_tainan_watches WHERE expires_at < $1::timestamptz - interval '1 day'", now); err != nil {
		return err
	}
	return nil
}

type MapItem struct {
	ID         string     `json:"id"`
	Level      string     `json:"level"`
	SegmentID  string     `json:"segmentId"`
	Name       string     `json:"name"`
	Lat        float64    `json:"lat"`
	Lng        float64    `json:"lng"`
	Reason     string     `json:"reason"`
	Eligible   bool       `json:"eligible"`
	ObservedAt *time.Time `json:"observedAt"`
	ValidUntil *time.Time `json:"validUntil"`
	Available  *int       `json:"available"`
}

func (r Row) At(now time.Time) MapItem {
	reason := r.Reason
	available := r.Available
	if r.ValidUntil == nil {
		if reason != "conflict" {
			reason = "unknown"
		}
		available = nil
	} else if !now.Before(*r.ValidUntil) {
		reason = "expired"
		available = nil
	}
	return MapItem{r.ID, r.Level, r.SegmentID, r.Name, r.Lat, r.Lng, reason, r.Level == "spot" && reason == "vacant", r.ObservedAt, r.ValidUntil, available}
}

type MapResult struct {
	Spots     []MapItem `json:"spots"`
	Segments  []MapItem `json:"segments"`
	Truncated bool      `json:"truncated"`
}

func Query(ctx context.Context, pool *pgxpool.Pool, b Bounds, now time.Time) (MapResult, error) {
	var result = MapResult{Spots: []MapItem{}, Segments: []MapItem{}}
	// One SQL statement uses the same MVCC snapshot for both layers.
	rows, err := pool.Query(ctx, `SELECT r.record FROM (VALUES ('spot',501),('segment',101)) AS l(layer,cap)
 CROSS JOIN LATERAL (SELECT record FROM tdx_tainan_map_v1
 WHERE layer=l.layer AND point && ST_MakeEnvelope($1,$2,$3,$4,4326) ORDER BY id LIMIT l.cap) AS r`, b.West, b.South, b.East, b.North)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var row Row
		if err := rows.Scan(&row); err != nil {
			return result, err
		}
		item := row.At(now)
		if item.Level == "spot" {
			if len(result.Spots) < 500 {
				result.Spots = append(result.Spots, item)
			} else {
				result.Truncated = true
			}
		} else {
			if len(result.Segments) < 100 {
				result.Segments = append(result.Segments, item)
			} else {
				result.Truncated = true
			}
		}
	}
	return result, rows.Err()
}
