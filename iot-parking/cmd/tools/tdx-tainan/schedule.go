package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"iot-parking/internal/tdx"
)

// Cache values are replaced as a whole. Dynamic pages only use a local copy.
type mapInputs struct {
	token   string
	expires time.Time
	static  tdx.StaticCache
}

type refreshResult struct {
	done   chan struct{}
	inputs mapInputs
	hit    bool
	err    error
}

type mapSession struct {
	mu      sync.Mutex
	inputs  mapInputs
	pending *refreshResult
}

func (s *mapSession) prepare(ctx context.Context, c tdx.Collector, fetchToken func(context.Context) (grant, error), cacheFile string) (mapInputs, bool, error) {
	s.mu.Lock()
	inputs := s.inputs
	hit := inputs.static.Usable()
	currentToken := time.Now().Before(inputs.expires)
	if hit && currentToken {
		s.mu.Unlock()
		return inputs, true, nil
	}
	if f := s.pending; f != nil {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return mapInputs{}, false, ctx.Err()
		case <-f.done:
			return f.inputs, f.hit, f.err
		}
	}
	f := &refreshResult{done: make(chan struct{}), hit: hit}
	s.pending = f
	s.mu.Unlock()

	if !currentToken {
		var token grant
		token, f.err = fetchToken(ctx)
		if f.err == nil {
			inputs.token = token.AccessToken
			inputs.expires = time.Now().Add(time.Duration(token.Expires)*time.Second - 30*time.Second)
		}
	}
	if f.err == nil && !hit {
		c.Token = inputs.token
		var static tdx.StaticCache
		static, f.err = c.MapStatic(ctx, inputs.static)
		if f.err == nil && cacheFile != "" {
			f.err = saveStaticCache(&static, cacheFile)
		}
		if f.err == nil {
			inputs.static = static
		}
	}
	if errors.Is(f.err, tdx.ErrUnauthorized) {
		inputs.expires = time.Time{}
	}
	s.mu.Lock()
	if currentToken && s.inputs.token == inputs.token && s.inputs.expires.IsZero() {
		// A concurrent dynamic request rejected this grant during static refresh.
		inputs.expires = time.Time{}
	}
	s.inputs, f.inputs, s.pending = inputs, inputs, nil
	close(f.done)
	s.mu.Unlock()
	return inputs, hit, f.err
}

func (s *mapSession) unauthorized(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inputs.token == token {
		s.inputs.expires = time.Time{}
	}
}

func alignedSlot(now time.Time, period, offset time.Duration) time.Time {
	slot := now.UTC().Truncate(period).Add(offset)
	if slot.Before(now) {
		return slot.Add(period)
	}
	return slot
}

func waitForSlot(ctx context.Context, slot time.Time) bool {
	for {
		delay := time.Until(slot)
		if delay <= 0 {
			return ctx.Err() == nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
			// Compare the wall clock again in case it moved backwards.
		}
	}
}

func recordSkipped(log *slog.Logger, layer string, cycle int, first, next time.Time, period time.Duration) {
	if log != nil && next.After(first) {
		log.Info("tdx.schedule_skipped", "layer", layer, "cycle", cycle, "slots", int64(next.Sub(first)/period), "first_skipped_at", first.UTC(), "next_scheduled_at", next.UTC())
	}
}

func nextLayerSlot(layer string, slot, finished, notBefore time.Time, period time.Duration) time.Time {
	offset := time.Duration(0)
	if layer == "segment" {
		offset = period / 2
	}
	if notBefore.After(finished) {
		finished = notBefore
	}
	next := alignedSlot(finished, period, offset)
	first := slot.Add(period)
	if next.Before(first) {
		return first
	}
	return next
}

func runLayerSchedule(ctx context.Context, layer string, launched time.Time, period time.Duration, logger *slog.Logger, run func(context.Context, string, *slog.Logger, time.Time) (time.Time, error), budget *minuteBudget) error {
	offset := time.Duration(0)
	if layer == "segment" {
		offset = period / 2
	}
	slot := alignedSlot(launched, period, offset)
	for cycle := 1; waitForSlot(ctx, slot); {
		started := time.Now().UTC()
		// After a delayed wake at either fixed phase, skip
		// missed slots rather than issuing a catch-up request mid-minute.
		if started.Sub(slot) >= min(time.Second, period/2) {
			next := alignedSlot(started, period, offset)
			recordSkipped(logger, layer, cycle, slot, next, period)
			slot = next
			continue
		}
		if budget != nil && !budget.start(layer, started) {
			slot = slot.Add(period)
			cycle++
			continue
		}
		timing := logger
		if timing != nil {
			timing = timing.With("layer", layer, "cycle", cycle, "scheduled_at", slot.UTC())
			timing.Info("tdx.snapshot_started", "started", started)
		}
		round, cancel := context.WithTimeout(ctx, 3*time.Minute)
		notBefore, err := run(round, layer, timing, started)
		cancel()
		if err != nil {
			return err
		}
		finished := time.Now().UTC()
		next := nextLayerSlot(layer, slot, finished, notBefore, period)
		if notBefore.After(finished) && timing != nil {
			timing.Info("tdx.schedule_deferred", "retry_not_before", notBefore.UTC(), "next_scheduled_at", next)
		}
		recordSkipped(logger, layer, cycle, slot.Add(period), next, period)
		slot = next
		cycle++
	}
	return nil
}

func watchMapLayers(ctx context.Context, collector tdx.Collector, fetchToken func(context.Context) (grant, error), cache *tdx.StaticCache, cacheFile string, out io.Writer, period time.Duration) error {
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	session := mapSession{inputs: mapInputs{static: *cache}}
	budget := newMinuteBudget(period, collector.Timing)
	var outputMu sync.Mutex
	var writeErr error
	nextSeq := 1
	run := func(ctx context.Context, layer string, timing *slog.Logger, started time.Time) (time.Time, error) {
		defer budget.finish(layer, started)
		c := collector
		pages := governedPages{upstream: collector.Client, budget: budget, started: started}
		c.Client = pages
		c.DeferPageRetry = pages.deferRetry
		c.Timing = timing
		// The shared four-hour catalog can take several quota windows from
		// cold. Keep that single refresh until complete or monitor shutdown.
		inputs, hit, err := session.prepare(watchCtx, c, fetchToken, cacheFile)
		var snapshot tdx.LayerSnapshot
		if err == nil {
			c.Token = inputs.token
			dynamicCtx := ctx
			if layer == "segment" {
				// Bound a slow road response, including its body, to its own
				// slot. A pending HTTP header cannot monopolize the next spot's wire.
				var release context.CancelFunc
				dynamicCtx, release = context.WithDeadline(ctx, started.UTC().Truncate(period).Add(period))
				defer release()
			}
			snapshot, err = c.MapLayer(dynamicCtx, layer, inputs.static)
			if errors.Is(err, tdx.ErrUnauthorized) {
				session.unauthorized(c.Token)
			}
		}
		if err != nil {
			if timing != nil {
				timing.Info("tdx.snapshot_failed", "elapsed_ms", time.Since(started).Milliseconds(), "error", err.Error())
			} else {
				fmt.Fprintln(os.Stderr, layer, err)
			}
			return time.Time{}, nil // The next eligible slot retries this source.
		}
		outputMu.Lock()
		defer outputMu.Unlock()
		if ctx.Err() != nil {
			return time.Time{}, nil
		}
		if writeErr == nil {
			writeErr = sendSnapshot(out, timing, &nextSeq, started, hit, snapshot.Snapshot, snapshot)
		}
		return time.Time{}, writeErr
	}
	done := make(chan error, 2)
	launched := time.Now()
	for _, layer := range []string{"spot", "segment"} {
		go func(layer string) {
			done <- runLayerSchedule(watchCtx, layer, launched, period, collector.Timing, run, budget)
		}(layer)
	}
	err := <-done
	cancel()
	return errors.Join(err, <-done)
}
