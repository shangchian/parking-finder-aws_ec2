package tdx

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Both layers share the city import transaction, while their delivery sequences are independent.
func TestSharedStoreRecovery(t *testing.T) {
	for _, scenario := range []string{"failure_in_second_batch", "concurrent_readers"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			pool := disposablePostGIS(t)
			spool := t.TempDir()
			mirror := httptest.NewServer(http.FileServer(http.Dir(spool)))
			defer mirror.Close()
			publish := func(layer string, seq int64, s Snapshot) {
				t.Helper()
				packet, err := NewSharedLayer(seq, splitForTest(s, layer))
				if err != nil {
					t.Fatal(err)
				}
				if err = PublishSharedLayer(spool, packet); err != nil {
					t.Fatal(err)
				}
			}
			apply := func(layer string, at time.Time) (int, error) {
				return CatchUpSharedLayer(ctx, pool, mirror.Client(), mirror.URL, layer, at)
			}
			registered := streetSnapshot(0, 2)
			publish("spot", 1, registered)
			publish("segment", 1, registered)
			for _, layer := range []string{"spot", "segment"} {
				if n, e := apply(layer, observed); n != 1 || e != nil {
					t.Fatal("bootstrap", layer, n, e)
				}
			}
			at := observed.Add(8 * time.Second)
			owner := bytes.Repeat([]byte{3}, 32)
			api := watchAPI{pool, func() time.Time { return observed }}
			if e := PairPush(ctx, pool, "android", hex.EncodeToString(owner)); e != nil {
				t.Fatal(e)
			}
			body, _ := json.Marshal(map[string]any{"platform": "android", "bundle": internalBundle, "token": "lab-shared-store-only-device", "revision": 1})
			if _, code, e := api.device(ctx, httptest.NewRequest("PUT", "/", bytes.NewReader(body)), owner); e != nil || code != 204 {
				t.Fatal(code, e)
			}
			body, _ = json.Marshal(watch{firstWatch, originalID, observed.Add(30 * time.Minute)})
			if _, code, e := api.create(ctx, httptest.NewRequest("POST", "/", bytes.NewReader(body)), owner); e != nil || code != 201 {
				t.Fatal(code, e)
			}
			publish("spot", 2, streetSnapshot(5, 1))
			readState := func() (spot, segment int64, reason string, queued int) {
				t.Helper()
				var err error
				spot, err = SharedCursor(ctx, pool, "spot")
				if err != nil {
					t.Fatal(err)
				}
				segment, err = SharedCursor(ctx, pool, "segment")
				if err != nil {
					t.Fatal(err)
				}
				err = pool.QueryRow(ctx, "SELECT record->>'reason',(SELECT count(*) FROM tdx_push_outbox) FROM tdx_tainan_map_v1 WHERE id=$1", originalID).Scan(&reason, &queued)
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if scenario == "failure_in_second_batch" {
				// Network, checksum and snapshot validation succeed. Its regressed
				// SQL watermark fails after sequence 2 already ran its watch SQL.
				publish("spot", 3, streetSnapshot(4, 2))
				if n, e := apply("spot", at); n != 0 || e == nil {
					t.Fatalf("partially committed invalid catch-up: %d %v", n, e)
				}
				if s, r, reason, queued := readState(); s != 1 || r != 1 || reason != "vacant" || queued != 0 {
					t.Fatalf("rollback left %d %d %s %d", s, r, reason, queued)
				}
				var noEvent bool
				if e := pool.QueryRow(ctx, "SELECT event_id IS NULL FROM tdx_tainan_watches WHERE id=$1", firstWatch).Scan(&noEvent); e != nil || !noEvent {
					t.Fatal("watch update escaped rollback", e)
				}
				return
			}
			road := streetSnapshot(5, 1)
			road.LiveSegments.SourceTime = at.Format(time.RFC3339)
			road.LiveSegments.Items[0].DataCollectTime = road.LiveSegments.SourceTime
			publish("segment", 2, road)
			start := make(chan struct{})
			type result struct {
				layer string
				n     int
				err   error
			}
			results := make(chan result, 8)
			var wg sync.WaitGroup
			for _, layer := range []string{"spot", "segment", "spot", "segment", "spot", "segment", "spot", "segment"} {
				wg.Add(1)
				go func(layer string) {
					defer wg.Done()
					<-start
					count, err := apply(layer, at)
					results <- result{layer, count, err}
				}(layer)
			}
			close(start)
			wg.Wait()
			close(results)
			applied := map[string]int{}
			for r := range results {
				if r.err != nil {
					t.Fatal(r.err)
				}
				applied[r.layer] += r.n
			}
			if applied["spot"] != 1 || applied["segment"] != 1 {
				t.Fatalf("concurrent consumers applied %v", applied)
			}
			if s, r, reason, queued := readState(); s != 2 || r != 2 || reason != "occupied" || queued != 1 {
				t.Fatalf("unexpected final state: %d %d %s %d", s, r, reason, queued)
			}
		})
	}
}
