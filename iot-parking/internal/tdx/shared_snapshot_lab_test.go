//go:build sharedsnapshotlab

package tdx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const labSpot = "tdx:TNN:spot:4:07310731-031-2"
const labNeighbor = "tdx:TNN:spot:4:07310731-032"
const labBBox = "120.22250,22.97910,120.22320,22.97985"

func labSource(at time.Time, status, available int) Snapshot {
	s := sample()
	owner := "0731"
	stamp := at.UTC().Format(time.RFC3339Nano)
	for _, feed := range []*Feed{&s.StaticSpots, &s.LiveSpots, &s.StaticSegments, &s.LiveSegments} {
		feed.SourceTime = stamp
		item := &feed.Items[0]
		item.ParkingSegmentID, item.DataCollectTime = owner, stamp
		item.ParkingSegmentName.Zh_tw = "崇學路"
		if item.ParkingSpotID == "" {
			item.ParkingSegmentPosition = Point{22.97940, 120.22284}
			item.AvailableSpaces = integer(available)
			continue
		}
		item.ParkingSpotID, item.Position, item.SpotStatus = "0731-031-2", Point{22.97940, 120.22284}, integer(status)
		neighbor := *item
		neighbor.ParkingSpotID, neighbor.Position, neighbor.SpotStatus = "0731-032", Point{22.97965, 120.22309}, integer(2)
		invisible := *item
		invisible.ParkingSpotID, invisible.Position = "0731-unlocated", Point{}
		feed.Items = append(feed.Items, neighbor, invisible)
	}
	return s
}

// Exercise the actual collector, including a nonempty continuation and final empty page.
type labUpstream struct {
	sync.Mutex
	data                     Snapshot
	calls                    map[string]int
	roadEntered, releaseRoad chan struct{}
}

func (u *labUpstream) set(s Snapshot) {
	u.Lock()
	defer u.Unlock()
	u.data = s
}

func (u *labUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.Lock()
	path := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(path) != 3 || path[1] != "City" || path[2] != "Tainan" || r.Header.Get("Authorization") != "Bearer fixture-tokyo-only" {
		u.Unlock()
		http.Error(w, "fixture accepts only producer", http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	skip, e1 := strconv.Atoi(q.Get("$skip"))
	limit, e2 := strconv.Atoi(q.Get("$top"))
	if e1 != nil || e2 != nil || skip < 0 || limit != 2 {
		u.Unlock()
		http.Error(w, "unexpected pagination", http.StatusBadRequest)
		return
	}
	endpoint := path[0]
	u.calls[endpoint]++
	if endpoint == "ParkingSegmentAvailability" && skip == 0 && u.roadEntered != nil {
		close(u.roadEntered)
		u.roadEntered = nil
		release := u.releaseRoad
		u.Unlock()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		u.Lock()
	}
	defer u.Unlock()
	for i, desc := range feeds {
		if endpoint != desc.endpoint {
			continue
		}
		f := u.data.feeds()[i]
		if skip > len(f.Items) {
			http.Error(w, "invalid offset", 400)
			return
		}
		items := f.Items[skip:min(skip+limit, len(f.Items))]
		_ = json.NewEncoder(w).Encode(map[string]any{"AuthorityCode": f.Authority, "VersionID": f.Version, "SrcUpdateTime": f.SourceTime, desc.list: items})
		return
	}
	http.NotFound(w, r)
}

type labMirrorTransport struct {
	host  string
	paths []string
}

func (m *labMirrorTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != m.host || r.URL.Scheme != "http" || r.Header.Get("Authorization") != "" {
		return nil, fmt.Errorf("internal attempted a non-mirror request to %q", r.URL.Host)
	}
	m.paths = append(m.paths, r.URL.Path)
	return http.DefaultTransport.RoundTrip(r)
}

func TestSharedSnapshotLab(t *testing.T) {
	if os.Getenv("TDX_TEST_DATABASE") == "" {
		t.Fatal("use an isolated loopback tdx_test database")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TDX_CLIENT_ID", "")
	t.Setenv("TDX_CLIENT_SECRET", "")
	ctx := context.Background()
	tokyo, mac := disposablePostGIS(t), disposablePostGIS(t)
	now := func() time.Time { return time.Now().UTC() }
	audit := func(label string, data any) {
		t.Helper()
		b, err := json.Marshal(map[string]any{"step": label, "at": now(), "data": data})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("snapshot_lab %s", b)
	}
	base := now().Add(-time.Minute).Truncate(time.Second)
	u := &labUpstream{data: labSource(base, 2, 2), calls: map[string]int{}}
	upstream := httptest.NewServer(u)
	defer upstream.Close()
	c := Collector{Client: upstream.Client(), BaseURL: upstream.URL, Token: "fixture-tokyo-only", PageSize: 2}
	cache, err := c.MapStatic(ctx, StaticCache{})
	if err != nil {
		t.Fatal(err)
	}
	spool := t.TempDir()
	publisherReader := httptest.NewServer(http.FileServer(http.Dir(spool)))
	defer publisherReader.Close()
	var mirror *httptest.Server
	var transport *labMirrorTransport
	var client *http.Client
	startMirror := func(withheldPath string) {
		archive := http.FileServer(http.Dir(spool))
		mirror = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == withheldPath {
				http.NotFound(w, r)
				return
			}
			archive.ServeHTTP(w, r)
		}))
		addr, _ := url.Parse(mirror.URL)
		transport = &labMirrorTransport{host: addr.Host}
		client = &http.Client{Transport: transport, Timeout: 5 * time.Second}
	}
	startMirror("")
	defer func() { mirror.Close() }()
	var requestCount int
	countSource := func() int {
		u.Lock()
		defer u.Unlock()
		n := 0
		for _, v := range u.calls {
			n += v
		}
		return n
	}
	publish := func(layer string, seq int64, part LayerSnapshot) SharedLayer {
		t.Helper()
		p, err := NewSharedLayer(seq, part)
		if err != nil {
			t.Fatal(err)
		}
		if err = PublishSharedLayer(spool, p); err != nil {
			t.Fatal(err)
		}
		// Tokyo's map-only importer reads back exactly the archival payload too.
		fromMirror, err := ReadSharedLayer(ctx, publisherReader.Client(), publisherReader.URL, layer, seq)
		if err != nil || p.SHA256 != fromMirror.SHA256 {
			t.Fatalf("read published %s/%d: %v", layer, seq, err)
		}
		var copy LayerSnapshot
		if err = json.Unmarshal(fromMirror.Payload, &copy); err != nil {
			t.Fatal(err)
		}
		if _, err = ImportMapLayer(ctx, tokyo, copy, 3*time.Minute, now()); err != nil {
			t.Fatal(err)
		}
		requestCount = countSource()
		return p
	}
	collect := func(layer string, seq int64, s Snapshot, catalog StaticCache) SharedLayer {
		t.Helper()
		u.set(s)
		part, err := c.MapLayer(ctx, layer, catalog)
		if err != nil {
			t.Fatal(err)
		}
		return publish(layer, seq, part)
	}
	applyMissing := func(layer string, want int) {
		t.Helper()
		before := countSource()
		count, err := CatchUpSharedLayer(ctx, mac, client, mirror.URL, layer, now())
		if err != nil || count != want || countSource() != before {
			t.Fatalf("catch-up %s: count %d want %d err %v", layer, count, want, err)
		}
	}
	cursor := func(layer string) int64 {
		t.Helper()
		v, e := SharedCursor(ctx, mac, layer)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/spots", Handler(mac))
	RegisterWatches(mux, mac, now)
	api := httptest.NewServer(mux)
	defer api.Close()
	credentials := bytes.Repeat([]byte{0x44}, 32)
	call := func(method, path string, body any, want int) []byte {
		t.Helper()
		b, _ := json.Marshal(body)
		req, e := http.NewRequest(method, api.URL+path, bytes.NewReader(b))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString(credentials))
		resp, e := api.Client().Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		data, e := io.ReadAll(resp.Body)
		if e != nil || resp.StatusCode != want {
			t.Fatalf("%s %s = %d %s %v", method, path, resp.StatusCode, data, e)
		}
		return data
	}
	view := func() (MapItem, MapResult, []byte) {
		t.Helper()
		data := call("GET", "/api/v2/spots?bbox="+labBBox, nil, 200)
		var x MapResult
		if e := json.Unmarshal(data, &x); e != nil {
			t.Fatal(e)
		}
		for _, i := range x.Spots {
			if i.ID == labSpot {
				return i, x, data
			}
		}
		t.Fatal("missing target spot")
		return MapItem{}, x, nil
	}
	compareDatabases := func() {
		t.Helper()
		const query = "SELECT coalesce(jsonb_agg(record ORDER BY id), '[]'::jsonb)::text,count(*) FROM tdx_tainan_map_v1"
		var ta, ma string
		var tc, mc int
		if e := tokyo.QueryRow(ctx, query).Scan(&ta, &tc); e != nil {
			t.Fatal(e)
		}
		if e := mac.QueryRow(ctx, query).Scan(&ma, &mc); e != nil {
			t.Fatal(e)
		}
		if ma != ta || mc != 4 || tc != 4 {
			t.Fatalf("unequal complete rows %d/%d", mc, tc)
		}
	}
	first := collect("spot", 1, labSource(base.Add(time.Second), 2, 2), cache)
	applyMissing("spot", 1)
	target, m, _ := view()
	if !target.Eligible || len(m.Segments) != 0 {
		t.Fatal("spot required road observations")
	}
	collect("segment", 1, labSource(base.Add(2*time.Second), 2, 2), cache)
	applyMissing("segment", 1)
	compareDatabases()
	var tokyoHasWatches bool
	if err = tokyo.QueryRow(ctx, "SELECT to_regclass(current_schema() || '.tdx_tainan_watches') IS NOT NULL").Scan(&tokyoHasWatches); err != nil || tokyoHasWatches {
		t.Fatal("map-only publisher created internal watch tables", err)
	}
	fingerprint := sha256.Sum256(credentials)
	if err = PairPush(ctx, mac, "android", hex.EncodeToString(fingerprint[:])); err != nil {
		t.Fatal(err)
	}
	call("PUT", "/api/v2/push-device", map[string]any{"platform": "android", "bundle": internalBundle, "token": sharedLabPushToken, "revision": 1}, 204)
	call("POST", "/api/v2/external-watches", map[string]any{"id": firstWatch, "spotId": labSpot, "issuedAt": now()}, 201)
	audit("separate_layers_full_snapshot", map[string]any{"target": target, "visible_spots": len(m.Spots), "complete_rows_in_each_db": 4, "same_rows": true})
	// A newer road catalog may reach the mirror before earlier spot snapshots.
	// Delay the road HTTP response, then use the previous spot catalog mid-wait.
	roadData := labSource(base.Add(3*time.Second), 2, 1)
	u.set(roadData)
	newCache, err := c.MapStatic(ctx, StaticCache{})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	u.Lock()
	u.roadEntered, u.releaseRoad = entered, release
	u.Unlock()
	type collected struct {
		part LayerSnapshot
		err  error
	}
	road := make(chan collected, 1)
	go func() { p, e := c.MapLayer(ctx, "segment", newCache); road <- collected{p, e} }()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("road request not blocked")
	}
	occupied := collect("spot", 2, labSource(base.Add(4*time.Second), 1, 1), cache)
	close(release)
	r := <-road
	if r.err != nil {
		t.Fatal(r.err)
	}
	publish("segment", 2, r.part)
	applyMissing("segment", 1)
	target, m, _ = view()
	if !target.Eligible || *m.Segments[0].Available != 1 || cursor("spot") != 1 {
		t.Fatal("segment-first replay corrupted spot")
	}
	applyMissing("spot", 1)
	target, _, _ = view()
	if target.Reason != "occupied" {
		t.Fatal("missing trusted occupancy")
	}
	event, delivered := sendSharedLabPush(t, mac, now())
	if !delivered {
		t.Fatal("no reroute delivery")
	}
	body := call("GET", "/api/v2/reroute-events/"+event+"?source=push", nil, 200)
	var rec recommendation
	if json.Unmarshal(body, &rec) != nil || rec.Candidate == nil || rec.Candidate.ID != labNeighbor || rec.WatchID != firstWatch {
		t.Fatalf("wrong real watch resolution: %s", body)
	}
	audit("independent_delivery", map[string]any{"road_delayed_while_spot_published": true, "segment_before_spot_consume": true, "event": event, "alternative": rec.Candidate.ID})
	outboxRows := func() int {
		t.Helper()
		var result int
		if err := mac.QueryRow(ctx, "SELECT count(*) FROM tdx_push_outbox").Scan(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if outboxRows() != 1 {
		t.Fatal("expected exactly one initial outbox record")
	}
	for _, p := range []SharedLayer{occupied, first} {
		ok, e := ApplySharedLayer(ctx, mac, p, now())
		if e != nil || ok {
			t.Fatalf("same old packet changed state: %v %v", ok, e)
		}
	}
	if _, duplicate := sendSharedLabPush(t, mac, now()); duplicate || outboxRows() != 1 {
		t.Fatal("duplicate push")
	}
	altered := occupied
	altered.Payload = bytes.Replace(occupied.Payload, []byte("崇學路"), []byte("另一條路"), 1)
	if ok, e := ApplySharedLayer(ctx, mac, altered, now()); ok || e == nil {
		t.Fatal("tampered bytes accepted")
	}
	var changed LayerSnapshot
	if e := json.Unmarshal(occupied.Payload, &changed); e != nil {
		t.Fatal(e)
	}
	changed.Snapshot.LiveSpots.Items[0].SpotStatus = integer(2)
	conflict, e := NewSharedLayer(2, changed)
	if e != nil {
		t.Fatal(e)
	}
	if ok, e := ApplySharedLayer(ctx, mac, conflict, now()); ok || e == nil {
		t.Fatal("conflicting same sequence was accepted")
	}
	if e := PublishSharedLayer(spool, conflict); e == nil {
		t.Fatal("immutable archive overwritten")
	}
	if e := PublishSharedLayer(spool, occupied); e != nil {
		t.Fatal("identical publish rejected", e)
	}
	audit("immutable_replay", map[string]any{"same_digest_noop": true, "old_replay_no_new_event": true, "bad_digest_and_conflict_rejected": true, "spot_cursor": cursor("spot")})
	mirror.Close()
	oldURL := mirror.URL
	s3 := collect("spot", 3, labSource(base.Add(5*time.Second), 2, 1), newCache)
	collect("spot", 4, labSource(base.Add(6*time.Second), 1, 1), newCache)
	s5 := collect("spot", 5, labSource(base.Add(7*time.Second), 2, 1), newCache)
	collect("segment", 3, labSource(base.Add(8*time.Second), 2, 2), newCache)
	if _, e := CatchUpSharedLayer(ctx, mac, client, oldURL, "spot", now()); e == nil || cursor("spot") != 2 {
		t.Fatal("disconnected consumer advanced")
	}
	if ok, e := ApplySharedLayer(ctx, mac, s5, now()); ok || e == nil || cursor("spot") != 2 {
		t.Fatal("missing sequences skipped")
	}
	startMirror("/spot/3.json")
	applyMissing("spot", 0)
	applyMissing("segment", 1)
	if cursor("spot") != 2 {
		t.Fatal("independent road catch-up advanced spots")
	}
	mirror.Close()
	startMirror("")
	applyMissing("spot", 3)
	compareDatabases()
	if ok, e := ApplySharedLayer(ctx, mac, s3, now()); e != nil || ok {
		t.Fatalf("late same seq replay, %v %v", ok, e)
	}
	target, _, _ = view()
	if !target.Eligible {
		t.Fatal("recovery did not include the final vacancy")
	}
	if _, dup := sendSharedLabPush(t, mac, now()); dup {
		t.Fatal("transient catch-up alert was sent")
	}
	audit("offline_recovery", map[string]any{"physical_http_disconnect": true, "ordered_spot_batches": []int{3, 4, 5}, "gap_rejected": true, "head_of_gap_not_visible_road_progressed": true, "spot_cursor": cursor("spot"), "segment_cursor": cursor("segment"), "transient_occupied_push_sent": false})

	origin := now()
	newVacancy := collect("spot", 6, labSource(origin, 2, 2), newCache)
	applyMissing("spot", 1)
	target, _, fresh := view()
	if !target.Eligible || target.ValidUntil == nil || target.ValidUntil.Sub(origin.Add(180*time.Second)).Abs() > time.Microsecond {
		t.Fatalf("wrong TTL: %+v", target)
	}
	if path := os.Getenv("SNAPSHOT_LAB_OUTPUT"); path != "" {
		dir := filepath.Join(path, "widget")
		if e := os.MkdirAll(dir, 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(dir, "fresh-api.json"), fresh, 0600); e != nil {
			t.Fatal(e)
		}
	}
	audit("fresh_saved_from_internal_api", target)
	mirror.Close()
	staleAt := now()
	collect("spot", 7, labSource(staleAt, 1, 1), newCache)
	// Poll the real HTTP handler on either side of the actual deadline.
	time.Sleep(time.Until(target.ValidUntil.Add(-time.Second)))
	before, _, _ := view()
	if !before.Eligible {
		t.Fatal("expired early")
	}
	beforeAt := now()
	time.Sleep(time.Until(staleAt.Add(180*time.Second + 50*time.Millisecond)))
	after, _, _ := view()
	if after.Reason != "expired" || after.Eligible || !after.ValidUntil.Equal(*before.ValidUntil) {
		t.Fatalf("stale vacancy still displayed: %+v", after)
	}
	afterAt := now()
	startMirror("")
	applyMissing("spot", 1)
	if ok, e := ApplySharedLayer(ctx, mac, newVacancy, now()); ok || e != nil {
		t.Fatal("old vacant replay was not idempotent", ok, e)
	}
	stale, _, _ := view()
	if stale.Eligible || stale.Reason != "expired" {
		t.Fatal("stale catch-up revived the target")
	}
	if _, delivered := sendSharedLabPush(t, mac, now()); delivered {
		t.Fatal("stale vacancy/occupancy generated a push")
	}
	audit("real_180s_expiry_and_stale_catchup", map[string]any{"source": origin, "deadline": before.ValidUntil, "last_fresh": beforeAt, "first_expired": afterAt, "elapsed_s": afterAt.Sub(origin).Seconds(), "reason": after.Reason, "eligible": after.Eligible, "stale_batch_delivered": false})
	collect("spot", 8, labSource(now(), 2, 2), newCache)
	applyMissing("spot", 1)
	compareDatabases()
	target, _, _ = view()
	if !target.Eligible || !target.ValidUntil.After(afterAt) {
		t.Fatal("new source did not restore marker")
	}
	if countSource() != requestCount {
		t.Fatal("consumer caused additional upstream HTTP")
	}
	u.Lock()
	audit("complete", map[string]any{"producer_requests_per_fixture_endpoint": u.calls, "mac_direct_tdx_requests": 0, "mac_cursor_spot": cursor("spot"), "mac_cursor_segment": cursor("segment"), "restored": target, "mirror_reads_last_connection": transport.paths})
	u.Unlock()
}
