package tdx

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var uuidText = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

type watch struct {
	ID        string    `json:"id"`
	SpotID    string    `json:"spotId"`
	ExpiresAt time.Time `json:"expiresAt"`
}
type recommendation struct {
	WatchID   string    `json:"watchId"`
	EventID   string    `json:"eventId"`
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expiresAt"`
	Candidate *MapItem  `json:"candidate,omitempty"`
	Distance  float64   `json:"distanceMeters"`
}

type watchAPI struct {
	pool *pgxpool.Pool
	now  func() time.Time
}
type watchEndpoint func(context.Context, *http.Request, []byte) (any, int, error)

// Both internal notification transports resolve events created by an import.
func RegisterWatches(mux *http.ServeMux, pool *pgxpool.Pool, now func() time.Time) {
	api := watchAPI{pool, now}
	mux.HandleFunc("PUT /api/v2/push-device", private(api.device))
	mux.HandleFunc("DELETE /api/v2/push-device", private(api.device))
	mux.HandleFunc("POST /api/v2/watches", private(api.create))
	mux.HandleFunc("POST /api/v2/external-watches", private(api.createExternal))
	mux.HandleFunc("GET /api/v2/external-watches/{id}", private(api.externalState))
	mux.HandleFunc("POST /api/v2/external-watches/{id}/extensions", private(api.extendExternal))
	mux.HandleFunc("DELETE /api/v2/watches/{id}", private(api.cancel))
	mux.HandleFunc("GET /api/v2/watches/{id}/notification", private(api.notification))
	mux.HandleFunc("GET /api/v2/reroute-events/{id}", private(api.resolve))
}
func private(f watchEndpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		key, err := base64.RawURLEncoding.DecodeString(token)
		if !ok || err != nil || len(key) != 32 {
			http.Error(w, "installation credential required", 401)
			return
		}
		if id := r.PathValue("id"); id != "" && !uuidText.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		owner := sha256.Sum256(key)
		ctx, done := context.WithTimeout(r.Context(), 5*time.Second)
		defer done()
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		out, status, err := f(ctx, r, owner[:])
		if errors.Is(err, pgx.ErrNoRows) {
			status = 404
		} else if err != nil {
			status = 503
		}
		if status >= 400 {
			http.Error(w, http.StatusText(status), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if out != nil {
			json.NewEncoder(w).Encode(out)
		}
	}
}
func (a watchAPI) create(ctx context.Context, r *http.Request, owner []byte) (any, int, error) {
	return a.createMode(ctx, r, owner, false)
}
func (a watchAPI) createExternal(ctx context.Context, r *http.Request, owner []byte) (any, int, error) {
	return a.createMode(ctx, r, owner, true)
}
func (a watchAPI) createMode(ctx context.Context, r *http.Request, owner []byte, external bool) (any, int, error) {
	var req struct {
		watch
		IssuedAt time.Time `json:"issuedAt"`
		Previous string    `json:"previousId"`
	}
	input := &req.watch
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !uuidText.MatchString(input.ID) || !strings.HasPrefix(input.SpotID, "tdx:TNN:spot:") || len(input.SpotID) > 512 {
		return nil, 400, nil
	}
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(73624611)"); err != nil {
		return nil, 0, err
	}
	now := a.now()
	var existing watch
	var closed, owned bool
	err = tx.QueryRow(ctx, "SELECT id::text,spot_id,expires_at,closed,owner=$2 FROM tdx_tainan_watches WHERE id=$1", input.ID, owner).Scan(&existing.ID, &existing.SpotID, &existing.ExpiresAt, &closed, &owned)
	if err == nil {
		if !owned {
			return nil, 404, nil
		}
		if closed || !now.Before(existing.ExpiresAt) {
			return nil, 410, nil
		}
		if existing.SpotID != input.SpotID {
			return nil, 409, nil
		}
		if external {
			return readExternal(ctx, tx, input.ID, owner, now)
		}
		return existing, 200, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, err
	}
	// An unchanged POST remains expired even after the owner tombstone was collected.
	if external {
		if req.IssuedAt.IsZero() || req.IssuedAt.Before(now.Add(-2*time.Minute)) || req.IssuedAt.After(now.Add(time.Minute)) {
			return nil, 410, nil
		}
		var current string
		err = tx.QueryRow(ctx, "SELECT id::text FROM tdx_tainan_watches WHERE owner=$1 AND NOT closed AND expires_at>$2", owner, now).Scan(&current)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, err
		}
		if current != req.Previous {
			return nil, 409, nil
		}
		input.ExpiresAt = now.Add(time.Hour)
	} else if !input.ExpiresAt.After(now) {
		return nil, 410, nil
	}
	if !external && input.ExpiresAt.After(now.Add(31*time.Minute)) {
		return nil, 400, nil
	}
	var original Row
	if err = tx.QueryRow(ctx, "SELECT record FROM tdx_tainan_map_v1 WHERE id=$1 AND layer='spot'", input.SpotID).Scan(&original); err != nil {
		return nil, 0, err
	}
	if !original.At(now).Eligible {
		return nil, 409, nil
	}
	if _, err = tx.Exec(ctx, "UPDATE tdx_tainan_watches SET closed=true WHERE owner=$1 AND NOT closed", owner); err != nil {
		return nil, 0, err
	}
	item := *input
	if limit := now.Add(30 * time.Minute); !external && limit.Before(item.ExpiresAt) {
		item.ExpiresAt = limit
	}
	_, err = tx.Exec(ctx, "INSERT INTO tdx_tainan_watches(id,owner,spot_id,expires_at,vacant_until) VALUES($1,$2,$3,$4,$5)", item.ID, owner, item.SpotID, item.ExpiresAt, original.ValidUntil)
	if err != nil {
		return nil, 0, err
	}
	if external {
		if _, err = tx.Exec(ctx, "INSERT INTO tdx_external_watches(watch_id) VALUES ($1)", item.ID); err != nil {
			return nil, 0, err
		}
		return externalWatch{item, 1}, 201, tx.Commit(ctx)
	}
	return item, 201, tx.Commit(ctx)
}

func (a watchAPI) cancel(ctx context.Context, r *http.Request, owner []byte) (any, int, error) {
	// Serialize even a cancellation that overtakes its original POST. The
	// tombstone makes a later retry of that same client operation harmless.
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(73624611)"); err != nil {
		return nil, 0, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO tdx_tainan_watches(id,owner,spot_id,expires_at,closed)
 VALUES($1,$2,'',$3,true) ON CONFLICT(id) DO UPDATE SET closed=true WHERE tdx_tainan_watches.owner=excluded.owner`, r.PathValue("id"), owner, a.now())
	if err != nil {
		return nil, 0, err
	}
	if tag.RowsAffected() == 0 {
		return nil, 404, nil
	}
	return nil, 204, tx.Commit(ctx)
}

func (a watchAPI) notification(ctx context.Context, r *http.Request, owner []byte) (any, int, error) {
	var id *string
	var active bool
	err := a.pool.QueryRow(ctx, `SELECT NOT closed AND expires_at>$3,
 CASE WHEN event_until>$3 AND event_state='occupied' AND (m.record->>'validUntil')::timestamptz>$3 THEN event_id::text END
 FROM tdx_tainan_watches w LEFT JOIN tdx_tainan_map_v1 m ON m.id=w.spot_id WHERE w.id=$1 AND owner=$2`, r.PathValue("id"), owner, a.now()).Scan(&active, &id)
	if err != nil {
		return nil, 0, err
	}
	if !active {
		return nil, 410, nil
	}
	return map[string]*string{"eventId": id}, 200, nil
}

func (a watchAPI) resolve(ctx context.Context, r *http.Request, owner []byte) (any, int, error) {
	tx, err := a.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback(ctx)
	now := a.now()
	res := recommendation{EventID: r.PathValue("id")}
	var active bool
	var original Row
	err = tx.QueryRow(ctx, `SELECT w.id::text, NOT closed AND expires_at>$3, event_until,event_state,m.record
 FROM tdx_tainan_watches w JOIN tdx_tainan_map_v1 m ON m.id=w.spot_id
 WHERE w.event_id=$1 AND w.owner=$2 AND (NOT $4 OR EXISTS (
 SELECT 1 FROM tdx_push_outbox q JOIN tdx_push_devices d ON d.owner=w.owner AND d.consent=q.consent
 WHERE q.event_id=w.event_id AND q.watch_id=w.id))`, res.EventID, owner, now, r.URL.Query().Get("source") == "push").Scan(&res.WatchID, &active, &res.ExpiresAt, &res.State, &original)
	if err != nil {
		return nil, 0, err
	}
	if !active || !now.Before(res.ExpiresAt) {
		return nil, 410, nil
	}
	item := original.At(now)
	if item.ValidUntil != nil && item.ValidUntil.After(now) && item.ValidUntil.Before(res.ExpiresAt) {
		res.ExpiresAt = *item.ValidUntil
	}
	if item.Eligible {
		res.State = "original_available"
		return res, 200, nil
	}
	if !original.TrustedUnavailable || res.State != "occupied" || (item.Reason != "occupied" && item.Reason != "reserved") {
		res.State = "unconfirmed"
		return res, 200, nil
	}
	var candidate Row
	err = tx.QueryRow(ctx, `SELECT m.record, ST_Distance(m.point::geography,o.point::geography) AS meters
 FROM tdx_tainan_map_v1 m,tdx_tainan_map_v1 o
 WHERE o.id=$1 AND m.id<>o.id AND m.layer='spot' AND m.record->>'reason'='vacant'
 AND (m.record->>'validUntil')::timestamptz>$2 AND ST_DWithin(m.point::geography,o.point::geography,500)
 ORDER BY meters,m.id LIMIT 1`, original.ID, now).Scan(&candidate, &res.Distance)
	if errors.Is(err, pgx.ErrNoRows) {
		res.State = "no_candidate"
		return res, 200, nil
	}
	if err != nil {
		return nil, 0, err
	}
	best := candidate.At(now)
	res.State = "suggested"
	res.Candidate = &best
	return res, 200, nil
}
