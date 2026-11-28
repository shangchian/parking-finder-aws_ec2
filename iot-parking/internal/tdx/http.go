package tdx

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func Handler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "GET required", 405)
			return
		}
		parts := strings.Split(r.URL.Query().Get("bbox"), ",")
		var nums [4]float64
		if len(parts) != 4 {
			http.Error(w, "bbox requires west,south,east,north", 400)
			return
		}
		for i, p := range parts {
			n, err := strconv.ParseFloat(p, 64)
			if err != nil {
				http.Error(w, "invalid bbox", 400)
				return
			}
			nums[i] = n
		}
		b := Bounds{nums[0], nums[1], nums[2], nums[3]}
		if !b.valid() {
			http.Error(w, "invalid bbox", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		result, err := Query(ctx, pool, b, time.Now())
		if err != nil {
			http.Error(w, "Tainan data unavailable", 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(result)
	}
}
