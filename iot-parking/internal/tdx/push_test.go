package tdx

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPushDeliveryLifecycle(t *testing.T) {
	ctx := context.Background()
	pool := disposablePostGIS(t)
	now := observed
	owner := bytes.Repeat([]byte{1}, 32)
	other := bytes.Repeat([]byte{2}, 32)
	api := watchAPI{pool, func() time.Time { return now }}
	importAt := func(sec, status int) {
		t.Helper()
		now = observed.Add(time.Duration(sec) * time.Second)
		if _, err := Import(ctx, pool, streetSnapshot(sec, status), 3*time.Minute, now); err != nil {
			t.Fatal(err)
		}
	}
	device := func(owner []byte, platform, token string, revision, expected int) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"platform": platform, "bundle": internalBundle, "token": token, "revision": revision})
		method := "PUT"
		if token == "" {
			method = "DELETE"
		}
		_, code, err := api.device(ctx, httptest.NewRequest(method, "/", bytes.NewReader(body)), owner)
		if err != nil || code != expected {
			t.Fatal("device", code, expected, err)
		}
	}
	claim := func(at time.Time) *pushJob {
		t.Helper()
		j, err := claimPush(ctx, pool, at)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	const tokA = "sample-token-number-one"
	const tokB = "sample-token-number-two"
	importAt(0, 2)
	device(owner, "android", tokA, 1, 403)
	if err := PairPush(ctx, pool, "android", hex.EncodeToString(owner)); err != nil {
		t.Fatal(err)
	}
	if err := PairPush(ctx, pool, "ios", hex.EncodeToString(other)); err != nil {
		t.Fatal(err)
	}
	device(owner, "ios", tokA, 1, 403)
	device(owner, "android", tokA, 1, 204)
	device(other, "ios", tokA, 1, 409)
	body, _ := json.Marshal(watch{firstWatch, originalID, now.Add(30 * time.Minute)})
	if _, code, err := api.create(ctx, httptest.NewRequest("POST", "/", bytes.NewReader(body)), owner); code != 201 || err != nil {
		t.Fatal(code, err)
	}
	importAt(5, 1)
	importAt(5, 1)
	j := claim(now)
	if j == nil || j.Token != tokA || claim(now) != nil {
		t.Fatal("enqueue or lease")
	}
	resolve := func(id, query string) (int, error) {
		r := httptest.NewRequest("GET", "/"+query, nil)
		r.SetPathValue("id", id)
		_, code, err := api.resolve(ctx, r, owner)
		return code, err
	}
	if code, err := resolve(j.EventID, "?source=push"); code != 200 || err != nil {
		t.Fatal("current push consent", code, err)
	}
	if v, err := confirmPush(ctx, pool, j, now.Add(30*time.Second)); v != nil || err != nil {
		t.Fatal("expired lease authorised")
	}
	again := claim(now.Add(31 * time.Second))
	if again == nil || again.EventID != j.EventID || again.Lease == j.Lease {
		t.Fatal("lost ACK replay")
	}
	if err := finishPush(ctx, pool, j, "sent", now, 0); err != nil {
		t.Fatal(err)
	}
	device(owner, "android", tokB, 2, 204)
	if err := finishPush(ctx, pool, again, "invalid", now, 0); err != nil {
		t.Fatal(err)
	}
	rotated := claim(now)
	if rotated == nil || rotated.Token != tokB || rotated.EventID != j.EventID {
		t.Fatal("stale invalidation broke new token")
	}
	if err := finishPush(ctx, pool, rotated, "retry", now, 90); err != nil {
		t.Fatal(err)
	}
	if claim(now.Add(89*time.Second)) != nil {
		t.Fatal("second sender ignored Retry-After")
	}
	rotated = claim(now.Add(90 * time.Second))
	if rotated == nil {
		t.Fatal("retry unavailable")
	}
	if err := finishPush(ctx, pool, rotated, "sent", now, 0); err != nil {
		t.Fatal(err)
	}
	if claim(now.Add(time.Minute)) != nil {
		t.Fatal("ack replay")
	}
	importAt(40, 2)
	importAt(41, 1)
	old := claim(now)
	if old == nil {
		t.Fatal("no event before withdrawal")
	}
	device(owner, "android", "", 3, 204)
	device(owner, "android", tokA, 2, 403)
	device(owner, "android", tokB, 4, 204)
	if _, err := resolve(old.EventID, "?source=push"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("pre-withdrawal notification opened with new consent", err)
	}
	if code, err := resolve(old.EventID, ""); err != nil || code != 200 {
		t.Fatal("manual workflow after withdrawal", code, err)
	}
	if claim(now) != nil {
		t.Fatal("old consent revived")
	}
	importAt(42, 2)
	importAt(43, 1)
	importAt(44, 2)
	if claim(now) != nil {
		t.Fatal("original recovered")
	}
	importAt(45, 1)
	if claim(now.Add(3*time.Minute)) != nil {
		t.Fatal("expired notification")
	}
	if err := PairPush(ctx, pool, "revoke", hex.EncodeToString(owner)); err != nil {
		t.Fatal(err)
	}
	if claim(now) != nil {
		t.Fatal("revoked owner")
	}
	device(owner, "android", tokA, 5, 403)
}
