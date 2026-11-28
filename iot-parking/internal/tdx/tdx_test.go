package tdx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var observed = time.Date(2026, 11, 23, 4, 0, 0, 0, time.UTC)

func integer(v int) *int { return &v }
func sample() Snapshot {
	i := Item{ParkingSpotID: "1111-373", ParkingSegmentID: "1111", Position: Point{22.992, 120.205}, SpaceType: integer(1), DataCollectTime: observed.Format(time.RFC3339), ServiceStatus: integer(1), DeviceStatus: integer(1), SpotStatus: integer(2)}
	sg := Item{ParkingSegmentID: "1111", ParkingSegmentPosition: i.Position, DataCollectTime: i.DataCollectTime, ServiceStatus: integer(1), AvailableSpaces: integer(3)}
	sg.ParkingSegmentName.Zh_tw = "測試路"
	feed := func(item Item) Feed {
		return Feed{SourceTime: i.DataCollectTime, Authority: "TNN", Items: []Item{item}}
	}
	return Snapshot{feed(i), feed(i), feed(sg), feed(sg)}
}
func TestSharedContractAndExpiry(t *testing.T) {
	rows, err := sample().Rows(3*time.Minute, observed)
	if err != nil {
		t.Fatal(err)
	}
	result := MapResult{Spots: []MapItem{rows[0].At(observed)}, Segments: []MapItem{rows[1].At(observed)}}
	bytes, err := os.ReadFile("testdata/tdx_tainan_map.json")
	if err != nil {
		t.Fatal(err)
	}
	var want MapResult
	if err = json.Unmarshal(bytes, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("contract mismatch: %+v", result)
	}
	if rows[0].At(observed.Add(3*time.Minute)).Eligible || rows[1].At(observed.Add(3*time.Minute)).Available != nil {
		t.Fatal("stale availability exposed")
	}
}
func TestReasons(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Snapshot)
		reason string
	}{
		{"occupied", func(s *Snapshot) { s.LiveSpots.Items[0].SpotStatus = integer(1) }, "occupied"},
		{"reserved", func(s *Snapshot) { s.LiveSpots.Items[0].SpotStatus = integer(3) }, "reserved"},
		{"unknown", func(s *Snapshot) { s.LiveSpots.Items[0].SpotStatus = integer(255) }, "unknown"},
		{"other", func(s *Snapshot) { s.LiveSpots.Items[0].SpotStatus = integer(254) }, "unknown"},
		{"device", func(s *Snapshot) { s.LiveSpots.Items[0].DeviceStatus = nil }, "device_unknown"},
		{"closed", func(s *Snapshot) { s.LiveSpots.Items[0].ServiceStatus = integer(0) }, "closed"},
		{"restricted", func(s *Snapshot) { s.StaticSpots.Items[0].SpaceType = integer(7) }, "restricted"},
		{"no time", func(s *Snapshot) { s.LiveSpots.Items[0].DataCollectTime = "" }, "unknown"},
		{"future", func(s *Snapshot) { s.LiveSpots.Items[0].DataCollectTime = observed.Add(time.Hour).Format(time.RFC3339) }, "unknown"},
		{"old source", func(s *Snapshot) { s.LiveSpots.SourceTime = observed.Add(-5 * time.Minute).Format(time.RFC3339) }, "expired"},
		{"conflict", func(s *Snapshot) {
			dup := s.LiveSpots.Items[0]
			dup.SpotStatus = integer(1)
			s.LiveSpots.Items = append(s.LiveSpots.Items, dup)
		}, "conflict"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := sample()
			tt.change(&s)
			rows, err := s.Rows(3*time.Minute, observed)
			if err != nil {
				t.Fatal(err)
			}
			got := rows[0].At(observed)
			if got.Reason != tt.reason || got.Eligible {
				t.Fatalf("%+v", got)
			}
		})
	}
	s := sample()
	s.StaticSpots.Items[0].Position = Point{}
	rows, err := s.Rows(time.Minute, observed)
	if err != nil || len(rows) != 2 || rows[0].Lat != 0 || rows[0].At(observed).Eligible {
		t.Fatal("bad position became a spot", err)
	}
	s = sample()
	s.LiveSpots.Authority = "KHH"
	if _, err = s.Rows(time.Minute, observed); err == nil {
		t.Fatal("mixed city accepted")
	}
}
func TestPaginationRestartsAtFirstPageAfterSourceChange(t *testing.T) {
	starts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		items := []Item{}
		version := 2
		if r.URL.Query().Get("$skip") == "0" {
			starts++
			item := sample().LiveSpots.Items[0]
			if starts == 1 {
				version = 1
				item.ParkingSpotID = "discard"
			}
			items = append(items, item)
		}
		json.NewEncoder(w).Encode(map[string]any{"AuthorityCode": "TNN", "SrcUpdateTime": observed.Format(time.RFC3339), "VersionID": version, "Items": items})
	}))
	defer server.Close()
	c := Collector{Client: server.Client(), BaseURL: server.URL, PageSize: 1}
	got, err := c.pages(context.Background(), feeds[1])
	if err != nil || starts != 2 || len(got.Items) != 1 || got.Items[0].ParkingSpotID != "1111-373" || got.Version != 2 {
		t.Fatalf("starts=%d result=%+v err=%v", starts, got, err)
	}
}
func TestPagination(t *testing.T) {
	for _, mode := range []string{"ok", "changed", "repeated", "missing", "empty"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test" {
					t.Error("missing token")
				}
				skip := r.URL.Query().Get("$skip")
				items := []Item{}
				source := observed
				list := "Items"
				if skip == "0" && mode != "empty" || mode == "repeated" {
					items = sample().LiveSpots.Items
					list = "CurbSpotParkingAvailabilities"
				}
				if skip != "0" && mode == "changed" {
					source = source.Add(time.Minute)
				}
				if mode == "missing" {
					list = "wrong"
				}
				json.NewEncoder(w).Encode(map[string]any{"SrcUpdateTime": source, "AuthorityCode": "TNN", list: items})
			}))
			defer server.Close()
			c := Collector{Client: server.Client(), BaseURL: server.URL, Token: "test", PageSize: 1}
			feed, err := c.pages(context.Background(), feeds[1])
			if mode == "ok" {
				if err != nil || len(feed.Items) != 1 {
					t.Fatal(feed, err)
				}
			} else if err == nil {
				t.Fatal("incomplete snapshot accepted")
			}
		})
	}
}
func TestReconcile(t *testing.T) {
	rows, _ := sample().Rows(3*time.Minute, observed)
	old := rows[0]
	next := old
	later := old.ValidUntil.Add(time.Hour)
	next.ValidUntil = &later
	if !reconcile(next, old).ValidUntil.Equal(*old.ValidUntil) {
		t.Fatal("replay extended validity")
	}
	next.Facts = "occupied"
	bad := reconcile(next, old)
	if bad.Reason != "conflict" || reconcile(old, bad).At(observed).Eligible {
		t.Fatal("same time conflict lost")
	}
	future := observed.Add(time.Minute)
	next = old
	next.ObservedAt = &future
	if !reconcile(next, bad).At(future).Eligible {
		t.Fatal("new observation failed to recover")
	}
}
func disposablePostGIS(t *testing.T) *pgxpool.Pool {
	t.Helper()
	// This opt-in test runs in its own schema on a disposable local PostGIS.
	dsn := os.Getenv("TDX_TEST_DATABASE")
	if dsn == "" {
		t.Skip("set TDX_TEST_DATABASE for isolated PostGIS integration")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnConfig.Host != "127.0.0.1" || cfg.ConnConfig.Database != "tdx_test" {
		t.Fatal("requires local disposable tdx_test")
	}
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("tdx_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") })
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
func TestPostGISMap(t *testing.T) {
	ctx := context.Background()
	pool := disposablePostGIS(t)
	s := sample()
	for n := 0; n < 2; n++ {
		if _, err := ImportMap(ctx, pool, s, time.Minute, observed); err != nil {
			t.Fatal(err)
		}
	}
	var tables []string
	err := pool.QueryRow(ctx, `SELECT array_agg(tablename::text ORDER BY tablename)
		FROM pg_tables WHERE schemaname = current_schema()`).Scan(&tables)
	if err != nil || !reflect.DeepEqual(tables, []string{"tdx_tainan_batch_v1", "tdx_tainan_map_v1"}) {
		t.Fatalf("unexpected tables after map import: %v (%v)", tables, err)
	}
	bounds := Bounds{120.2, 22.98, 120.21, 23}
	read := func(at time.Time) MapResult {
		t.Helper()
		r, e := Query(ctx, pool, bounds, at)
		if e != nil || len(r.Spots) != 1 || len(r.Segments) != 1 {
			t.Fatalf("%+v %v", r, e)
		}
		return r
	}
	if !read(observed).Spots[0].Eligible || read(observed.Add(time.Minute)).Spots[0].Eligible {
		t.Fatal("SQL read expiry")
	}
	s.LiveSpots.Items[0].SpotStatus = integer(1)
	if _, err := ImportMap(ctx, pool, s, time.Minute, observed); err != nil {
		t.Fatal(err)
	}
	if read(observed).Spots[0].Reason != "conflict" {
		t.Fatal("conflicting source replay")
	}
	s.LiveSpots.SourceTime = observed.Add(-time.Hour).Format(time.RFC3339)
	if _, err := ImportMap(ctx, pool, s, time.Minute, observed); err == nil {
		t.Fatal("regressing import committed")
	}
	if read(observed).Spots[0].Reason != "conflict" {
		t.Fatal("rollback did not preserve state")
	}
	// A conflicting slot disappears from the map and returns with an old vacancy.
	s = sample()
	s.StaticSpots.Items[0].Position = Point{}
	if _, err := ImportMap(ctx, pool, s, time.Minute, observed); err != nil {
		t.Fatal(err)
	}
	missing, err := Query(ctx, pool, bounds, observed)
	if err != nil || len(missing.Spots) != 0 {
		t.Fatal("hidden point visible", err)
	}
	s = sample()
	if _, err := ImportMap(ctx, pool, s, time.Minute, observed); err != nil {
		t.Fatal(err)
	}
	if read(observed).Spots[0].Eligible {
		t.Fatal("old vacancy resurrected after missing geometry")
	}
	later := observed.Add(10 * time.Second)
	s.LiveSpots.SourceTime = later.Format(time.RFC3339)
	s.LiveSpots.Items[0].DataCollectTime = s.LiveSpots.SourceTime
	if _, err := ImportMap(ctx, pool, s, time.Minute, later); err != nil || !read(later).Spots[0].Eligible {
		t.Fatal("new confirmed status should restore eligibility", err)
	}
	req := httptest.NewRequest("GET", "/api/v2/spots?bbox=120.2,22.98,120.21,23", nil)
	w := httptest.NewRecorder()
	Handler(pool)(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, query := range []string{"", "NaN,0,1,1", "1,0,-1,1"} {
		w = httptest.NewRecorder()
		Handler(pool)(w, httptest.NewRequest("GET", "/?bbox="+query, nil))
		if w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
}

func TestMapImportPreservesExpiredWatch(t *testing.T) {
	ctx := context.Background()
	pool := disposablePostGIS(t)
	s := sample()
	if _, err := Import(ctx, pool, s, time.Minute, observed); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tdx_tainan_watches(id, owner, spot_id, expires_at)
		VALUES ($1, 'test', $2, $3)`, firstWatch, originalID, observed.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportMap(ctx, pool, s, time.Minute, observed); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM tdx_tainan_watches WHERE id=$1)", firstWatch).Scan(&exists); err != nil || !exists {
		t.Fatalf("map import removed an internal watch: %v", err)
	}
}
