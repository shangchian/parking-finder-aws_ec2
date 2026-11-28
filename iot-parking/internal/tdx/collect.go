package tdx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type feedSpec struct{ endpoint, list, order string }

var feeds = []feedSpec{
	{"ParkingSpot", "ParkingSegmentSpots", "ParkingSegmentID,ParkingSpotID"},
	{"ParkingSpotAvailability", "CurbSpotParkingAvailabilities", "ParkingSegmentID,ParkingSpotID"},
	{"ParkingSegment", "ParkingSegments", "ParkingSegmentID"},
	{"ParkingSegmentAvailability", "CurbParkingSegmentAvailabilities", "ParkingSegmentID"},
}

// StaticCache contains public location metadata only.
type StaticCache struct {
	Fetched         time.Time
	Spots, Segments Feed
}

// PageClient sends one data-page request. Watch mode governs its GETs together;
// one-off collectors use their existing HTTP client directly.
type PageClient interface {
	Do(*http.Request) (*http.Response, error)
}

type Collector struct {
	Client         PageClient
	BaseURL, Token string
	PageSize       int
	Timing         *slog.Logger
	// RetryNotBefore lets a periodic caller honor a 429 across round deadlines.
	RetryNotBefore func(time.Time)
	// DeferPageRetry lets a watch discard a dynamic round immediately if its
	// retry would miss the original window. Static and one-off callers may wait.
	DeferPageRetry func(*http.Request, time.Time) bool
}

func (cache *StaticCache) Usable() bool {
	if cache == nil {
		return false
	}
	age := time.Since(cache.Fetched)
	return age >= 0 && age < 4*time.Hour && cache.Spots.Authority == "TNN" && cache.Segments.Authority == "TNN" && len(cache.Spots.Items) > 0 && len(cache.Segments.Items) > 0
}

func (c Collector) Collect(ctx context.Context, cache *StaticCache) (Snapshot, error) {
	var s Snapshot
	targets := []*Feed{&s.StaticSpots, &s.LiveSpots, &s.StaticSegments, &s.LiveSegments}
	useCache := cache.Usable()
	for i, f := range feeds {
		if useCache && i == 0 {
			*targets[i] = cache.Spots
			continue
		}
		if useCache && i == 2 {
			*targets[i] = cache.Segments
			continue
		}
		data, err := c.pages(ctx, f)
		if err != nil {
			return Snapshot{}, fmt.Errorf("%s: %w", f.endpoint, err)
		}
		*targets[i] = data
	}
	if cache != nil && !useCache {
		*cache = StaticCache{time.Now(), s.StaticSpots, s.StaticSegments}
	}
	return s, nil
}

// MapStatic obtains one complete pair of geometry feeds for both map layers.
func (c Collector) MapStatic(ctx context.Context, cache StaticCache) (StaticCache, error) {
	if cache.Usable() {
		return cache, nil
	}
	spots, err := c.pages(ctx, feeds[0])
	if err != nil {
		return StaticCache{}, fmt.Errorf("%s: %w", feeds[0].endpoint, err)
	}
	segments, err := c.pages(ctx, feeds[2])
	if err != nil {
		return StaticCache{}, fmt.Errorf("%s: %w", feeds[2].endpoint, err)
	}
	return StaticCache{Fetched: time.Now(), Spots: spots, Segments: segments}, nil
}

// MapLayer only returns a layer after its final empty page matches its version.
func (c Collector) MapLayer(ctx context.Context, layer string, cache StaticCache) (LayerSnapshot, error) {
	var f feedSpec
	switch layer {
	case "spot":
		f = feeds[1]
	case "segment":
		f = feeds[3]
	default:
		return LayerSnapshot{}, errors.New("invalid map layer")
	}
	live, err := c.pages(ctx, f)
	if err != nil {
		return LayerSnapshot{}, fmt.Errorf("%s: %w", f.endpoint, err)
	}
	s := Snapshot{StaticSegments: cache.Segments}
	if layer == "spot" {
		s.StaticSpots, s.LiveSpots = cache.Spots, live
	} else {
		s.LiveSegments = live
	}
	return LayerSnapshot{Layer: layer, Snapshot: s}, nil
}

// CollectMapLayers emits independent layers in order for a one-off snapshot.
func (c Collector) CollectMapLayers(ctx context.Context, cache *StaticCache, emit func(LayerSnapshot) error) error {
	if cache == nil {
		cache = &StaticCache{}
	}
	static, err := c.MapStatic(ctx, *cache)
	if err != nil {
		return err
	}
	*cache = static
	spot, spotErr := c.MapLayer(ctx, "spot", static)
	if spotErr == nil {
		if err := emit(spot); err != nil {
			return err
		}
	} else if ctx.Err() != nil {
		return spotErr
	}
	segment, err := c.MapLayer(ctx, "segment", static)
	if err != nil {
		return errors.Join(spotErr, err)
	}
	return errors.Join(spotErr, emit(segment))
}

func (c Collector) withFields(fields ...any) Collector {
	if c.Timing != nil {
		c.Timing = c.Timing.With(fields...)
	}
	return c
}

func (c Collector) note(event string, fields ...any) {
	if c.Timing != nil {
		c.Timing.Info(event, fields...)
	}
}

func (c Collector) pages(ctx context.Context, f feedSpec) (Feed, error) {
	c = c.withFields("feed", f.endpoint)
	feed, err := c.withFields("pass", 1).readPages(ctx, f)
	if errors.Is(err, errFeedChanged) && ctx.Err() == nil {
		c.note("tdx.feed_retry", "next_pass", 2)
		return c.withFields("pass", 2).readPages(ctx, f)
	}
	return feed, err
}

var errFeedChanged = errors.New("feed changed during pagination")
var ErrUnauthorized = errors.New("TDX HTTP 401")

func (c Collector) readPages(ctx context.Context, f feedSpec) (Feed, error) {
	var out Feed
	seen := map[string]bool{}
	size := c.PageSize
	if size < 1 {
		size = 100000
	}
	for page := 0; page < 200; page++ {
		q := url.Values{"$top": {strconv.Itoa(size)}, "$skip": {strconv.Itoa(len(out.Items))}, "$orderby": {f.order}, "$format": {"JSON"}}
		req, err := http.NewRequestWithContext(ctx, "GET", c.BaseURL+"/"+f.endpoint+"/City/Tainan?"+q.Encode(), nil)
		if err != nil {
			return out, err
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		pageCollector := c.withFields("page", page+1, "skip", len(out.Items))
		part, err := pageCollector.fetchPage(req, f)
		if err != nil {
			return out, err
		}
		items := part.Items
		source, version, authority := part.SourceTime, part.Version, part.Authority
		if page == 0 {
			out = Feed{SourceTime: source, Authority: authority, Version: version}
		} else if source != out.SourceTime || version != out.Version {
			pageCollector.note("tdx.source_changed", "previous_source", out.SourceTime, "previous_version", out.Version, "source", source, "version", version)
			return Feed{}, errFeedChanged
		}
		newIDs := 0
		for _, i := range items {
			k := key(i.ParkingSegmentID, i.ParkingSpotID)
			if !seen[k] {
				newIDs++
			}
			if i.ParkingSegmentID == "" || (f == feeds[0] || f == feeds[1]) && i.ParkingSpotID == "" {
				return out, fmt.Errorf("missing item identity")
			}
			seen[k] = true
		}
		if len(items) > 0 && newIDs == 0 {
			return out, fmt.Errorf("pagination made no progress")
		}
		out.Items = append(out.Items, items...)
		// The TDX API applies $top to individual parking records. Probe the end
		// explicitly as some feeds cap pages below the requested size.
		if len(items) == 0 {
			if len(out.Items) == 0 {
				return out, fmt.Errorf("empty feed")
			}
			return out, nil
		}
	}
	return out, fmt.Errorf("pagination limit exceeded")
}

// fetchPage accounts for network and decoding separately from any 429 wait.
func (c Collector) fetchPage(req *http.Request, f feedSpec) (Feed, error) {
	for attempt := 1; ; attempt++ {
		started := time.Now()
		res, err := c.Client.Do(req)
		if err != nil {
			c.note("tdx.page", "attempt", attempt, "started", started.UTC(), "elapsed_ms", time.Since(started).Milliseconds(), "outcome", "transport_error")
			return Feed{}, err
		}
		if res.StatusCode == http.StatusOK {
			feed, err := decodePage(res.Body, f)
			res.Body.Close()
			outcome := "ok"
			if err != nil {
				outcome = "invalid_page"
			}
			c.note("tdx.page", "attempt", attempt, "started", started.UTC(), "elapsed_ms", time.Since(started).Milliseconds(), "status", res.StatusCode, "outcome", outcome, "source", feed.SourceTime, "version", feed.Version, "records", len(feed.Items))
			return feed, err
		}
		res.Body.Close()
		c.note("tdx.page", "attempt", attempt, "started", started.UTC(), "elapsed_ms", time.Since(started).Milliseconds(), "status", res.StatusCode, "outcome", "http_error")
		if res.StatusCode == http.StatusUnauthorized {
			return Feed{}, ErrUnauthorized
		}
		if res.StatusCode != http.StatusTooManyRequests {
			return Feed{}, fmt.Errorf("TDX HTTP %d", res.StatusCode)
		}
		waiting := time.Now()
		delay, basis := RetryDelay(res.Header.Get("Retry-After"), waiting)
		if c.RetryNotBefore != nil {
			c.RetryNotBefore(waiting.Add(delay))
		}
		if attempt == 3 || (c.DeferPageRetry != nil && c.DeferPageRetry(req, waiting.Add(delay))) {
			c.note("tdx.retry_deferred", "attempt", attempt, "delay_ms", delay.Milliseconds(), "basis", basis, "retry_not_before", waiting.Add(delay).UTC())
			return Feed{}, fmt.Errorf("TDX HTTP %d", res.StatusCode)
		}
		c.note("tdx.backoff", "attempt", attempt, "status", res.StatusCode, "delay_ms", delay.Milliseconds(), "basis", basis)
		select {
		case <-req.Context().Done():
			c.note("tdx.backoff_end", "attempt", attempt, "elapsed_ms", time.Since(waiting).Milliseconds(), "outcome", "cancelled")
			return Feed{}, req.Context().Err()
		case <-time.After(delay):
			c.note("tdx.backoff_end", "attempt", attempt, "elapsed_ms", time.Since(waiting).Milliseconds(), "outcome", "retry")
		}
	}
}

// RetryDelay interprets the gateway deadline for both the global budget and a page retry.
func RetryDelay(header string, now time.Time) (time.Duration, string) {
	if sec, err := strconv.ParseUint(header, 10, 63); err == nil {
		if sec > math.MaxInt64/uint64(time.Second) {
			return time.Duration(math.MaxInt64), "retry_after"
		}
		return time.Duration(sec) * time.Second, "retry_after"
	}
	if until, err := http.ParseTime(header); err == nil {
		return max(time.Duration(0), until.Sub(now)), "retry_after_date"
	}
	return time.Minute, "default"
}

func decodePage(body io.Reader, f feedSpec) (Feed, error) {
	var envelope map[string]json.RawMessage
	if err := json.NewDecoder(body).Decode(&envelope); err != nil {
		return Feed{}, err
	}
	var result Feed
	if json.Unmarshal(envelope["SrcUpdateTime"], &result.SourceTime) != nil || json.Unmarshal(envelope["AuthorityCode"], &result.Authority) != nil {
		return Feed{}, fmt.Errorf("invalid feed metadata")
	}
	if raw := envelope["VersionID"]; raw != nil {
		if err := json.Unmarshal(raw, &result.Version); err != nil {
			return Feed{}, fmt.Errorf("invalid version identifier")
		}
	}
	data := envelope[f.list]
	if data == nil {
		data = envelope["Items"]
	}
	if err := json.Unmarshal(data, &result.Items); err != nil || result.Items == nil {
		return Feed{}, fmt.Errorf("missing %s/Items list", f.list)
	}
	if result.Authority != "TNN" || instant(result.SourceTime) == nil {
		return Feed{}, fmt.Errorf("invalid source metadata")
	}
	return result, nil
}
