// Use a disposable local PostGIS for physical-device acceptance. Only the
// operator's terminal can advance the fixture; phones see normal TDX routes.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"iot-parking/internal/tdx"
)

func snapshot(now time.Time, state string) tdx.Snapshot {
	text := now.UTC().Format(time.RFC3339Nano)
	one, two := 1, 2
	bay := tdx.Item{ParkingSegmentID: "1111", ParkingSpotID: "1111-373", Position: tdx.Point{PositionLat: 22.992, PositionLon: 120.205}, SpaceType: &one, ServiceStatus: &one, DeviceStatus: &one, DataCollectTime: text, SpotStatus: &two}
	other := bay
	other.ParkingSpotID = "1111-374"
	other.Position.PositionLat += .0029
	other.SpotStatus = &one
	if state == "occupied" || state == "full" {
		bay.SpotStatus = &one
	}
	if state == "occupied" || state == "both-free" {
		other.SpotStatus = &two
	}
	road := tdx.Item{ParkingSegmentID: "1111", ParkingSegmentPosition: bay.Position, ServiceStatus: &one, AvailableSpaces: &one, DataCollectTime: text}
	road.ParkingSegmentName.Zh_tw = "臺南實機測試路"
	feed := func(entries ...tdx.Item) tdx.Feed {
		return tdx.Feed{Authority: "TNN", SourceTime: text, Items: entries}
	}
	return tdx.Snapshot{StaticSpots: feed(bay, other), LiveSpots: feed(bay, other), StaticSegments: feed(road), LiveSegments: feed(road)}
}
func serve(ctx context.Context, pool *pgxpool.Pool) error {
	mux := http.NewServeMux()
	tdx.RegisterWatches(mux, pool, time.Now)
	mux.HandleFunc("/api/v2/spots", tdx.Handler(pool))
	mux.HandleFunc("/api/spots", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "[]")
	})
	commands := make(chan string)
	go func() {
		defer close(commands)
		s := bufio.NewScanner(os.Stdin)
		for s.Scan() {
			select {
			case commands <- s.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	addresses := []string{"127.0.0.1:18081"}
	if wifi := os.Getenv("TDX_TEST_WIFI_IP"); wifi != "" {
		ip := net.ParseIP(wifi)
		if ip == nil || ip.To4() == nil || !ip.IsPrivate() {
			return errors.New("requires private Wi-Fi IPv4")
		}
		addresses = append(addresses, net.JoinHostPort(wifi, "18080"))
	}
	for _, address := range addresses {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return err
		}
		server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/v2/reroute-events/") {
				log.Print(r.Method, " ", r.URL.Path)
			}
			mux.ServeHTTP(w, r)
		})}
		defer server.Close()
		go server.Serve(listener)
	}
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	state := "free"
	for {
		now := time.Now()
		if _, err := tdx.Import(ctx, pool, snapshot(now, state), 3*time.Minute, now); err != nil {
			return err
		}
		log.Printf("fixture committed state=%s", state)
		select {
		case <-ctx.Done():
			return nil
		case cmd, ok := <-commands:
			if !ok || cmd == "stop" {
				return nil
			}
			switch cmd {
			case "free", "full", "occupied", "both-free":
				state = cmd
			default:
				return errors.New("expected free, both-free, full, occupied or stop")
			}
		case <-ticker.C:
		}
	}
}
func run() error {
	ctx, done := signal.NotifyContext(context.Background(), os.Interrupt)
	defer done()
	dsn := os.Getenv("TDX_TEST_DATABASE")
	if dsn == "" {
		return errors.New("requires disposable TDX_TEST_DATABASE")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	if cfg.ConnConfig.Host != "127.0.0.1" || cfg.ConnConfig.Database != "tdx_test" {
		return errors.New("requires loopback tdx_test")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = "tdx_device_fixture,public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		if _, err = pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS tdx_device_fixture"); err != nil {
			return err
		}
		return serve(ctx, pool)
	}
	if len(os.Args) == 4 && os.Args[1] == "pair" {
		return tdx.PairPush(ctx, pool, os.Args[2], os.Args[3])
	}
	if len(os.Args) == 2 && os.Args[1] == "channel" {
		return tdx.PushChannel(ctx, pool, os.Stdin, os.Stdout)
	}
	return errors.New("expected serve, pair or channel")
}
func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
