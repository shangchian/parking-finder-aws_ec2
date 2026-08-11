package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"iot-parking/internal/config"
	"iot-parking/internal/handler"
	"iot-parking/internal/logging"
	mq "iot-parking/internal/mqtt"
	"iot-parking/internal/store/postgres"
	"iot-parking/internal/store/redis"
)

func main() {
	cfg := config.Load()
	logger := logging.New(cfg.LogLevel)
	logger.Infof("starting worker…")

	// DB & Redis
	pg, err := postgres.New(cfg.PGURL, logger)
	if err != nil { logger.Fatalf("postgres init: %v", err) }
	defer pg.Close()
	rdb := redis.New(cfg.RedisAddr, logger)
	defer rdb.Close()

	// 啟動時自動從 PostgreSQL 初始化 Redis
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		latest, err := pg.GetLatestSpots(ctx)
		if err != nil {
			logger.Warnf("load latest spots from postgres failed: %v", err)
			return
		}
		for _, m := range latest {
			if err := rdb.UpsertSpot(ctx, m); err != nil {
				logger.Warnf("redis preload failed for sid=%s: %v", m.SID, err)
			}
		}
		logger.Infof("Redis preloaded with %d latest spots from PostgreSQL", len(latest))
	}()

	// MQTT
	tlsCfg, err := mq.LoadTLS(cfg.IOTCertPath, cfg.IOTKeyPath, cfg.IOTCAPath)
	if err != nil {
		log.Fatalf("failed to load TLS config: %v", err)
	}
	
	opts := mqtt.NewClientOptions().
		AddBroker("tcps://" + cfg.IOTEndpoint + ":8883").
		SetClientID(cfg.IOTClientID).
		SetTLSConfig(tlsCfg).
		SetKeepAlive(60 * time.Second).
		SetPingTimeout(10 * time.Second).
		SetConnectTimeout(15 * time.Second).
		SetAutoReconnect(true).
		SetCleanSession(false)

	opts.OnConnect = func(c mqtt.Client) {
		logger.Infof("connected to AWS IoT Core as %s", cfg.IOTClientID)
		token := c.Subscribe(cfg.IOTTopicFilter, 1, handler.NewSpotHandler(logger, pg, rdb).OnMessage)
		if token.Wait() && token.Error() != nil {
			logger.Errorf("subscribe error: %v", token.Error()); return
		}
		logger.Infof("subscribed to: %s", cfg.IOTTopicFilter)
	}
	opts.OnConnectionLost = func(c mqtt.Client, err error) {
		logger.Warnf("connection lost: %v", err)
	}

	client := mqtt.NewClient(opts)
	if token := client.Connect(); token.Wait() && token.Error() != nil {
		logger.Fatalf("connect error: %v", token.Error())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	logger.Infof("shutting down…")
	client.Disconnect(250)
}
