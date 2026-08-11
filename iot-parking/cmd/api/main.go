package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	"iot-parking/internal/config"
	"iot-parking/internal/logging"
	"iot-parking/internal/store/postgres"
	"iot-parking/internal/store/redis"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func main() {
	cfg := config.Load()
	log := logging.New(cfg.LogLevel)
	log.Infof("API server starting on :8080")

	pg, err := postgres.New(cfg.PGURL, log)
	if err != nil {
		log.Fatalf("postgres init: %v", err)
	}
	defer pg.Close()

	rdb := redis.New(cfg.RedisAddr, log)
	defer rdb.Close()

	// HTTP API - 取得目前所有停車格資料
	http.HandleFunc("/api/spots", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		spots, err := rdb.GetAllSpots(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(spots)
	})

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

