package tdx

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"net/http"
	"time"
)

type externalWatch struct {
	watch
	Version int64 `json:"version"`
}
type watchReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readExternal(ctx context.Context, db watchReader, id string, owner []byte, now time.Time) (any, int, error) {
	var w externalWatch
	var closed bool
	err := db.QueryRow(ctx, `SELECT w.id::text,w.spot_id,w.expires_at,w.closed,e.version FROM tdx_tainan_watches w JOIN tdx_external_watches e ON w.id=e.watch_id WHERE w.id=$1 AND w.owner=$2`, id, owner).Scan(&w.ID, &w.SpotID, &w.ExpiresAt, &closed, &w.Version)
	if err != nil {
		return nil, 0, err
	}
	if closed || !now.Before(w.ExpiresAt) {
		return nil, 410, nil
	}
	return w, 200, nil
}
func (a watchAPI) externalState(ctx context.Context, r *http.Request, owner []byte) (any, int, error) {
	return readExternal(ctx, a.pool, r.PathValue("id"), owner, a.now())
}
func (a watchAPI) extendExternal(ctx context.Context, r *http.Request, owner []byte) (any, int, error) {
	var input struct {
		Version  int64
		ActionID string
	}
	if json.NewDecoder(r.Body).Decode(&input) != nil || input.Version < 1 || !uuidText.MatchString(input.ActionID) {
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
	id := r.PathValue("id")
	result, status, err := readExternal(ctx, tx, id, owner, a.now())
	if err != nil || status != 200 {
		return nil, status, err
	}
	w := result.(externalWatch)
	var replay bool
	err = tx.QueryRow(ctx, "SELECT coalesce(last_action=$2,false) FROM tdx_external_watches WHERE watch_id=$1", id, input.ActionID).Scan(&replay)
	if err != nil {
		return nil, 0, err
	}
	if replay {
		return w, 200, nil
	}
	if w.Version != input.Version {
		return nil, 409, nil
	}
	w.ExpiresAt = w.ExpiresAt.Add(time.Hour)
	w.Version++
	if _, err = tx.Exec(ctx, "UPDATE tdx_tainan_watches SET expires_at=$2 WHERE id=$1", id, w.ExpiresAt); err != nil {
		return nil, 0, err
	}
	if _, err = tx.Exec(ctx, "UPDATE tdx_external_watches SET version=$2,last_action=$3 WHERE watch_id=$1", id, w.Version, input.ActionID); err != nil {
		return nil, 0, err
	}
	return w, 200, tx.Commit(ctx)
}
