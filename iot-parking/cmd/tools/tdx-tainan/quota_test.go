package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"iot-parking/internal/tdx"
)

func quotaHeaders(left int) http.Header {
	h := http.Header{}
	h.Set("X-RateLimit-Limit-Minute", "5")
	h.Set("X-RateLimit-Remaining-Minute", strconv.Itoa(left))
	return h
}
func paidPage(t *testing.T, b *minuteBudget, at time.Time, h http.Header) {
	t.Helper()
	if wake, err := b.reserve(at, at, false, 1); err != nil || !wake.IsZero() {
		t.Fatal(wake, err)
	}
	b.receive(at, at, at, "spot", "0", 200, h)
}

func TestQuotaUsesTotalCapacityAndAlternatesOnSecondConsecutiveWindow(t *testing.T) {
	b := newMinuteBudget(time.Minute, nil)
	start := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	now := start
	// Returning three remaining after one of our requests means four usable.
	paidPage(t, b, now, quotaHeaders(3))
	paidPage(t, b, now, quotaHeaders(2))
	if b.estimate != 4 {
		t.Fatalf("remaining confused with window capacity: %d", b.estimate)
	}
	for i := 1; i <= 2; i++ {
		now = start.Add(time.Duration(i) * time.Minute)
		b.advance(now)
		if b.mode() != "normal" {
			t.Fatal("switched before two closed low windows")
		}
		paidPage(t, b, now, quotaHeaders(2))
		paidPage(t, b, now, quotaHeaders(1))
		if b.start("segment", now.Add(30*time.Second)) {
			t.Fatal("road would consume its only credit on an incomplete snapshot")
		}
	}
	for i, selected := range []string{"segment", "spot", "segment", "spot"} {
		now = start.Add(time.Duration(i+3) * time.Minute)
		b.advance(now)
		if b.owner(now) != selected || b.mode() != "alternating" {
			t.Fatalf("unexpected selection at %d: %s", i, b.owner(now))
		}
		chooseSpot := b.start("spot", now)
		if chooseSpot != (selected == "spot") {
			t.Fatal("wrong spot admission")
		}
		b.finish("spot", now)
		if b.start("segment", now.Add(30*time.Second)) != (selected == "segment") {
			t.Fatal("wrong road admission")
		}
		capacity := 3
		if i >= 2 {
			capacity = 4
		}
		paidPage(t, b, now, quotaHeaders(capacity-1))
		paidPage(t, b, now, quotaHeaders(capacity-2))
	}
	b.advance(now.Add(time.Minute))
	if b.mode() != "normal" {
		t.Fatal("did not resume after two completed four-credit windows")
	}
}

func TestWindowEvidenceAndSharedBackoff(t *testing.T) {
	start := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	b := newMinuteBudget(time.Minute, nil)
	paidPage(t, b, start, quotaHeaders(2))
	b.advance(start.Add(time.Minute))
	unknown := quotaHeaders(0)
	unknown.Set("X-RateLimit-Remaining-Minute", "unknown")
	paidPage(t, b, start.Add(time.Minute), unknown)
	if b.estimate != -1 || b.available != 4 {
		t.Fatal("bad headers invented evidence")
	}
	now := start.Add(2 * time.Minute)
	paidPage(t, b, now, quotaHeaders(2))
	b.advance(now.Add(time.Minute))
	if b.mode() != "normal" || b.low != 1 {
		t.Fatal("unknown window counted as consecutive")
	}
	// A late response even with remaining=0 cannot empty a fresh minute.
	now = now.Add(2*time.Minute - time.Millisecond)
	if _, err := b.reserve(now, now, false, 1); err != nil {
		t.Fatal(err)
	}
	b.receive(now, now, now.Add(time.Second), "spot", "0", 200, quotaHeaders(0))
	if b.estimate != -1 || b.available != 4 || !b.uncertain {
		t.Fatalf("stale header charged the wrong window: %+v", b)
	}
	if b.mode() != "normal" {
		t.Fatal("missing windows supplied fake proof")
	}
	// Both gate states respect the longest global cooldown. A numeric zero is
	// immediate. An omitted Retry-After is a real minute, not an instant retry.
	now = now.Add(2 * time.Minute).Truncate(time.Minute)
	for _, tc := range []struct {
		raw   string
		until time.Time
	}{{"0", now}, {"", now.Add(time.Minute)}, {now.Add(2 * time.Minute).Format(http.TimeFormat), now.Add(2 * time.Minute)}, {"1", now.Add(2 * time.Minute)}} {
		h := http.Header{}
		if tc.raw != "" {
			h.Set("Retry-After", tc.raw)
		}
		b.receive(now, now, now, "segment", "0", 429, h)
		if !b.blocked.Equal(tc.until) {
			t.Fatalf("Retry-After %q: %v", tc.raw, b.blocked)
		}
	}
	if b.start("spot", now) || b.start("segment", now.Add(30*time.Second)) {
		t.Fatal("other layer bypassed 429")
	}
	wake, err := b.reserve(now, now, true, 1)
	if err != nil || !wake.Equal(b.blocked) {
		t.Fatal("static feeds bypassed 429", wake, err)
	}
}

func TestLocalBudgetWithoutHeadersAndImmediateRetry(t *testing.T) {
	at := time.Date(2026, 11, 27, 7, 12, 0, 0, time.UTC)
	b := newMinuteBudget(time.Minute, nil)
	for i := 0; i < 5; i++ {
		if wake, err := b.reserve(at, at, false, 1); err != nil || !wake.IsZero() {
			t.Fatal("early exhaustion")
		}
		h := http.Header{}
		if i%2 == 0 {
			h.Set("Retry-After", "0")
			b.receive(at, at, at, "spot", "0", 429, h)
		} else {
			b.receive(at, at, at, "spot", "0", 200, h)
		}
	}
	if _, err := b.reserve(at, at, false, 1); err != errQuotaSlot || b.attempts != 5 || b.estimate != -1 {
		t.Fatal("unbounded unobserved retries")
	}
	if _, err := b.reserve(at.Add(time.Minute), at, false, 1); err != errQuotaSlot {
		t.Fatal("stale dynamic round was backfilled")
	}
}

func TestStaticPairAcrossCreditWindows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	period := 100 * time.Millisecond
	start := alignedSlot(time.Now(), period, 0)
	if !waitForSlot(ctx, start) {
		t.Fatal(ctx.Err())
	}
	b := newMinuteBudget(period, nil)
	var calls, windows []string
	raw := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		key := feedName(req.URL.Path) + "/" + req.URL.Query().Get("$skip")
		calls = append(calls, key)
		windows = append(windows, time.Now().UTC().Truncate(period).String())
		items := "[]"
		if req.URL.Query().Get("$skip") == "0" {
			items = `[{"ParkingSegmentID":"0731","ParkingSpotID":"0731-031-2"}]`
			if feedName(req.URL.Path) == "ParkingSegment" {
				items = `[{"ParkingSegmentID":"0731"}]`
			}
		}
		body := fmt.Sprintf(`{"SrcUpdateTime":%q,"AuthorityCode":"TNN","Items":%s}`, start.Format(time.RFC3339), items)
		return &http.Response{StatusCode: 200, Header: quotaHeaders(0), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	g := governedPages{upstream: raw, budget: b, started: start}
	c := tdx.Collector{Client: g, BaseURL: "https://tdx.test", DeferPageRetry: g.deferRetry}
	old := tdx.StaticCache{Fetched: time.Now().Add(-4*time.Hour - time.Second)}
	got, err := c.MapStatic(ctx, old)
	if err != nil || !got.Usable() {
		t.Fatal("stale pair could not refresh across windows", err)
	}
	if strings.Join(calls, ",") != "ParkingSpot/0,ParkingSpot/1,ParkingSegment/0,ParkingSegment/1" {
		t.Fatal(calls)
	}
	for i := 1; i < len(windows); i++ {
		if windows[i] == windows[i-1] {
			t.Fatal("static calls violated shared exhaustion", windows)
		}
	}
	if _, err = c.MapStatic(ctx, got); err != nil || len(calls) != 4 {
		t.Fatal("fresh static was refetched", err)
	}
}

func TestCrossWindow429ReleasesWorkerForNextSlot(t *testing.T) {
	at := time.Now().UTC()
	b := newMinuteBudget(time.Minute, nil)
	var calls int
	raw := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		h := http.Header{}
		h.Set("Retry-After", "70")
		return &http.Response{StatusCode: 429, Header: h, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	c := governedPages{upstream: raw, budget: b, started: at}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	col := tdx.Collector{Client: c, BaseURL: "https://tdx.test", DeferPageRetry: c.deferRetry}
	_, err := col.MapLayer(ctx, "segment", tdx.StaticCache{})
	if err == nil || ctx.Err() != nil || calls != 1 || b.blocked.Before(at.Add(70*time.Second)) {
		t.Fatalf("expected immediate release plus shared deadline: calls %d, %v, %v", calls, err, ctx.Err())
	}
	for _, name := range []string{"ParkingSpot", "ParkingSegment"} {
		r, _ := http.NewRequest("GET", "https://tdx.test/"+name+"/City/Tainan", nil)
		if c.deferRetry(r, b.blocked) {
			t.Fatal("static retry must retain cross-window progress")
		}
	}
}

func TestSlowSegmentHeaderCannotHoldNextSpotSlot(t *testing.T) {
	const period = 320 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	source := time.Now().UTC().Format(time.RFC3339)
	feed := tdx.Feed{Authority: "TNN", SourceTime: source, Items: []tdx.Item{{ParkingSegmentID: "0731"}}}
	cache := tdx.StaticCache{Fetched: time.Now(), Spots: feed, Segments: feed}
	roadCancelled := make(chan time.Time, 1)
	spotAfterRoad := make(chan time.Time, 1)
	var sawSlowRoad bool
	// Calls are serialized by the shared admission gate. Complete spot bodies
	// must remain readable after headers; generating its valid tail proves this.
	raw := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		feed := feedName(r.URL.Path)
		if feed == "ParkingSegmentAvailability" {
			sawSlowRoad = true
			deadline, ok := r.Context().Deadline()
			if !ok || !deadline.Equal(deadline.Truncate(period)) {
				return nil, fmt.Errorf("missing segment boundary deadline")
			}
			<-r.Context().Done()
			select {
			case roadCancelled <- deadline:
			default:
			}
			return nil, r.Context().Err()
		}
		skip := r.URL.Query().Get("$skip")
		items := "[]"
		if skip == "0" {
			items = `[{"ParkingSegmentID":"0731","ParkingSpotID":"0731-031-2"}]`
		} else if sawSlowRoad {
			select {
			case spotAfterRoad <- time.Now():
			default:
			}
		}
		body := fmt.Sprintf(`{"SrcUpdateTime":%q,"AuthorityCode":"TNN","Items":%s}`, source, items)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	done := make(chan error, 1)
	go func() {
		done <- watchMapLayers(ctx, tdx.Collector{Client: raw, BaseURL: "https://tdx.test"}, func(context.Context) (grant, error) { return grant{AccessToken: "test", Expires: 3600}, nil }, &cache, "", io.Discard, period)
	}()
	defer func() { cancel(); <-done }()
	var boundary time.Time
	select {
	case boundary = <-roadCancelled:
	case <-ctx.Done():
		t.Fatal("road header did not yield", ctx.Err())
	}
	select {
	case at := <-spotAfterRoad:
		if at.Before(boundary) || !at.Before(boundary.Add(period/2)) {
			t.Fatalf("next spot tail at %s vs slot %s", at, boundary)
		}
	case <-ctx.Done():
		t.Fatal("next spot could not get both pages", ctx.Err())
	}
}
