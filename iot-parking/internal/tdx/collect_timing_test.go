package tdx

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPageTimingAcrossBackoffAndVersionChange(t *testing.T) {
	var log bytes.Buffer
	call := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call++
		if call == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			return
		}
		items := []Item{}
		if r.URL.Query().Get("$skip") == "0" {
			items = sample().LiveSpots.Items
		}
		version := 2
		if call == 2 {
			version = 1
		}
		json.NewEncoder(w).Encode(map[string]any{"SrcUpdateTime": observed.Format(time.RFC3339), "AuthorityCode": "TNN", "VersionID": version, "Items": items})
	}))
	defer server.Close()
	c := Collector{Client: server.Client(), BaseURL: server.URL, PageSize: 1, Token: "test-credential", Timing: slog.New(slog.NewJSONHandler(&log, nil))}
	result, err := c.pages(context.Background(), feeds[1])
	if err != nil || result.Version != 2 || len(result.Items) != 1 || call != 5 {
		t.Fatalf("result %v, err %v, calls %d", result, err, call)
	}
	if strings.Contains(log.String(), c.Token) {
		t.Fatal("timing output included authorization")
	}
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e["feed"] != feeds[1].endpoint || e["time"] == nil {
			t.Fatal(e)
		}
		events = append(events, e)
	}
	want := []string{"tdx.page", "tdx.backoff", "tdx.backoff_end", "tdx.page", "tdx.page", "tdx.source_changed", "tdx.feed_retry", "tdx.page", "tdx.page"}
	if len(events) != len(want) {
		t.Fatalf("%v", events)
	}
	for n, name := range want {
		if events[n]["msg"] != name {
			t.Fatalf("event %d: %v", n, events[n])
		}
	}
	if events[0]["status"] != 429.0 || events[1]["basis"] != "retry_after" || events[1]["delay_ms"] != 1000.0 || events[2]["elapsed_ms"].(float64) < 999 || events[3]["attempt"] != 2.0 {
		t.Fatal(events[:4])
	}
	if events[5]["previous_version"] != 1.0 || events[5]["version"] != 2.0 || events[7]["pass"] != 2.0 || events[7]["skip"] != 0.0 {
		t.Fatal(events[5:])
	}
	last := events[len(events)-1]
	if last["records"] != 0.0 || last["started"] == nil || last["elapsed_ms"] == nil || last["source"] != observed.Format(time.RFC3339) {
		t.Fatal(last)
	}
}
