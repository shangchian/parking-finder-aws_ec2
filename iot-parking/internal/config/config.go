package config

import (
	"crypto/rand"
	"fmt"
	"os"
)

// Config 定義整個系統所需的設定。
// 所有值皆可由 .env 或系統環境變數取得。
type Config struct {
	IOTEndpoint    string // AWS IoT Core endpoint，例如 a3xxxxxx-ats.iot.ap-northeast-1.amazonaws.com
	IOTClientID    string // MQTT Client ID
	IOTTopicFilter string // 預設的 MQTT topic 訂閱路徑（worker 用）

	IOTCertPath string // AWS IoT 裝置憑證 (.crt)
	IOTKeyPath  string // AWS IoT 私鑰 (.key)
	IOTCAPath   string // AWS IoT Root CA 憑證 (AmazonRootCA1.pem)

	PGURL     string // PostgreSQL 連線字串
	RedisAddr string // Redis 伺服器位址
	RedisPass string
	LogLevel  string // Log 等級
}

// env()：讀取環境變數，若不存在則使用預設值。
func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// Load()：載入所有設定，若關鍵參數缺失則回傳錯誤。
func Load() Config {
	return Config{
		IOTEndpoint:    env("IOT_ENDPOINT", ""),
		IOTClientID:    env("IOT_CLIENT_ID", fmt.Sprintf("client-%s", RandSuffix())),
		IOTTopicFilter: env("IOT_TOPIC_FILTER", "parking/+/spot/+/up"),
		IOTCertPath:    env("IOT_CERT_PATH", "/secrets/certificate.pem.crt"),
		IOTKeyPath:     env("IOT_KEY_PATH", "/secrets/private.pem.key"),
		IOTCAPath:      env("IOT_CA_PATH", "/secrets/AmazonRootCA1.pem"),
		PGURL:          env("PG_URL", "postgres://postgres:postgres@postgres:5432/parking?sslmode=disable"),
		RedisAddr:      env("REDIS_ADDR", "redis:6379"),
		RedisPass:      env("REDIS_PASS", ""),
		LogLevel:       env("LOG_LEVEL", "info"),
	}
}

func RandSuffix() string {
	b := make([]byte, 3)
	rand.Read(b)
	const a = "abcdefghijklmnopqrstuvwxyz0123456789"
	for i := range b {
		b[i] = a[int(b[i])%len(a)]
	}
	return string(b)
}
