package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	coap "github.com/plgd-dev/go-coap/v3"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"

	"iot-parking/internal/config"
	mqttsvc "iot-parking/internal/mqtt"
	"iot-parking/internal/store/postgres"
	"iot-parking/internal/sd123"
	"iot-parking/pkg/models"
)

var pgStore *postgres.Store

func main() {

	log.Println("[Gateway] Starting SD123 Gateway ...")

	cfg := config.Load()

	// ---------------------------------------
	// MQTT TLS 連線
	// ---------------------------------------
	tlsCfg, err := mqttsvc.LoadTLS(cfg.IOTCertPath, cfg.IOTKeyPath, cfg.IOTCAPath)
	if err != nil {
		log.Fatalf("[TLS] Load error: %v", err)
	}

	opts := mqtt.NewClientOptions().
		AddBroker(fmt.Sprintf("tls://%s:8883", cfg.IOTEndpoint)).
		SetTLSConfig(tlsCfg).
		SetAutoReconnect(true).
		SetClientID(fmt.Sprintf("%s-%d", cfg.IOTClientID, time.Now().Unix()%10000))

	client := mqtt.NewClient(opts)

	log.Println("[MQTT] Connecting ...")
	if token := client.Connect(); token.Wait() && token.Error() != nil {
		log.Fatalf("[MQTT] Connection failed: %v", token.Error())
	}
	log.Println("[MQTT] Connected OK")

	// ---------------------------------------
	// PostgreSQL（lazy connect）
	// ---------------------------------------
	s, err := postgres.New(cfg.PGURL, nil)
	if err != nil {
		log.Fatalf("[DB] Connect fail: %v", err)
	}
	pgStore = s
	log.Println("[DB] Connected OK")

	// ---------------------------------------
	// CoAP router
	// ---------------------------------------
	router := mux.NewRouter()
	router.Handle("/sd123", coapHandlerUDPProxy(client, cfg))

	// 啟動 Raw UDP listener
	go startRawUDP(client, cfg)

	// 啟動 CoAP 伺服器
	log.Printf("[CoAP] Listening on udp :5683 ...")
	if err := coap.ListenAndServe("udp", ":5683", router); err != nil {
		log.Fatalf("[CoAP] Server error: %v", err)
	}
}

// =======================================================
// CoAP handler （只作 decode + MQTT，不回 UDP ACK）
// =======================================================
func coapHandlerUDPProxy(client mqtt.Client, cfg config.Config) mux.HandlerFunc {
    return func(w mux.ResponseWriter, r *mux.Message) {

        log.Println("[CoAP] Packet received")

        raw, err := io.ReadAll(r.Body())
        if err != nil {
	    log.Printf("[CoAP] Read error: %v", err)
            w.SetResponse(codes.BadRequest, message.TextPlain, bytes.NewReader([]byte("read error")))
            return
        }

        log.Printf("[CoAP] Raw → %X", raw)

        // ⚠️ CoAP 沒有 UDP 回應地址，因此 remote=nil, conn=nil
        handleSD123Packet(raw, nil, nil, client, cfg)

        w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("ok")))
    }
}

// =======================================================
// Raw UDP listener (SD123-PD02)
// =======================================================
func startRawUDP(client mqtt.Client, cfg config.Config) {

	addr, _ := net.ResolveUDPAddr("udp", ":5684")
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		log.Fatalf("[RawUDP] Listen error: %v", err)
	}
	defer conn.Close()

	log.Println("[RawUDP] Listening on udp :5684 ...")

	buf := make([]byte, 2048)

	for {
		n, remote, err := conn.ReadFromUDP(buf)
		if err != nil {
			log.Printf("[RawUDP] Read error: %v", err)
			continue
		}

		pkt := buf[:n]
		log.Printf("[RawUDP] from %s : %X", remote, pkt)

		if n >= 2 && pkt[0] == 0xFC && pkt[1] == 0xFE {
			handleSD123Packet(pkt, remote, conn, client, cfg)
		} else {
			log.Printf("[RawUDP] Unknown raw packet from %s : %X", remote, pkt)
		}
	}
}

// =======================================================
// 解碼 SD123 → （必要時回 ACK）→ 查 DB → Publish MQTT
// =======================================================
func handleSD123Packet(
	pkt []byte,
	remote *net.UDPAddr,
	conn *net.UDPConn,
	client mqtt.Client,
	cfg config.Config,
) {
	log.Printf("[SD123] Decode start — raw=%X", pkt)

	status, needAck, err := sd123.DecodeSD123(pkt)
	if err != nil {
		log.Printf("[SD123] Decode ERROR: %v", err)
		return
	}

	// =====================================================
	// 需要平台 ACK 回覆（type.bit7 == 0）
	// 無論是否是事件帧，只要 needAck=true 就必須回 ACK。
	// =====================================================
	if needAck {
		var ack []byte

		if status == nil {
			ack = sd123.BuildAckFrame(&sd123.SpotStatus{
				FrameType: sd123.FrameTypeEvent,
				IMEI:      "000000000000000",
				Protocol:  1,
				Timestamp: time.Now().Unix(),
				FrameID:   "",
			})
			log.Printf("[SD123] Building minimal ACK (status=nil)")
		} else {
			ack = sd123.BuildAckFrame(status)
		}

		// 避免 conn=nil 發生 panic
		if conn != nil && remote != nil {
			_, err := conn.WriteToUDP(ack, remote)
			if err != nil {
				log.Printf("[SD123] ACK send failed: %v", err)
			} else {
				log.Printf("[SD123] ACK sent to %s : %X", remote, ack)
			}
		} else {
			log.Printf("[SD123] ACK build but skipped (not UDP channel)")
		}
	}

	// 如果 ParseBKV 失敗 / 非法 type，status 會是 nil
	if status == nil {
		return
	}

	// 目前只把「事件帧」當做車位狀態上報寫入系統，其餘類型先略過
	if status.FrameType != sd123.FrameTypeEvent {
		log.Printf("[SD123] Skip frame type=0x%02X(%s) IMEI=%s",
			status.FrameType, status.FrameName, status.IMEI)
		return
	}

	log.Printf("[SD123] OK: IMEI=%s FrameType=0x%02X(%s) Magnet=%d(%s) Battery=%.3f",
		status.IMEI,
		status.FrameType,
		status.FrameName,
		status.MagnetState,
		status.MagnetName,
		status.Battery,
	)

	// ---------------------------------------
	// 查 DB → IMEI 對應 sid, lat, lng
	// ---------------------------------------
	row := pgStore.PoolQueryRow(context.Background(),
		`SELECT sid, ST_Y(geom), ST_X(geom)
         FROM parking_spots WHERE imei=$1 LIMIT 1`,
		status.IMEI)

	var sid string
	var lat, lng *float64

	if err := row.Scan(&sid, &lat, &lng); err != nil {
		log.Printf("[DB] Unknown IMEI=%s (not registered)", status.IMEI)
		return
	}

	// ---------------------------------------
	// Publish to MQTT
	// ---------------------------------------
	msg := models.SpotMsg{
		SID:     sid,
		Status:  mapState(status.MagnetState),
		TS:      status.Timestamp,
		Lat:     lat,
		Lng:     lng,
		Battery: intPtr(int(status.Battery * 1000)),
	}

	topic := fmt.Sprintf("parking/kaohsiung/spot/%s/up", sid)
	body, _ := json.Marshal(msg)

	log.Printf("[MQTT] Publishing → %s : %s", topic, string(body))

	client.Publish(topic, 1, false, body)

	log.Printf("[MQTT] OK for sid=%s", sid)
}

// -------------------------------------------------------
func intPtr(v int) *int { return &v }

func mapState(raw int) string {
	if raw == 1 {
		return "occupied"
	}
	return "vacant"
}

