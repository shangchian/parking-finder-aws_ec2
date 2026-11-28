package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"iot-parking/internal/tdx"
)

func TestLayerStreamSequencesAcrossFailures(t *testing.T) {
	var output, timings bytes.Buffer
	cache := &tdx.StaticCache{}
	seq, cycle, spotPage := 1, 0, 0
	source := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		feed := strings.Split(r.URL.Path, "/")[1]
		status, version := http.StatusOK, 7
		switch {
		case cycle == 1 && feed == "ParkingSegmentAvailability":
			// First cycle loses the road feed after the spot JSON was written.
			if seq != 2 || !strings.Contains(output.String(), `"layer":"spot"`) {
				t.Fatal("segment was queried before emitting the spot update")
			}
			status = http.StatusServiceUnavailable
		case cycle == 2 && feed == "ParkingSpotAvailability":
			// Both passes change version at the terminal page. Only the road
			// layer may be sent for this cycle.
			spotPage++
			version = spotPage
		case cycle > 1 && (feed == "ParkingSpot" || feed == "ParkingSegment"):
			t.Fatal("unexpected static fetch for warm cache")
		}
		items := []tdx.Item{}
		if r.URL.Query().Get("$skip") == "0" {
			item := tdx.Item{ParkingSegmentID: "0731"}
			if strings.Contains(feed, "Spot") {
				item.ParkingSpotID = "0731-031-2"
			}
			items = append(items, item)
		}
		body, err := json.Marshal(map[string]any{"SrcUpdateTime": source, "VersionID": version, "AuthorityCode": "TNN", "Items": items})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	c := tdx.Collector{Client: client, BaseURL: "http://tdx.test", Timing: slog.New(slog.NewJSONHandler(&timings, nil))}
	for cycle = 1; cycle <= 3; cycle++ {
		err := writeCycle(c, cache, "", true, &output, &seq, time.Now())
		if (err != nil) != (cycle != 3) {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}
	if seq != 5 || spotPage != 4 {
		t.Fatalf("next sequence %d, unstable spot pages %d", seq, spotPage)
	}
	decoder := json.NewDecoder(&output)
	var emitted []string
	for {
		var s tdx.LayerSnapshot
		err := decoder.Decode(&s)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		emitted = append(emitted, s.Layer)
		if s.Layer == "spot" && (s.Snapshot.LiveSpots.Version != 7 || s.Snapshot.LiveSegments.SourceTime != "") {
			t.Fatal("mixed or incomplete spot snapshot")
		}
		if s.Layer == "segment" && (s.Snapshot.LiveSegments.Version != 7 || s.Snapshot.LiveSpots.SourceTime != "") {
			t.Fatal("mixed segment snapshot")
		}
	}
	if !reflect.DeepEqual(emitted, []string{"spot", "segment", "spot", "segment"}) {
		t.Fatal(emitted)
	}
	i := 0
	for _, line := range strings.Split(strings.TrimSpace(timings.String()), "\n") {
		var e struct {
			Msg, Layer string
			Seq        int `json:"stream_seq"`
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if e.Msg == "tdx.snapshot_sent" {
			if i >= len(emitted) || e.Layer != emitted[i] || e.Seq != i+1 {
				t.Fatal(e)
			}
			i++
		}
	}
	if i != len(emitted) {
		t.Fatal("missing snapshot sent event")
	}
}

func TestLayerImporterRejectsLegacyAndTruncatedInput(t *testing.T) {
	t.Setenv("TDX_INTERNAL_REROUTE", "0")
	t.Setenv("TDX_FRESHNESS", "")
	t.Setenv("PG_URL", "postgres://fixture@127.0.0.1:1/unused")
	var output bytes.Buffer
	if err := importMapLayers(strings.NewReader(`{"LiveSpots":{}} {"layer":"wrong"}`), &output); err != nil {
		t.Fatal(err)
	}
	if strings.Count(output.String(), "[layer=unknown] [WARN] TDX snapshot rejected:") != 2 {
		t.Fatal(output.String())
	}
	if err := importMapLayers(strings.NewReader(`{"layer":"spot"`), &output); err == nil {
		t.Fatal("truncated stream accepted")
	}
	t.Setenv("TDX_INTERNAL_REROUTE", "1")
	if err := importMapLayers(strings.NewReader(""), &output); err == nil {
		t.Fatal("internal mode accepted map-only split importer")
	}
}
