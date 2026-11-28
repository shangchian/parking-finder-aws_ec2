package tdx

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func splitForTest(s Snapshot, layer string) LayerSnapshot {
	if layer == "spot" {
		s.LiveSegments = Feed{}
	} else {
		s.StaticSpots, s.LiveSpots = Feed{}, Feed{}
	}
	return LayerSnapshot{Layer: layer, Snapshot: s}
}

func TestLayerRowsRejectIncompleteOrUnrelatedFeeds(t *testing.T) {
	for _, test := range []struct {
		name, layer string
		change      func(*Snapshot)
	}{
		{"empty spot dynamics", "spot", func(s *Snapshot) { s.LiveSpots.Items = nil }},
		{"missing name catalog", "spot", func(s *Snapshot) { s.StaticSegments = Feed{} }},
		{"other layer mixed in spots", "spot", func(s *Snapshot) { s.LiveSegments = sample().LiveSegments }},
		{"other layer mixed in segments", "segment", func(s *Snapshot) { s.LiveSpots = sample().LiveSpots }},
		{"segment items in spot feed", "spot", func(s *Snapshot) { s.LiveSpots = sample().LiveSegments }},
		{"spot items in segment feed", "segment", func(s *Snapshot) { s.LiveSegments = sample().LiveSpots }},
		{"no visible spot geometry", "spot", func(s *Snapshot) { s.StaticSpots.Items[0].Position = Point{} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := splitForTest(sample(), test.layer).Snapshot
			test.change(&s)
			if _, err := s.rows(test.layer, 3*time.Minute, observed); err == nil {
				t.Fatal("invalid layer accepted")
			}
		})
	}
}

func TestLayerImportsPreserveOtherLayerAndWatches(t *testing.T) {
	ctx := context.Background()
	pool := disposablePostGIS(t)
	const window = 3 * time.Minute
	at := observed.Add(2 * time.Minute)
	old := streetSnapshot(0, 2)
	if _, err := Import(ctx, pool, old, window, observed); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tdx_tainan_watches(id,owner,spot_id,expires_at) VALUES ($1,'test',$2,$3)`,
		firstWatch, originalID, observed.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// xmin includes physical rewrites even if the row's status appears unchanged.
	stored := func(id string) string {
		t.Helper()
		var value string
		if err := pool.QueryRow(ctx, "SELECT xmin::text || record::text FROM tdx_tainan_map_v1 WHERE id=$1", id).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	watermarks := func() []time.Time {
		t.Helper()
		var times []time.Time
		if err := pool.QueryRow(ctx, "SELECT versions FROM tdx_tainan_batch_v1 WHERE singleton").Scan(&times); err != nil || len(times) != 4 {
			t.Fatalf("batch versions = %v, %v", times, err)
		}
		return times
	}
	read := func(when time.Time) MapResult {
		t.Helper()
		got, err := Query(ctx, pool, Bounds{120.2, 22.98, 120.21, 23}, when)
		if err != nil || len(got.Spots) != 1 || len(got.Segments) != 1 {
			t.Fatalf("map = %+v, %v", got, err)
		}
		return got
	}
	// The other three spots disappear from a complete new spot catalog.
	s := sample()
	s.LiveSpots.SourceTime = at.Format(time.RFC3339)
	s.LiveSpots.Items[0].DataCollectTime = s.LiveSpots.SourceTime
	roadID := "tdx:TNN:segment:4:1111"
	road, before := stored(roadID), watermarks()
	spot := splitForTest(s, "spot")
	if n, err := ImportMapLayer(ctx, pool, spot, window, at); err != nil || n != 1 {
		t.Fatalf("spot = %d, %v", n, err)
	}
	versions := watermarks()
	if stored(roadID) != road || !reflect.DeepEqual(versions[2:], before[2:]) || !versions[1].Equal(at) {
		t.Fatalf("spot import changed road or watermarks: %v -> %v", before, versions)
	}
	r := read(at)
	if !r.Spots[0].Eligible || !r.Spots[0].ValidUntil.Equal(at.Add(window)) || r.Segments[0].Available == nil {
		t.Fatalf("partial commit not visible: %+v", r)
	}
	target := stored(originalID)
	roadAt := at.Add(time.Minute)
	s.StaticSegments.SourceTime = roadAt.Format(time.RFC3339)
	s.LiveSegments.SourceTime = s.StaticSegments.SourceTime
	s.LiveSegments.Items[0].DataCollectTime = s.LiveSegments.SourceTime
	s.LiveSegments.Items[0].AvailableSpaces = integer(0)
	if n, err := ImportMapLayer(ctx, pool, splitForTest(s, "segment"), window, roadAt); err != nil || n != 1 {
		t.Fatalf("road = %d, %v", n, err)
	}
	afterRoad := watermarks()
	if target != stored(originalID) || !reflect.DeepEqual(afterRoad[:2], versions[:2]) || !afterRoad[3].Equal(roadAt) {
		t.Fatalf("road import changed spot or watermarks: %v -> %v", versions, afterRoad)
	}
	if _, err := ImportMapLayer(ctx, pool, spot, window, roadAt); err == nil {
		t.Fatal("spot accepted a road-name catalog older than the committed road catalog")
	}
	spot.Snapshot.StaticSegments = s.StaticSegments
	if _, err := ImportMapLayer(ctx, pool, spot, window, roadAt); err != nil || stored(originalID) != target {
		t.Fatalf("replay rewrote the spot: %v", err)
	}
	if r = read(at.Add(window)); r.Spots[0].Eligible || r.Spots[0].Reason != "expired" || *r.Segments[0].Available != 0 {
		t.Fatalf("wrong states at expiry boundary: %+v", r)
	}
	var watch bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM tdx_tainan_watches WHERE id=$1)", firstWatch).Scan(&watch); err != nil || !watch {
		t.Fatalf("split imports affected an internal watch: %v", err)
	}
	// Returning to the previous all-layer importer must respect both watermarks.
	if _, err := ImportMap(ctx, pool, old, window, roadAt); err == nil {
		t.Fatal("older full snapshot bypassed layer watermarks")
	}
	if _, err := ImportMap(ctx, pool, s, window, roadAt); err != nil {
		t.Fatal("compatible full snapshot rejected after rollback", err)
	}
}

func TestConcurrentFirstLayerImports(t *testing.T) {
	ctx := context.Background()
	pool := disposablePostGIS(t)
	s := sample()
	s.LiveSegments.SourceTime = observed.Add(-time.Minute).Format(time.RFC3339)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, layer := range []string{"spot", "segment"} {
		part := splitForTest(s, layer)
		go func() {
			<-start
			_, err := ImportMapLayer(ctx, pool, part, 3*time.Minute, observed)
			results <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	var versions []time.Time
	if err := pool.QueryRow(ctx, "SELECT versions FROM tdx_tainan_batch_v1").Scan(&versions); err != nil || len(versions) != 4 ||
		!versions[1].Equal(observed) || !versions[3].Equal(observed.Add(-time.Minute)) {
		t.Fatalf("lost layer watermarks: %v, %v", versions, err)
	}
	if _, err := ImportMapLayer(ctx, pool, LayerSnapshot{Snapshot: s}, time.Minute, observed); err == nil {
		t.Fatal("untagged envelope was treated as a full import")
	}
	if _, err := ImportMap(ctx, pool, sample(), 3*time.Minute, observed); err != nil {
		t.Fatal("legacy map importer could not resume", err)
	}
}
