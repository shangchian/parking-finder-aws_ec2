package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
	"iot-parking/internal/config"
	"iot-parking/internal/logging"
	"iot-parking/internal/store/redis"
	"iot-parking/internal/tdx"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func main() {
	cfg := config.Load()
	log := logging.New(cfg.LogLevel)

	pg, err := pgxpool.New(context.Background(), cfg.PGURL)
	if err != nil {
		log.Fatalf("postgres init: %v", err)
	}
	defer pg.Close()
	internalReroute := os.Getenv("TDX_INTERNAL_REROUTE") == "1"

	if len(os.Args) > 1 && (os.Args[1] == "push-channel" || os.Args[1] == "push-pair") {
		if !internalReroute {
			log.Fatalf("internal mode required")
		}
		switch {
		case os.Args[1] == "push-pair" && len(os.Args) == 4:
			err = tdx.PairPush(context.Background(), pg, os.Args[2], os.Args[3])
		case os.Args[1] == "push-channel" && len(os.Args) == 2:
			err = tdx.PushChannel(context.Background(), pg, os.Stdin, os.Stdout)
		default:
			log.Fatalf("invalid push command")
		}
		if err != nil {
			log.Fatalf("internal push operation failed")
		}
		return
	}
	if len(os.Args) > 1 {
		continuous := os.Args[1] == "watch-tdx"
		if len(os.Args) != 2 || (!continuous && os.Args[1] != "import-tdx") {
			log.Fatalf("usage: api [import-tdx|watch-tdx]")
		}
		window := 3 * time.Minute
		if setting := os.Getenv("TDX_FRESHNESS"); setting != "" {
			var e error
			window, e = time.ParseDuration(setting)
			if e != nil || window <= 0 {
				log.Fatalf("invalid TDX_FRESHNESS duration")
			}
		}
		importSnapshot := tdx.ImportMap
		if internalReroute {
			importSnapshot = tdx.Import
		}
		dec := json.NewDecoder(os.Stdin)
		for {
			var snap tdx.Snapshot
			err := dec.Decode(&snap)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				log.Fatalf("invalid Tainan snapshot: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			count, err := importSnapshot(ctx, pg, snap, window, time.Now())
			cancel()
			if err != nil {
				if continuous {
					log.Warnf("TDX snapshot rejected: %v", err)
					continue
				}
				log.Fatalf("TDX import failed: %v", err)
			}
			log.Infof("Tainan imported %d map records", count)
		}
		return
	}
	log.Infof("API server starting on :8080")
	http.HandleFunc("/api/v2/spots", tdx.Handler(pg))
	if internalReroute {
		tdx.RegisterWatches(http.DefaultServeMux, pg, time.Now)
	}
	rdb := redis.New(cfg.RedisAddr, log)
	defer rdb.Close()

	// HTTP API - 取得目前所有停車格資料
	http.HandleFunc("/api/spots", spotsHandler(rdb.GetAllSpots))

	// WebSocket - 即時推播
	http.HandleFunc("/ws/spots", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			log.Errorf("ws upgrade: %v", err)
			return
		}
		defer conn.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pubsub := rdb.SubscribeSpots()
		defer pubsub.Close()

		ch := pubsub.Channel()
		pingTicker := time.NewTicker(30 * time.Second)
		defer pingTicker.Stop()

		log.Infof("WebSocket client connected: %s", r.RemoteAddr)

		for {
			select {
			case msg := <-ch:
				if msg != nil {
					conn.WriteMessage(websocket.TextMessage, []byte(msg.Payload))
				}
			case <-pingTicker.C:
				// 保持連線（避免 idle timeout）
				if err := conn.WriteMessage(websocket.PingMessage, []byte{}); err != nil {
					log.Warnf("ping failed: %v", err)
					return
				}
			case <-ctx.Done():
				log.Infof("ws closed by context")
				return
			}
		}
	})

	log.Infof("listening on :8080")
	http.ListenAndServe(":8080", nil)
}
