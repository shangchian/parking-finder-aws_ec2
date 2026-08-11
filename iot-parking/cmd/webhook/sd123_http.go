package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
)

type SD123HTTPPayload struct {
	BerthCode  string `json:"berthcode"`
	DataType   int    `json:"datatype"`
	MAC        string `json:"mac"`
	RSRP       string `json:"rsrp"`
	Status     int    `json:"status"`
	UploadTime string `json:"uploadtime"`
	Voltage    string `json:"voltage"`
}

// 這是 SD123-PD02 的測試需求：透過 http 推送數據到服務器
func handleSD123HTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	log.Printf("[SD123-HTTP] Raw JSON: %s", string(body))

	var payload SD123HTTPPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		log.Printf("[SD123-HTTP] JSON parse error: %v", err)
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	// 印出資料
	log.Printf("[SD123-HTTP] Received: mac=%s status=%d voltage=%s",
		payload.MAC, payload.Status, payload.Voltage)

	// 🟢 固定回傳格式（設備端要求）
	writeSD123Response(w)
}

func writeSD123Response(w http.ResponseWriter) {
	resp := map[string]interface{}{
		"message": "update businessCarport success",
		"status":  1001,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

