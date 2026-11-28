package tdx

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const internalBundle = "com.realtime.spot.finder.internal"

func (a watchAPI) device(ctx context.Context, r *http.Request, owner []byte) (any, int, error) {
	var body struct {
		Platform, Bundle, Token string
		Revision                int64
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.Bundle != internalBundle || (body.Platform != "android" && body.Platform != "ios") || body.Revision < 1 {
		return nil, 400, nil
	}
	var token *string
	if r.Method == http.MethodPut {
		if len(body.Token) < 16 || len(body.Token) > 2048 || strings.ContainsAny(body.Token, " \r\n\t") {
			return nil, 400, nil
		}
		token = &body.Token
	}
	var changed bool
	err := a.pool.QueryRow(ctx, `UPDATE tdx_push_devices SET
 consent=CASE WHEN $3::text IS NULL THEN NULL ELSE COALESCE(consent,gen_random_uuid()) END,
 token=$3, revision=$4 WHERE owner=$1 AND platform=$2 AND
 (revision<$4 OR (revision=$4 AND token IS NOT DISTINCT FROM $3)) RETURNING true`, owner, body.Platform, token, body.Revision).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		if r.Method == http.MethodDelete {
			var paired bool
			if err := a.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM tdx_push_devices WHERE owner=$1)", owner).Scan(&paired); err != nil {
				return nil, 0, err
			}
			if !paired {
				return nil, 204, nil
			}
		}
		return nil, 403, nil
	}
	var pgerr *pgconn.PgError
	if errors.As(err, &pgerr) && pgerr.Code == "23505" {
		return nil, 409, nil
	}
	return nil, 204, err
}

// Pair only through the operator's local process. The fingerprint displayed by
// the phone is a hash of its installation credential, never a bearer token.
func PairPush(ctx context.Context, pool *pgxpool.Pool, platform, fingerprint string) error {
	owner, err := hex.DecodeString(fingerprint)
	if err != nil || len(owner) != 32 {
		return errors.New("invalid installation fingerprint")
	}
	if platform == "revoke" {
		_, err = pool.Exec(ctx, "DELETE FROM tdx_push_devices WHERE owner=$1", owner)
		return err
	}
	if platform != "ios" && platform != "android" {
		return errors.New("expected ios, android or revoke")
	}
	tag, err := pool.Exec(ctx, `INSERT INTO tdx_push_devices(owner,platform) VALUES($1,$2) ON CONFLICT(owner) DO UPDATE SET platform=excluded.platform WHERE tdx_push_devices.platform=excluded.platform`, owner, platform)
	if err == nil && tag.RowsAffected() == 0 {
		return errors.New("fingerprint paired to another platform")
	}
	return err
}

type pushJob struct {
	NearbyAvailable bool      `json:"nearbyAvailable,omitempty"`
	EventID         string    `json:"eventId"`
	Lease           string    `json:"lease"`
	Token           string    `json:"token"`
	Platform        string    `json:"platform"`
	Revision        int64     `json:"revision"`
	Until           time.Time `json:"until"`
	LeaseUntil      time.Time `json:"leaseUntil"`
}

const deliverable = ` FROM tdx_push_outbox q JOIN tdx_tainan_watches w ON w.id=q.watch_id AND w.event_id=q.event_id
 JOIN tdx_tainan_map_v1 m ON m.id=w.spot_id JOIN tdx_push_devices d ON d.owner=w.owner AND d.consent=q.consent
 WHERE NOT q.done AND q.expires_at>$1 AND NOT w.closed AND w.expires_at>$1
 AND (NOT q.nearby_available OR w.nearby_until>$1)
 AND w.event_state='occupied' AND w.event_until>$1 AND (m.record->>'validUntil')::timestamptz>$1
 AND m.record->>'trustedUnavailable'='true' AND m.record->>'reason' IN ('occupied','reserved')
`

func claimPush(ctx context.Context, pool *pgxpool.Pool, now time.Time) (*pushJob, error) {
	var j pushJob
	err := pool.QueryRow(ctx, `WITH next AS (
 SELECT q.event_id,d.token,d.platform,d.revision,
 LEAST(q.expires_at,w.expires_at,w.event_until,(m.record->>'validUntil')::timestamptz) AS deadline
`+deliverable+` AND q.attempt_after<=$1
 ORDER BY q.attempt_after,q.event_id LIMIT 1 FOR UPDATE OF q SKIP LOCKED)
 UPDATE tdx_push_outbox q SET lease=gen_random_uuid(),attempt_after=$1::timestamptz+interval '30 seconds'
 FROM next n WHERE n.event_id=q.event_id RETURNING q.event_id::text,q.lease::text,n.token,n.platform,n.revision,n.deadline`, now).Scan(&j.EventID, &j.Lease, &j.Token, &j.Platform, &j.Revision, &j.Until)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &j, err
}

// Confirm immediately before network I/O. A resumed/expired lease cannot
// release a token for an event that was cancelled, reassigned or delivered.
func confirmPush(ctx context.Context, pool *pgxpool.Pool, j *pushJob, now time.Time) (*pushJob, error) {
	var current pushJob
	err := pool.QueryRow(ctx, `SELECT q.event_id::text,q.lease::text,d.token,d.platform,d.revision,q.nearby_available,
 LEAST(q.expires_at,w.event_until,w.expires_at,(m.record->>'validUntil')::timestamptz),q.attempt_after`+deliverable+`
 AND q.event_id=$2 AND q.lease=$3 AND q.attempt_after>$1 AND d.revision=$4`, now, j.EventID, j.Lease, j.Revision).Scan(&current.EventID, &current.Lease, &current.Token, &current.Platform, &current.Revision, &current.NearbyAvailable, &current.Until, &current.LeaseUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &current, err
}
func finishPush(ctx context.Context, pool *pgxpool.Pool, j *pushJob, status string, now time.Time, retrySeconds int) error {
	if j == nil {
		return errors.New("no claimed delivery")
	}
	if status != "sent" && status != "invalid" && status != "retry" && status != "expired" {
		return errors.New("invalid disposition")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var consent string
	err = tx.QueryRow(ctx, `UPDATE tdx_push_outbox SET done=$3,lease=NULL,attempt_after=$4
 WHERE event_id=$1 AND lease=$2 AND NOT done RETURNING consent::text`, j.EventID, j.Lease, status != "retry", now.Add(time.Duration(max(15, min(retrySeconds, 86400)))*time.Second)).Scan(&consent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status == "invalid" {
		var tag pgconn.CommandTag
		tag, err = tx.Exec(ctx, `UPDATE tdx_push_devices SET token=NULL,consent=NULL WHERE token=$1 AND revision=$2 AND consent=$3`, j.Token, j.Revision, consent)
		if err == nil && tag.RowsAffected() == 0 {
			// A token rotated while the provider was rejecting the old address.
			_, err = tx.Exec(ctx, `UPDATE tdx_push_outbox SET done=false,attempt_after=$2 WHERE event_id=$1 AND EXISTS(SELECT 1 FROM tdx_push_devices WHERE consent=$3 AND token IS NOT NULL)`, j.EventID, now, consent)
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Only available through local Docker exec. One claim and one ACK per exchange.
// stdout is a private pipe to the host sender and may contain a delivery token.
func PushChannel(ctx context.Context, pool *pgxpool.Pool, input io.Reader, output io.Writer) error {
	dec := json.NewDecoder(input)
	enc := json.NewEncoder(output)
	for {
		var command string
		if err := dec.Decode(&command); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil || command != "claim" {
			return errors.New("expected claim")
		}
		j, err := claimPush(ctx, pool, time.Now())
		if err != nil {
			return err
		}
		var event *string
		if j != nil {
			event = &j.EventID
		}
		if err = enc.Encode(event); err != nil {
			return err
		}
		if j == nil {
			continue
		}
		if err = dec.Decode(&command); err != nil || command != "confirm" {
			return errors.New("expected confirmation")
		}
		verified, err := confirmPush(ctx, pool, j, time.Now())
		if err != nil {
			return err
		}
		if err = enc.Encode(verified); err != nil {
			return err
		}
		if verified == nil {
			continue
		}
		var receipt struct {
			Status       string
			RetrySeconds int
		}
		if err = dec.Decode(&receipt); err != nil {
			return err
		}
		if err = finishPush(ctx, pool, j, receipt.Status, time.Now(), receipt.RetrySeconds); err != nil {
			return fmt.Errorf("delivery receipt failed")
		}
		if err = enc.Encode("ok"); err != nil {
			return err
		}
	}
}
