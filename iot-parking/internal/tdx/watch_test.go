package tdx

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	originalID  = "tdx:TNN:spot:4:11111111-373"
	nearID      = "tdx:TNN:spot:4:11111111-374"
	secondID    = "tdx:TNN:spot:4:11111111-375"
	firstWatch  = "22345678-1234-4123-8123-012345678901"
	secondWatch = "22345678-1234-4123-8123-012345678902"
)

func streetSnapshot(seconds, originalStatus int) Snapshot {
	s := sample()
	at := observed.Add(time.Duration(seconds) * time.Second).Format(time.RFC3339)
	s.LiveSpots.SourceTime = at
	initial := s.StaticSpots.Items[0]
	s.LiveSpots.Items[0].DataCollectTime = at
	s.LiveSpots.Items[0].SpotStatus = integer(originalStatus)
	for _, other := range []struct {
		id        string
		offset    float64
		freshness int
	}{
		{"1111-374", .0005, 0}, {"1111-375", .0012, 10}, {"out-of-radius", .007, seconds},
	} {
		bay := initial
		bay.ParkingSpotID = other.id
		bay.Position.PositionLat += other.offset
		bay.DataCollectTime = observed.Add(time.Duration(min(seconds, other.freshness)) * time.Second).Format(time.RFC3339)
		s.StaticSpots.Items = append(s.StaticSpots.Items, bay)
		s.LiveSpots.Items = append(s.LiveSpots.Items, bay)
	}
	return s
}

func TestRerouteHTTP(t *testing.T) {
	pool := disposablePostGIS(t)
	ctx := context.Background()
	// Start with the phase-one schema, as an existing installation would.
	if _, err := pool.Exec(ctx, migration); err != nil {
		t.Fatal(err)
	}
	now := observed
	ingest := func(sec, status int) {
		t.Helper()
		now = observed.Add(time.Duration(sec) * time.Second)
		if _, err := Import(ctx, pool, streetSnapshot(sec, status), 80*time.Second, now); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	RegisterWatches(mux, pool, func() time.Time { return now })
	call := func(method, path, owner, body string, code int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if owner != "" {
			req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(owner, 32))))
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != code || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s got %d %s, want %d", method, path, w.Code, w.Body, code)
			return nil
		}
		if code >= 300 || code == 204 {
			return nil
		}
		var value map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
			t.Error(err)
		}
		return value
	}
	bodyFor := func(id, spot string) string {
		body, _ := json.Marshal(watch{id, spot, now.Add(30 * time.Minute)})
		return string(body)
	}
	post := func(id, spot string, code int) {
		call("POST", "/api/v2/watches", "a", bodyFor(id, spot), code)
	}
	notifyPath := "/api/v2/watches/" + firstWatch + "/notification"
	notification := func() any { return call("GET", notifyPath, "a", "", 200)["eventId"] }
	resolve := func(id, state string) map[string]any {
		t.Helper()
		r := call("GET", "/api/v2/reroute-events/"+id, "a", "", 200)
		if r["state"] != state {
			t.Fatalf("got %+v, want %s", r, state)
		}
		return r
	}
	ingest(0, 2)
	call("GET", notifyPath, "", "", 401)
	post(firstWatch, originalID, 201)
	post(firstWatch, originalID, 200)
	if id := notification(); id != nil {
		t.Fatal(id)
	}
	// An occupied/reserved sensor cannot establish a trustworthy transition
	// when the service is closed, missing, or the static bay is restricted.
	for _, sampleCase := range []struct {
		sec, status int
		service     *int
		space       int
	}{{1, 1, integer(0), 1}, {3, 3, nil, 1}, {5, 1, integer(1), 2}} {
		batch := streetSnapshot(sampleCase.sec, sampleCase.status)
		batch.LiveSpots.Items[0].ServiceStatus = sampleCase.service
		batch.StaticSpots.Items[0].SpaceType = integer(sampleCase.space)
		now = observed.Add(time.Duration(sampleCase.sec) * time.Second)
		if _, err := Import(ctx, pool, batch, 80*time.Second, now); err != nil {
			t.Fatal(err)
		}
		if id := notification(); id != nil {
			t.Fatal("untrusted occupied generated event", sampleCase)
		}
		ingest(sampleCase.sec+1, 2)
	}
	ingest(7, 255)
	ingest(8, 1)
	if id := notification(); id != nil {
		t.Fatal("unknown→occupied generated an event")
	}
	ingest(9, 2)
	ingest(12, 1)
	event, ok := notification().(string)
	if !ok {
		t.Fatal("missing occupied event")
	}
	ingest(12, 1)
	if notification() != event {
		t.Fatal("event replay")
	}
	assertBay := func(id string) {
		t.Helper()
		r := resolve(event, "suggested")
		c := r["candidate"].(map[string]any)
		if c["id"] != id || r["distanceMeters"].(float64) > 500 {
			t.Fatal(r)
		}
	}
	assertBay(nearID)
	call("GET", "/api/v2/reroute-events/"+event, "b", "", 404)
	call("DELETE", "/api/v2/watches/"+firstWatch, "b", "", 404)
	call("GET", notifyPath, "b", "", 404)
	// Advance just the read clock: evidence expires without another import.
	now = observed.Add(80 * time.Second)
	assertBay(secondID)
	ingest(85, 1)
	now = observed.Add(90 * time.Second)
	resolve(event, "no_candidate")
	ingest(91, 2)
	resolve(event, "original_available")
	ingest(92, 3)
	next := notification().(string)
	if next == event {
		t.Fatal("new episode reused ID")
	}
	call("GET", "/api/v2/reroute-events/"+event, "a", "", 404)
	ingest(93, 255)
	resolve(next, "unconfirmed")
	ingest(94, 2)
	post(secondWatch, originalID, 201)
	post(firstWatch, originalID, 410)
	call("GET", notifyPath, "a", "", 410)
	call("GET", "/api/v2/reroute-events/"+next, "a", "", 410)
	ingest(95, 1)
	replacement := call("GET", "/api/v2/watches/"+secondWatch+"/notification", "a", "", 200)["eventId"].(string)
	for i := 0; i < 2; i++ {
		call("DELETE", "/api/v2/watches/"+secondWatch, "a", "", 204)
	}
	call("GET", "/api/v2/reroute-events/"+replacement, "a", "", 410)
	post(secondWatch, originalID, 410)
	// Simulate a DELETE overtaking its POST, including a retry on another connection.
	preCancelled := "22345678-1234-4123-8123-012345678903"
	call("DELETE", "/api/v2/watches/"+preCancelled, "a", "", 204)
	post(preCancelled, originalID, 410)
	ingest(100, 2)
	concurrent := "22345678-1234-4123-8123-012345678904"
	var wg sync.WaitGroup
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", "/api/v2/watches", strings.NewReader(bodyFor(concurrent, originalID)))
			req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("a", 32))))
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != 200 && w.Code != 201 {
				t.Errorf("concurrent create: %d", w.Code)
			}
		}()
	}
	wg.Wait()
	ingest(181, 1)
	cp := "/api/v2/watches/" + concurrent + "/notification"
	if id := call("GET", cp, "a", "", 200)["eventId"]; id != nil {
		t.Fatal("stale baseline generated an event")
	}
	ingest(182, 2)
	ingest(183, 1)
	exp := call("GET", cp, "a", "", 200)["eventId"].(string)
	// The triggering evidence expires at 263s. A later occupied observation
	// must not make this ID deliverable again, even inside the 3min event TTL.
	now = observed.Add(263 * time.Second)
	call("GET", "/api/v2/reroute-events/"+exp, "a", "", 410)
	ingest(264, 1)
	if id := call("GET", cp, "a", "", 200)["eventId"]; id != nil {
		t.Fatal("expired occupied event revived")
	}
	call("GET", "/api/v2/reroute-events/"+exp, "a", "", 410)
	ingest(265, 2)
	ingest(266, 1)
	if id := call("GET", cp, "a", "", 200)["eventId"]; id == nil || id == exp {
		t.Fatal("missing fresh episode")
	}
	now = now.Add(33 * time.Minute)
	call("GET", cp, "a", "", 410)
	post(concurrent, originalID, 410)
	// A replay beyond tombstone retention cannot turn an old request back on.
	oldBody := bodyFor(firstWatch, originalID)
	ingest(2*86400, 2)
	call("POST", "/api/v2/watches", "a", oldBody, 410)
}

// Race the normal write entry points. Both possible serial orders are valid:
// the new watch observes the transition, or creation sees an occupied original.
func TestWatchConcurrentImport(t *testing.T) {
	pool := disposablePostGIS(t)
	ctx := context.Background()
	at := observed.Add(12 * time.Second)
	seed := streetSnapshot(0, 2)
	if _, err := Import(ctx, pool, seed, 80*time.Second, observed); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterWatches(mux, pool, func() time.Time { return at })
	body, _ := json.Marshal(watch{firstWatch, originalID, at.Add(30 * time.Minute)})
	auth := "Bearer " + base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	var response *httptest.ResponseRecorder
	var importErr error
	var group sync.WaitGroup
	group.Add(2)
	start := make(chan struct{})
	go func() { defer group.Done(); <-start; response = request("POST", "/api/v2/watches", string(body)) }()
	go func() {
		defer group.Done()
		<-start
		_, importErr = Import(ctx, pool, streetSnapshot(12, 1), 80*time.Second, at)
	}()
	close(start)
	group.Wait()
	if importErr != nil {
		t.Fatal(importErr)
	}
	w := request("GET", "/api/v2/watches/"+firstWatch+"/notification", "")
	switch response.Code {
	case 201:
		var n struct{ EventID string }
		if err := json.Unmarshal(w.Body.Bytes(), &n); err != nil || n.EventID == "" {
			t.Fatal("lost transition", w.Body)
		}
	case 409:
		if w.Code != 404 {
			t.Fatal("rejected watch outlived request", w.Body)
		}
	default:
		t.Fatal(response.Code, response.Body)
	}
}

func TestNearestBeyondMapLimit(t *testing.T) {
	pool := disposablePostGIS(t)
	ctx := context.Background()
	base := streetSnapshot(0, 2)
	occupied := streetSnapshot(12, 1)
	for _, s := range []*Snapshot{&base, &occupied} {
		item := s.StaticSpots.Items[1]
		// Equal coordinates for a deterministic tie. The viewport's first 500
		// records are occupied and sort before both eligible candidates.
		for i := 0; i < 505; i++ {
			other := item
			other.ParkingSpotID = fmt.Sprintf("0000-%03d", i)
			other.SpotStatus = integer(1)
			s.StaticSpots.Items = append(s.StaticSpots.Items, other)
			s.LiveSpots.Items = append(s.LiveSpots.Items, other)
		}
		item.ParkingSpotID = "tie"
		s.StaticSpots.Items = append(s.StaticSpots.Items, item)
		s.LiveSpots.Items = append(s.LiveSpots.Items, item)
	}
	at := observed.Add(12 * time.Second)
	if _, err := Import(ctx, pool, base, time.Minute, observed); err != nil {
		t.Fatal(err)
	}
	api := watchAPI{pool: pool, now: func() time.Time { return at }}
	owner := make([]byte, 32)
	b, _ := json.Marshal(watch{firstWatch, originalID, at.Add(30 * time.Minute)})
	_, status, err := api.create(ctx, httptest.NewRequest("POST", "/", strings.NewReader(string(b))), owner)
	if status != 201 || err != nil {
		t.Fatal(status, err)
	}
	if _, err = Import(ctx, pool, occupied, time.Minute, at); err != nil {
		t.Fatal(err)
	}
	page, err := Query(ctx, pool, Bounds{120.2, 22.98, 120.21, 23}, at)
	if err != nil || !page.Truncated || len(page.Spots) != 500 {
		t.Fatal("viewport cap", err)
	}
	for _, item := range page.Spots {
		if item.Eligible {
			t.Fatal("fixture ordering")
		}
	}
	var eid string
	if err = pool.QueryRow(ctx, "SELECT event_id::text FROM tdx_tainan_watches WHERE id=$1", firstWatch).Scan(&eid); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.SetPathValue("id", eid)
	out, status, err := api.resolve(ctx, req, owner)
	if err != nil || status != 200 {
		t.Fatal(status, err)
	}
	rec := out.(recommendation)
	if rec.Candidate == nil || rec.Candidate.ID != nearID || rec.Distance < 54 || rec.Distance > 57 {
		t.Fatal(rec)
	}
}
