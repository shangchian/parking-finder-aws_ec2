package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"iot-parking/internal/tdx"
)

func TestIndependentScheduleSlots(t *testing.T) {
	slot := time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC)
	period := time.Minute
	for _, tc := range []struct {
		layer                        string
		finished, retry, expectedEnd time.Duration
	}{
		{"spot", time.Second, 0, period},
		{"spot", period, 0, period},
		{"spot", period + time.Millisecond, 0, 2 * period},
		{"spot", 2*period + 3*time.Second, 0, 3 * period},
		{"spot", -period, 0, period}, // a backwards wall clock never repeats a slot
		{"spot", 3 * period, 10*period + time.Second, 11 * period},
		{"segment", 3 * period, 10*period + time.Second, 10*period + period/2},
		{"segment", 3 * period, 3*period + time.Second, 3*period + period/2},
	} {
		got := nextLayerSlot(tc.layer, slot, slot.Add(tc.finished), slot.Add(tc.retry), period)
		if !got.Equal(slot.Add(tc.expectedEnd)) {
			t.Errorf("%+v gave %s", tc, got)
		}
	}
	for _, sec := range []int{0, 12, 30, 45} {
		start := slot.Add(time.Duration(sec) * time.Second)
		if got := alignedSlot(start, period, 30*time.Second); got.Second() != 30 || got.Before(start) {
			t.Fatal("incorrect segment launch phase", got)
		}
	}
}

func TestMissedSpotSlotsAreNotReplayed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	period := 100 * time.Millisecond
	launch := time.Now().Add(-8 * period)
	var log bytes.Buffer
	var starts int
	run := func(ctx context.Context, layer string, _ *slog.Logger, started time.Time) (time.Time, error) {
		starts++
		if starts == 1 {
			// Running across two whole slots may only yield one later callback.
			time.Sleep(2*period + period/3)
		} else {
			cancel()
		}
		return time.Time{}, nil
	}
	err := runLayerSchedule(ctx, "spot", launch, period, slog.New(slog.NewJSONHandler(&log, nil)), run, nil)
	if err != nil || starts != 2 {
		t.Fatalf("starts %d: %v", starts, err)
	}
	dec := json.NewDecoder(&log)
	var slots []time.Time
	var skipped int
	for dec.More() {
		var e struct {
			Msg       string
			Slots     int
			Scheduled time.Time `json:"scheduled_at"`
		}
		if err := dec.Decode(&e); err != nil {
			t.Fatal(err)
		}
		if e.Msg == "tdx.schedule_skipped" {
			skipped += e.Slots
		}
		if e.Msg == "tdx.snapshot_started" {
			slots = append(slots, e.Scheduled)
		}
	}
	if len(slots) != 2 || slots[1].Sub(slots[0]) < 3*period || skipped < 8 {
		t.Fatalf("unexpected schedule %v, %d skips", slots, skipped)
	}
}

func TestConcurrentMapInputsRefreshOnlyOnce(t *testing.T) {
	source := time.Now().UTC().Format(time.RFC3339)
	var tokens, requests atomic.Int32
	cachePath := filepath.Join(t.TempDir(), "static.json")
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer test" {
			return nil, fmt.Errorf("incorrect token")
		}
		items := `[]`
		if r.URL.Query().Get("$skip") == "0" {
			items = `[{"ParkingSegmentID":"0731","ParkingSpotID":"0731-031-2"}]`
		}
		body := fmt.Sprintf(`{"SrcUpdateTime":%q,"AuthorityCode":"TNN","VersionID":1,"Items":%s}`, source, items)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	var session mapSession
	fetch := func(context.Context) (grant, error) {
		tokens.Add(1)
		return grant{AccessToken: "test", Expires: 3600}, nil
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	const readers = 8
	errs := make(chan error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			in, _, err := session.prepare(context.Background(), tdx.Collector{Client: client, BaseURL: "http://tdx.test"}, fetch, cachePath)
			if err == nil && !in.static.Usable() {
				err = fmt.Errorf("incomplete shared static pair")
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	cache, err := os.ReadFile(cachePath)
	if err != nil || !json.Valid(cache) || requests.Load() != 4 || tokens.Load() != 1 {
		t.Fatalf("cache written %v, requests %d, tokens %d", err, requests.Load(), tokens.Load())
	}
	session.unauthorized("previous-token")
	if session.inputs.expires.IsZero() {
		t.Fatal("old in-flight worker revoked a newer grant")
	}
	session.unauthorized("test")
	_, hit, err := session.prepare(context.Background(), tdx.Collector{}, fetch, cachePath)
	if err != nil || !hit || tokens.Load() != 2 || requests.Load() != 4 {
		t.Fatal("should renew only the rejected grant")
	}
}

func TestRateLimitDeadlineSurvivesInterruptedRound(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name     string
		headers  []string
		expected time.Duration
	}{
		{"next round after long seconds", []string{"600"}, 10 * time.Minute},
		{"HTTP date", []string{now.Add(8 * time.Minute).Format(http.TimeFormat)}, 8 * time.Minute},
		{"missing header fallback", []string{""}, time.Minute},
		{"immediate retry then long final denial", []string{"0", "0", "720"}, 12 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			n := 0
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				header := http.Header{"Retry-After": {tc.headers[n]}}
				n++
				return &http.Response{StatusCode: 429, Header: header, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			var notBefore time.Time
			c := tdx.Collector{Client: client, BaseURL: "http://tdx.test", RetryNotBefore: func(until time.Time) {
				notBefore = until
				if n == len(tc.headers) && n < 3 {
					cancel() // equivalent to this round's three-minute deadline
				}
			}}
			_, err := c.MapLayer(ctx, "segment", tdx.StaticCache{})
			if err == nil || n != len(tc.headers) {
				t.Fatalf("did not end the round after %d attempts: %v", n, err)
			}
			diff := notBefore.Sub(now.Add(tc.expected))
			if diff.Abs() > time.Second {
				t.Fatalf("retry deadline %v from expected", diff)
			}
			// A new round must honor longer delays before making a new request.
			for _, layer := range []string{"spot", "segment"} {
				next := nextLayerSlot(layer, now, now.Add(3*time.Minute), notBefore, time.Minute)
				if next.Before(notBefore) {
					t.Fatalf("%s next %v before rate limit %v", layer, next, notBefore)
				}
			}
		})
	}
}
