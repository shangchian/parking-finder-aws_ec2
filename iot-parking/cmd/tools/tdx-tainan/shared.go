package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"iot-parking/internal/tdx"
)

// These opt-in commands enter before the TDX credential-loading path.
// The production supervisor persists per-layer sequence numbers and keeps the
// previous raw envelope. The rest of its archive can be served compressed.
func publishSharedObject(dir, sequence string, in io.Reader) error {
	n, err := strconv.ParseInt(sequence, 10, 64)
	if err != nil || n < 1 || strconv.FormatInt(n, 10) != sequence {
		return errors.New("expected a positive decimal snapshot sequence")
	}
	const maxInput = 64 << 20
	body, err := io.ReadAll(io.LimitReader(in, maxInput+1))
	if err != nil {
		return err
	}
	if len(body) > maxInput {
		return errors.New("layer snapshot exceeds 64 MiB")
	}
	var part tdx.LayerSnapshot
	if err := json.Unmarshal(body, &part); err != nil {
		return fmt.Errorf("expected one complete layer snapshot: %w", err)
	}
	packet, err := tdx.NewSharedLayer(n, part)
	if err != nil {
		return err
	}
	return tdx.PublishSharedLayer(dir, packet)
}

func publishShared(dir string, in io.Reader) error {
	last := make(map[string]int64)
	for _, layer := range []string{"spot", "segment"} {
		files, err := os.ReadDir(filepath.Join(dir, layer))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		count := int64(0)
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			n, err := strconv.ParseInt(strings.TrimSuffix(f.Name(), ".json"), 10, 64)
			if err != nil || n < 1 || f.Name() != strconv.FormatInt(n, 10)+".json" || !f.Type().IsRegular() {
				return fmt.Errorf("invalid snapshot file for %s: %s", layer, f.Name())
			}
			count++
			last[layer] = max(last[layer], n)
		}
		// Never append beyond a missing file in an existing archive.
		if count != last[layer] {
			return fmt.Errorf("sequence gap in %s archive", layer)
		}
	}
	stream := json.NewDecoder(in)
	for {
		var part tdx.LayerSnapshot
		if err := stream.Decode(&part); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		packet, err := tdx.NewSharedLayer(last[part.Layer]+1, part)
		if err != nil {
			return err
		}
		if err := tdx.PublishSharedLayer(dir, packet); err != nil {
			return err
		}
		last[part.Layer] = packet.Sequence
	}
}

func mirrorShared(ctx context.Context, base string) error {
	if os.Getenv("TDX_INTERNAL_REROUTE") != "1" || os.Getenv("PG_URL") == "" {
		return errors.New("mirror-shared requires internal mode and PG_URL")
	}
	pool, err := pgxpool.New(ctx, os.Getenv("PG_URL"))
	if err != nil {
		return errors.New("invalid PostgreSQL connection configuration")
	}
	defer pool.Close()
	client := &http.Client{Timeout: 30 * time.Second}
	// A missing or temporarily unavailable layer doesn't delay its peer's commit.
	done := make(chan error, 2)
	for _, layer := range []string{"spot", "segment"} {
		go func(layer string) {
			n, err := tdx.CatchUpSharedLayer(ctx, pool, client, base, layer, time.Time{})
			if err != nil {
				done <- fmt.Errorf("mirror %s: %w", layer, err)
				return
			}
			fmt.Fprintf(os.Stderr, "[%s] applied %d snapshot(s)\n", layer, n)
			done <- nil
		}(layer)
	}
	return errors.Join(<-done, <-done)
}
