package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"iot-parking/internal/config"
	mqttsvc "iot-parking/internal/mqtt"
	"iot-parking/internal/store/postgres"
	"iot-parking/pkg/models"
)

// GH-L601 Webhook payload 結構
type CTWingWrapper struct {
	Payload CTWingPayload `json:"payload"`
	IMEI    string        `json:"IMEI"`
}

type CTWingPayload struct {
	ParkState    *int     `json:"parkingspot_state"`
	ReportWhy    string   `json:"report_why"`
	BatteryLevel *int     `json:"battery_level"`
	CSQ          *int     `json:"CSQ"`
	Temperature  *float64 `json:"temperature"`
	LDR          *int     `json:"LDR_value"`
	ArmingState  *int     `json:"arming_state"`
	MessageID    *int     `json:"message_id"`
}


func handleCTWing(w http.ResponseWriter, r *http.Request) {
	ctx := context.Background()
	defer r.Body.Close()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return
	}

	log.Printf("[Webhook][RAW] %s", string(body))

	var wrapper CTWingWrapper
	if err := json.Unmarshal(body, &wrapper); err != nil {
		log.Printf("[Webhook] JSON parse error: %v", err)
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	payload := wrapper.Payload
	imei := wrapper.IMEI

	if imei == "" {
		http.Error(w, "missing IMEI", http.StatusBadRequest)
		return
	}

	// === 類型過濾 ===
	// 如果沒有 parkingspot_state，代表是心跳或 FFT 類型，上報可略過
	if payload.ParkState == nil {
		log.Printf("[Webhook] skip non-status report IMEI=%s report_why=%s", imei, payload.ReportWhy)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ignored")
		return
	}

	// === 初始化資料庫連線 ===
	cfg := config.Load()
	store, err := postgres.New(cfg.PGURL, nil)
	if err != nil {
		log.Printf("[Webhook] DB connect error: %v", err)
		http.Error(w, "db connect failed", http.StatusInternalServerError)
		return
	}
	defer store.Close()

	// === 查詢 IMEI 對應的 SID 與經緯度 ===
	row := store.PoolQueryRow(ctx, `
		SELECT sid, ST_Y(geom) AS lat, ST_X(geom) AS lng
		FROM parking_spots WHERE imei = $1 LIMIT 1
	`, imei)

	var sid string
	var lat, lng *float64
	if err := row.Scan(&sid, &lat, &lng); err != nil {
		log.Printf("[Webhook] IMEI not found: %s", imei)
		http.Error(w, "unknown imei", http.StatusNotFound)
		return
	}

	// === 狀態轉換 ===
	status := "vacant"
	if *payload.ParkState == 1 {
		status = "occupied"
	}

	// === 寫入歷史紀錄 ===
	m := models.SpotMsg{
		SID:     sid,
		Status:  status,
		TS:      time.Now().Unix(),
		Lat:     lat,
		Lng:     lng,
		Battery: payload.BatteryLevel,
	}

	if err := store.InsertHistory(ctx, m); err != nil {
		log.Printf("[Webhook] InsertHistory error: %v", err)
		http.Error(w, "insert failed", http.StatusInternalServerError)
		return
	}

	// === 發佈到 AWS IoT（讓 worker 更新 Redis）===
	if err := publishToMQTT(cfg, m); err != nil {
		log.Printf("[Webhook] MQTT publish error: %v", err)
	}

	log.Printf("[Webhook] OK: IMEI=%s SID=%s status=%s battery=%d lat=%.6f lng=%.6f",
		imei, sid, status, safeInt(payload.BatteryLevel), *lat, *lng)

	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "ok")
}

// === 發佈 MQTT(Sync Redis) ===
func publishToMQTT(cfg config.Config, m models.SpotMsg) error {
	tlsCfg, err := mqttsvc.LoadTLS(cfg.IOTCertPath, cfg.IOTKeyPath, cfg.IOTCAPath)
	if err != nil {
		return fmt.Errorf("load tls error: %w", err)
	}

	opts := mqtt.NewClientOptions().
		AddBroker(fmt.Sprintf("tls://%s:8883", cfg.IOTEndpoint)).
		SetClientID(fmt.Sprintf("webhook-publisher-%d", time.Now().UnixNano()%100000)).
		SetTLSConfig(tlsCfg)

	client := mqtt.NewClient(opts)
	token := client.Connect()
	token.WaitTimeout(3 * time.Second)
	if token.Error() != nil {
		return token.Error()
	}
	defer client.Disconnect(250)

	topic := fmt.Sprintf("parking/kaohsiung/spot/%s/up", m.SID)
	payload, _ := json.Marshal(m)

	token = client.Publish(topic, 1, false, payload)
	token.WaitTimeout(3 * time.Second)

	return token.Error()
}

// safeInt 防止 nil pointer crash
func safeInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}
