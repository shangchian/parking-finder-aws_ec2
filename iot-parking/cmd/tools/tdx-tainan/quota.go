package main

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"iot-parking/internal/tdx"
)

const localMinuteLimit = 5

var errQuotaSlot = errors.New("TDX page deferred to next scheduled layer slot")

// minuteBudget is shared by both dynamic feeds and both static feeds. The wire
// semaphore is held only from admission to response headers, never over a wait
// for credits/backoff, decoding, publication or SQL.
type minuteBudget struct {
	mu     sync.Mutex
	wire   chan struct{}
	period time.Duration
	log    *slog.Logger

	window, blocked, alternatingSince, spotActive time.Time
	attempts, successes, available                int
	estimate                                      int // -1 when the gateway hasn't supplied usable evidence
	uncertain                                     bool
	low, high                                     int
}

func newMinuteBudget(period time.Duration, log *slog.Logger) *minuteBudget {
	return &minuteBudget{period: period, log: log, wire: make(chan struct{}, 1)}
}

func (b *minuteBudget) mode() string {
	if !b.alternatingSince.IsZero() {
		return "alternating"
	}
	return "normal"
}

func (b *minuteBudget) owner(window time.Time) string {
	if b.alternatingSince.IsZero() {
		return ""
	}
	if (window.Sub(b.alternatingSince)/b.period)%2 == 0 {
		return "segment"
	}
	return "spot"
}

// Advance only on a wall-time boundary. Never fabricate observations for
// skipped windows or count an early response's remaining value as capacity.
func (b *minuteBudget) advance(now time.Time) {
	next := now.UTC().Truncate(b.period)
	if !b.window.IsZero() && !next.After(b.window) {
		return
	}
	if !b.window.IsZero() {
		estimate := b.estimate
		if b.uncertain {
			estimate = -1
		}
		switch {
		case estimate < 0:
			b.low, b.high = 0, 0
		case estimate <= 3:
			b.low++
			b.high = 0
		default:
			b.high++
			b.low = 0
		}
		if next.Sub(b.window) != b.period {
			b.low, b.high = 0, 0
		}
		if b.alternatingSince.IsZero() && b.low >= 2 {
			b.alternatingSince = next
		}
		if !b.alternatingSince.IsZero() && b.high >= 2 {
			b.alternatingSince = time.Time{}
		}
		if b.log != nil {
			b.log.Info("tdx.quota_window", "minute", b.window, "attempts", b.attempts, "successes", b.successes, "estimated_capacity", estimate, "low_streak", b.low, "high_streak", b.high, "mode", b.mode(), "next_minute", next, "selected_layer", b.owner(next))
		}
	}
	b.window = next
	b.attempts, b.successes, b.available, b.estimate, b.uncertain = 0, 0, localMinuteLimit, -1, false
}

func (b *minuteBudget) start(layer string, at time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.advance(at)
	owner := b.owner(b.window)
	reason := ""
	switch {
	case owner != "" && owner != layer:
		reason = "alternate_layer"
	case b.blocked.After(at.Add(min(time.Second, b.period/2))):
		reason = "global_backoff"
	case b.available < 2:
		reason = "incomplete_batch_budget"
	case layer == "segment" && b.spotActive.Equal(b.window):
		reason = "spot_active"
	}
	if reason != "" {
		if b.log != nil {
			b.log.Info("tdx.quota_skip", "layer", layer, "minute", b.window, "reason", reason, "available", b.available, "retry_not_before", b.blocked)
		}
		return false
	}
	if layer == "spot" {
		b.spotActive = b.window
	}
	return true
}
func (b *minuteBudget) finish(layer string, at time.Time) {
	if layer != "spot" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.spotActive.Equal(at.UTC().Truncate(b.period)) {
		b.spotActive = time.Time{}
	}
}

type governedPages struct {
	upstream tdx.PageClient
	budget   *minuteBudget
	started  time.Time
}

func (c governedPages) deferRetry(r *http.Request, until time.Time) bool {
	feed := feedName(r.URL.Path)
	deferRound := !staticMapFeed(feed) && !until.Before(c.started.UTC().Truncate(c.budget.period).Add(c.budget.period))
	if deferRound && c.budget.log != nil {
		c.budget.log.Info("tdx.quota_deferred", "feed", feed, "skip", r.URL.Query().Get("$skip"), "started_minute", c.started.UTC().Truncate(c.budget.period), "retry_not_before", until.UTC(), "reason", "retry_after_crosses_window")
	}
	return deferRound
}

func staticMapFeed(feed string) bool { return feed == "ParkingSpot" || feed == "ParkingSegment" }

func feedName(path string) string {
	feed := strings.TrimSuffix(path, "/City/Tainan")
	return feed[strings.LastIndexByte(feed, '/')+1:]
}

// reserve returns a wake time only for a live request that can safely wait.
// An unfinished dynamic batch that outlives its slot is discarded; the next
// eligible fixed slot refetches it from offset zero with the normal version check.
func (b *minuteBudget) reserve(now, started time.Time, static bool, minimum int) (time.Time, error) {
	b.advance(now)
	if now.Before(b.window) {
		return b.window, nil
	}
	if !static && !b.window.Equal(started.UTC().Truncate(b.period)) {
		return time.Time{}, errQuotaSlot
	}
	if now.Before(b.blocked) {
		if !static && !b.blocked.Before(b.window.Add(b.period)) {
			return time.Time{}, errQuotaSlot
		}
		return b.blocked, nil
	}
	if b.available < minimum {
		if !static {
			return time.Time{}, errQuotaSlot
		}
		return b.window.Add(b.period), nil
	}
	b.attempts++
	b.available--
	return time.Time{}, nil
}

func rateNumber(h http.Header, specific, generic string) (int, bool) {
	for _, key := range []string{specific, generic} {
		if raw := h.Get(key); raw != "" {
			n, err := strconv.Atoi(raw)
			return n, err == nil && n >= 0
		}
	}
	return 0, false
}

func (b *minuteBudget) receive(admitted, sent, received time.Time, feed, skip string, status int, h http.Header) {
	b.advance(received)
	if status == http.StatusTooManyRequests {
		d, _ := tdx.RetryDelay(h.Get("Retry-After"), received)
		if deadline := received.Add(d); deadline.After(b.blocked) {
			b.blocked = deadline
		}
	}
	left, known := rateNumber(h, "X-Ratelimit-Remaining-Minute", "Ratelimit-Remaining")
	limit, hasLimit := rateNumber(h, "X-Ratelimit-Limit-Minute", "Ratelimit-Limit")
	if (h.Get("X-Ratelimit-Limit-Minute") != "" || h.Get("Ratelimit-Limit") != "") && !hasLimit || hasLimit && left > limit {
		known = false
	}
	same := admitted.UTC().Truncate(b.period).Equal(b.window) && sent.UTC().Truncate(b.period).Equal(b.window) && received.UTC().Truncate(b.period).Equal(b.window)
	if same && known && b.period == time.Minute && h.Get("Date") != "" {
		date, e := http.ParseTime(h.Get("Date"))
		known = e == nil && date.UTC().Truncate(time.Minute).Equal(b.window)
	}
	if !same {
		// The gateway may have charged either side of the boundary. Reserve
		// one credit conservatively and don't train on this ambiguous window.
		b.available = max(0, b.available-1)
		b.uncertain = true
	} else {
		if status == http.StatusOK {
			b.successes++
		}
		if status != http.StatusOK && status != http.StatusTooManyRequests {
			b.uncertain = true
		}
		if known {
			b.available = min(b.available, left)
			observed := min(localMinuteLimit, b.successes+min(left, localMinuteLimit))
			if hasLimit {
				observed = min(observed, limit)
			}
			if b.estimate < 0 || observed < b.estimate {
				b.estimate = observed
			}
		}
	}
	if b.log != nil {
		b.log.Info("tdx.quota_request", "started", sent, "received", received, "minute", sent.UTC().Truncate(b.period), "feed", feed, "skip", skip, "status", status, "remaining", b.available, "gateway_remaining_known", known && same, "gateway_remaining", left, "estimated_capacity", b.estimate, "attempts", b.attempts, "mode", b.mode(), "retry_not_before", b.blocked)
	}
}

func (c governedPages) Do(r *http.Request) (*http.Response, error) {
	feed := feedName(r.URL.Path)
	static := staticMapFeed(feed)
	minimum := 1
	if !static && r.URL.Query().Get("$skip") == "0" {
		minimum = 2
	}
	b := c.budget
	for {
		select {
		case b.wire <- struct{}{}:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		b.mu.Lock()
		now := time.Now().UTC()
		wake, err := b.reserve(now, c.started, static, minimum)
		if err != nil && b.log != nil {
			reason := "window_closed"
			if b.window.Equal(c.started.UTC().Truncate(b.period)) {
				if now.Before(b.blocked) {
					reason = "global_backoff"
				} else {
					reason = "insufficient_credits"
				}
			}
			b.log.Info("tdx.quota_deferred", "feed", feed, "skip", r.URL.Query().Get("$skip"), "minute", b.window, "started_minute", c.started.UTC().Truncate(b.period), "reason", reason)
		}
		b.mu.Unlock()
		if err != nil || !wake.IsZero() {
			<-b.wire
			if err != nil {
				return nil, err
			}
			if !waitForSlot(r.Context(), wake) {
				return nil, r.Context().Err()
			}
			continue
		}
		sent := time.Now().UTC()
		resp, err := c.upstream.Do(r)
		received := time.Now().UTC()
		status := 0
		var h http.Header
		if resp != nil {
			status, h = resp.StatusCode, resp.Header
		}
		b.mu.Lock()
		b.receive(now, sent, received, feed, r.URL.Query().Get("$skip"), status, h)
		b.mu.Unlock()
		<-b.wire
		return resp, err
	}
}

var _ tdx.PageClient = governedPages{}
