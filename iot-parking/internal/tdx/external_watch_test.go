package tdx

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestExternalWatchLifetimes(t *testing.T) {
	pool := disposablePostGIS(t)
	ctx := context.Background()
	now := observed
	mux := http.NewServeMux()
	RegisterWatches(mux, pool, func() time.Time { return now })
	call := func(method, path string, payload any, status int) externalWatch {
		t.Helper()
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString(make([]byte, 32)))
		resp := httptest.NewRecorder()
		mux.ServeHTTP(resp, req)
		if resp.Code != status {
			t.Fatalf("%s %s got %d want %d", method, path, resp.Code, status)
		}
		var w externalWatch
		if status == 200 || status == 201 {
			if err := json.Unmarshal(resp.Body.Bytes(), &w); err != nil {
				t.Fatal(err)
			}
		}
		return w
	}
	ingest := func(second, status int) {
		t.Helper()
		now = observed.Add(time.Duration(second) * time.Second)
		if _, err := Import(ctx, pool, streetSnapshot(second, status), 3*time.Hour, now); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/api/v2/external-watches"
	initial := map[string]any{"id": firstWatch, "spotId": originalID, "issuedAt": now}
	ingest(0, 2)
	w := call("POST", path, initial, 201)
	if w.Version != 1 || !w.ExpiresAt.Equal(observed.Add(time.Hour)) {
		t.Fatal(w)
	}
	for _, seconds := range []int{15, 2100, 3450} {
		ingest(seconds-1, 2)
		ingest(seconds, 1)
		var activeEvent bool
		if err := pool.QueryRow(ctx, "SELECT event_id IS NOT NULL AND event_until>$2 AND NOT closed AND expires_at>$2 FROM tdx_tainan_watches WHERE id=$1", firstWatch, now).Scan(&activeEvent); err != nil || !activeEvent {
			t.Fatal(seconds, err)
		}
	}
	extend := map[string]any{"version": 1, "actionId": "22345678-1234-4123-8123-012345679999"}
	for i := 0; i < 2; i++ {
		w = call("POST", path+"/"+firstWatch+"/extensions", extend, 200)
		if w.Version != 2 || !w.ExpiresAt.Equal(observed.Add(2*time.Hour)) {
			t.Fatal(w)
		}
	}
	ingest(3610, 2)
	call("GET", path+"/"+firstWatch, nil, 200)
	call("POST", path, map[string]any{"id": secondWatch, "spotId": nearID, "issuedAt": now}, 409)
	req := map[string]any{"id": secondWatch, "spotId": nearID, "issuedAt": now, "previousId": firstWatch}
	fresh := call("POST", path, req, 201)
	if fresh.Version != 1 || !fresh.ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatal(fresh)
	}
	now = now.Add(5 * time.Minute)
	replay := call("POST", path, req, 200)
	if !replay.ExpiresAt.Equal(fresh.ExpiresAt) {
		t.Fatal(replay)
	}
	call("GET", path+"/"+firstWatch, nil, 410)
	call("POST", path, initial, 410)
	call("POST", path+"/"+firstWatch+"/extensions", extend, 410)
	now = fresh.ExpiresAt
	call("GET", path+"/"+secondWatch, nil, 410)
	call("POST", path+"/"+secondWatch+"/extensions", extend, 410)
}
