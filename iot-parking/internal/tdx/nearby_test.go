package tdx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestNearbyReopensDuringJourney(t *testing.T) {
	pool := disposablePostGIS(t)
	ctx := context.Background()
	now := observed
	api := watchAPI{pool, func() time.Time { return now }}
	owner := bytes.Repeat([]byte{7}, 32)
	ingest := func(sec, original, near, second int) {
		t.Helper()
		now = observed.Add(time.Duration(sec) * time.Second)
		s := streetSnapshot(sec, original)
		for i, status := range []int{original, near, second, 2} {
			s.LiveSpots.Items[i].DataCollectTime = now.Format(time.RFC3339)
			s.LiveSpots.Items[i].SpotStatus = integer(status)
		}
		if _, err := Import(ctx, pool, s, time.Minute, now); err != nil {
			t.Fatal(err)
		}
	}
	start := func(id string) {
		t.Helper()
		b, _ := json.Marshal(watch{id, originalID, now.Add(30 * time.Minute)})
		if _, code, err := api.create(ctx, httptest.NewRequest("POST", "/", bytes.NewReader(b)), owner); err != nil || code != 201 {
			t.Fatal(code, err)
		}
	}
	claim := func() *pushJob {
		t.Helper()
		j, err := claimPush(ctx, pool, now)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	send := func(nearby bool) string {
		t.Helper()
		j := claim()
		if j == nil {
			t.Fatal("missing notification")
		}
		current, err := confirmPush(ctx, pool, j, now)
		if err != nil || current == nil || current.NearbyAvailable != nearby {
			t.Fatal("wrong notification kind", err)
		}
		if err = finishPush(ctx, pool, j, "sent", now, 0); err != nil {
			t.Fatal(err)
		}
		return j.EventID
	}
	resolve := func(id string) (recommendation, int, error) {
		t.Helper()
		req := httptest.NewRequest("GET", "/?source=push", nil)
		req.SetPathValue("id", id)
		v, code, err := api.resolve(ctx, req, owner)
		rec, _ := v.(recommendation)
		return rec, code, err
	}

	ingest(0, 2, 1, 1)
	_, err := pool.Exec(ctx, "INSERT INTO tdx_push_devices(owner,platform,token,revision,consent) VALUES($1,'android','fixture',1,gen_random_uuid())", owner)
	if err != nil {
		t.Fatal(err)
	}
	start(firstWatch)
	ingest(5, 1, 1, 1)
	first := send(false)
	if rec, code, err := resolve(first); err != nil || code != 200 || rec.State != "no_candidate" {
		t.Fatal("out-of-radius bay should not be recommended", rec, code, err)
	}
	// The trip outlives the first event. Repeated occupied observations and an
	// unknown original cannot notify, even when a nearby bay becomes vacant.
	for _, sec := range []int{45, 85, 125, 165, 205} {
		ingest(sec, 1, 1, 1)
		if claim() != nil {
			t.Fatal("empty area notified")
		}
	}
	if _, code, _ := resolve(first); code != 410 {
		t.Fatal("first event should have expired", code)
	}
	ingest(208, 255, 2, 1)
	if claim() != nil {
		t.Fatal("unconfirmed original notified")
	}
	ingest(210, 1, 2, 1)
	followup := send(true)
	if followup == first {
		t.Fatal("reused ID")
	}
	ingest(210, 1, 2, 1)
	ingest(211, 1, 2, 1)
	ingest(212, 1, 1, 2)
	if claim() != nil {
		t.Fatal("continuous availability notified twice")
	}
	rec, code, err := resolve(followup)
	if err != nil || code != 200 || rec.Candidate == nil || rec.Candidate.ID != secondID {
		t.Fatal("notification tap must resolve today's nearest candidate", rec, code, err)
	}
	if _, _, err = resolve(first); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("superseded event revived", err)
	}
	ingest(213, 1, 1, 1)
	if rec, _, _ := resolve(followup); rec.State != "no_candidate" {
		t.Fatal(rec)
	}
	ingest(214, 1, 2, 1)
	pending := claim()
	if pending == nil {
		t.Fatal("reopening after losing all candidates was missed")
	}
	ingest(215, 1, 1, 1)
	if got, err := confirmPush(ctx, pool, pending, now); got != nil || err != nil {
		t.Fatal("claimed stale vacancy", err)
	}
	ingest(216, 2, 1, 1)
	ingest(217, 2, 2, 1)
	if claim() != nil {
		t.Fatal("recovered original should end episode")
	}
	ingest(218, 1, 1, 1)
	send(false)
	req := httptest.NewRequest("DELETE", "/", nil)
	req.SetPathValue("id", firstWatch)
	if _, code, err := api.cancel(ctx, req, owner); err != nil || code != 204 {
		t.Fatal(code, err)
	}
	ingest(219, 1, 2, 1)
	if claim() != nil {
		t.Fatal("cancelled trip notified")
	}
	ingest(220, 2, 1, 1)
	start(secondWatch)
	ingest(221, 1, 1, 1)
	send(false)
	ingest(2021, 1, 2, 1)
	if claim() != nil {
		t.Fatal("expired trip notified")
	}
}

// An in-progress watch from the previous schema gets a coverage baseline.
// A later gap can occur between imports when the last nearby observation expires.
func TestNearbyUpgradeAndExpiryBetweenImports(t *testing.T) {
	ctx := context.Background()
	pool := disposablePostGIS(t)
	for _, sql := range []string{migration, watchMigration, pushMigration} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	_, err := pool.Exec(ctx, `INSERT INTO tdx_tainan_watches
 (id,owner,spot_id,event_id,event_state,event_until,expires_at)
 VALUES ($1,'x',$2,$3,'occupied',$4,$5)`, firstWatch, originalID, secondWatch, observed.Add(time.Minute), observed.Add(30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	ingest := func(sec int, candidateAt int) {
		t.Helper()
		s := streetSnapshot(sec, 1)
		for i := 1; i < 3; i++ {
			s.LiveSpots.Items[i].DataCollectTime = observed.Add(time.Duration(candidateAt) * time.Second).Format(time.RFC3339)
		}
		if _, err := Import(ctx, pool, s, time.Minute, observed.Add(time.Duration(sec)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	id := func() string {
		t.Helper()
		var current string
		if err := pool.QueryRow(ctx, "SELECT event_id::text FROM tdx_tainan_watches WHERE id=$1", firstWatch).Scan(&current); err != nil {
			t.Fatal(err)
		}
		return current
	}
	ingest(1, 1)
	ingest(50, 1)
	if id() != secondWatch {
		t.Fatal("upgrade or unchanged vacancy issued a notification")
	}
	ingest(65, 65)
	next := id()
	if next == secondWatch {
		t.Fatal("missed availability after previous coverage elapsed")
	}
	ingest(66, 66)
	if id() != next {
		t.Fatal("refresh duplicated a notification")
	}
}
