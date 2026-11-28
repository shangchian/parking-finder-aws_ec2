package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"iot-parking/internal/tdx"
)

// import-map-layers runs in the verified API container. It needs the database
// connection but never opens the collector's TDX credentials.
func importMapLayers(in io.Reader, diagnostics io.Writer) error {
	if os.Getenv("TDX_INTERNAL_REROUTE") == "1" {
		return errors.New("map layer importer is for map-only deployments")
	}
	dsn := os.Getenv("PG_URL")
	if dsn == "" {
		return errors.New("PG_URL is required for the map layer importer")
	}
	window := 3 * time.Minute
	if value := os.Getenv("TDX_FRESHNESS"); value != "" {
		var err error
		window, err = time.ParseDuration(value)
		if err != nil || window <= 0 {
			return errors.New("invalid TDX_FRESHNESS duration")
		}
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		return errors.New("invalid PostgreSQL connection configuration")
	}
	defer pool.Close()
	dec := json.NewDecoder(in)
	for {
		var s tdx.LayerSnapshot
		if err := dec.Decode(&s); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("invalid Tainan layer stream: %w", err)
		}
		layer := s.Layer
		if layer != "spot" && layer != "segment" {
			fmt.Fprintln(diagnostics, "[layer=unknown] [WARN] TDX snapshot rejected: invalid map layer")
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		count, err := tdx.ImportMapLayer(ctx, pool, s, window, time.Now())
		cancel()
		if err != nil {
			fmt.Fprintf(diagnostics, "[layer=%s] [WARN] TDX snapshot rejected: %v\n", layer, err)
			continue
		}
		fmt.Fprintf(diagnostics, "[layer=%s] [INFO] Tainan imported %d map records\n", layer, count)
	}
}
