package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"iot-parking/internal/tdx"
)

func TestPublishOneCommittedObject(t *testing.T) {
	dir := t.TempDir()
	item := tdx.Item{ParkingSegmentID: "0731", ParkingSegmentPosition: tdx.Point{PositionLat: 22.9794, PositionLon: 120.22284}}
	feed := tdx.Feed{Authority: "TNN", SourceTime: "2026-11-23T12:00:00Z", Items: []tdx.Item{item}}
	part := tdx.LayerSnapshot{Layer: "segment", Snapshot: tdx.Snapshot{StaticSegments: feed, LiveSegments: feed}}
	body, err := json.Marshal(part)
	if err != nil {
		t.Fatal(err)
	}
	publish := func(seq string, data []byte) error {
		return publishSharedObject(dir, seq, bytes.NewReader(data))
	}
	if err := publish("1", bytes.Join([][]byte{body, body}, []byte("\n"))); err == nil {
		t.Fatal("two layers accepted as a single commit")
	}
	if _, err := os.Stat(filepath.Join(dir, "segment", "1.json")); !os.IsNotExist(err) {
		t.Fatal("invalid input left a visible snapshot", err)
	}
	for _, sequence := range []string{"0", "01", "2"} {
		if err := publish(sequence, body); err == nil {
			t.Fatalf("accepted %s before first publication", sequence)
		}
	}
	for _, sequence := range []string{"1", "1", "2"} {
		if err := publish(sequence, body); err != nil {
			t.Fatal(sequence, err)
		}
	}
	// Simulate the supervisor moving the first raw envelope into gzip storage.
	if err := os.Remove(filepath.Join(dir, "segment", "1.json")); err != nil {
		t.Fatal(err)
	}
	if err := publish("3", body); err != nil {
		t.Fatal("could not append with retained predecessor", err)
	}
}
