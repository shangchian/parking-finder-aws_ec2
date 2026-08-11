package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
)

func main() {
	log.Println("[Webhook] Starting CTWing HTTP receiver...")

	// 使用環境變數 WEBHOOK_PORT，預設為 9090
	port := os.Getenv("WEBHOOK_PORT")
	if port == "" {
		port = "9090"
	}
	addr := fmt.Sprintf(":%s", port)

	http.HandleFunc("/iot/ctwing", handleCTWing)

	// 新增 SD123-PD02 HTTP 測試入口（不影響原本邏輯）
	http.HandleFunc("/iot/sd123", handleSD123HTTP)

	log.Printf("[Webhook] Listening on %s ...", addr)
	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Fatalf("[Webhook] server error: %v", err)
	}
}
