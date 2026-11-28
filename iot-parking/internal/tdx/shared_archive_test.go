package tdx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

func archiveTestSnapshot(t *testing.T, layer string, seq int64) SharedLayer {
	t.Helper()
	part := splitForTest(sample(), layer)
	for _, feed := range []*Feed{&part.Snapshot.StaticSpots, &part.Snapshot.StaticSegments, &part.Snapshot.LiveSpots, &part.Snapshot.LiveSegments} {
		if len(feed.Items) != 0 {
			feed.SourceTime = "2020-01-01T00:00:00Z"
			for i := range feed.Items {
				feed.Items[i].DataCollectTime = feed.SourceTime
			}
		}
	}
	p, err := NewSharedLayer(seq, part)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSharedArchivePublishReplayAndRead(t *testing.T) {
	dir := t.TempDir()
	spot := archiveTestSnapshot(t, "spot", 1)
	road := archiveTestSnapshot(t, "segment", 1)
	next := archiveTestSnapshot(t, "spot", 2)
	if err := PublishSharedLayer(dir, next); err == nil {
		t.Fatal("publisher accepted a gap")
	}
	incomplete, err := NewSharedLayer(1, LayerSnapshot{Layer: "spot"})
	if err != nil {
		t.Fatal(err)
	}
	if err := PublishSharedLayer(dir, incomplete); err == nil {
		t.Fatal("incomplete first snapshot consumed its sequence")
	}
	for _, p := range []SharedLayer{spot, spot, road, next} {
		if err := PublishSharedLayer(dir, p); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer server.Close()
	ctx := context.Background()
	for _, want := range []SharedLayer{spot, next, road} {
		got, err := ReadSharedLayer(ctx, server.Client(), server.URL, want.Layer, want.Sequence)
		if err != nil || got.SHA256 != want.SHA256 || string(got.Payload) != string(want.Payload) {
			t.Fatalf("read %s/%d: %v", want.Layer, want.Sequence, err)
		}
	}
	if _, err := ReadSharedLayer(ctx, server.Client(), server.URL, "segment", 2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing segment: %v", err)
	}
}

func TestSharedArchiveConcurrentConflict(t *testing.T) {
	dir := t.TempDir()
	first := archiveTestSnapshot(t, "spot", 1)
	part, err := first.decode()
	if err != nil {
		t.Fatal(err)
	}
	part.Snapshot.StaticSegments.Items[0].ParkingSegmentName.Zh_tw = "另一個路名"
	other, err := NewSharedLayer(1, part)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan string, 2)
	for _, p := range []SharedLayer{first, other} {
		wg.Add(1)
		go func(p SharedLayer) {
			defer wg.Done()
			if PublishSharedLayer(dir, p) == nil {
				results <- p.SHA256
			}
		}(p)
	}
	wg.Wait()
	if len(results) != 1 {
		t.Fatalf("concurrent immutable winners = %d", len(results))
	}
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer server.Close()
	got, err := ReadSharedLayer(context.Background(), server.Client(), server.URL, "spot", 1)
	if err != nil || got.SHA256 != <-results {
		t.Fatalf("different concurrent payload published: %v", err)
	}
}

func TestSharedArchiveRejectsRedirectAndInvalidResponses(t *testing.T) {
	var externalCalls atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalCalls.Add(1)
	}))
	defer other.Close()
	spot := archiveTestSnapshot(t, "spot", 1)
	for _, kind := range []string{"wrong-checksum", "wrong-layer", "wrong-sequence", "body-layer", "too-large", "trailing", "partial", "redirect"} {
		t.Run(kind, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := spot
				switch kind {
				case "wrong-checksum":
					p.SHA256 = "bad"
				case "wrong-layer":
					p.Layer = "segment"
				case "wrong-sequence":
					p.Sequence++
				case "body-layer":
					p.Payload = json.RawMessage(`{"layer":"segment","snapshot":{}}`)
					p.SHA256 = sharedDigest(p.Payload)
				case "too-large":
					w.Header().Set("Content-Length", fmt.Sprint(maxSharedObject+1))
				case "partial":
					w.WriteHeader(http.StatusPartialContent)
				case "redirect":
					http.Redirect(w, r, other.URL, http.StatusFound)
					return
				}
				_ = json.NewEncoder(w).Encode(p)
				if kind == "trailing" {
					fmt.Fprint(w, "{}")
				}
			}))
			defer s.Close()
			if _, err := ReadSharedLayer(context.Background(), s.Client(), s.URL, "spot", 1); err == nil || errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected error %v", err)
			}
		})
	}
	if externalCalls.Load() != 0 {
		t.Fatal("followed redirect")
	}
	for _, base := range []string{"http://192.0.2.1", "file:///tmp", "https://secret@example.org", other.URL + "?query=1"} {
		if _, err := ReadSharedLayer(context.Background(), nil, base, "spot", 1); err == nil {
			t.Fatalf("unsafe base %s", base)
		}
	}
}

func TestSharedArchivePreservesRawPayloadDuringReplay(t *testing.T) {
	dir := t.TempDir()
	spot := archiveTestSnapshot(t, "spot", 1)
	// This is valid producer JSON; the wire checksum is over the original
	// bytes, including indentation and this unescaped '<' inside a name.
	raw := bytes.Replace(spot.Payload, []byte("測試路"), []byte("測<試路"), 1)
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	spot.Payload = pretty.Bytes()
	spot.SHA256 = sharedDigest(spot.Payload)
	if err := PublishSharedLayer(dir, spot); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer server.Close()
	fromHTTP, err := ReadSharedLayer(context.Background(), server.Client(), server.URL, "spot", 1)
	if err != nil {
		t.Fatal(err)
	}
	var staged bytes.Buffer
	for _, seq := range []int64{1, 2} {
		fromHTTP.Sequence = seq
		if err := writeSharedObject(&staged, fromHTTP); err != nil {
			t.Fatal(err)
		}
	}
	dec := json.NewDecoder(&staged)
	for _, seq := range []int64{1, 2} {
		var got SharedLayer
		if err := dec.Decode(&got); err != nil || got.Sequence != seq || !bytes.Equal(got.Payload, spot.Payload) {
			t.Fatalf("stage seq %d lost original bytes: %v", seq, err)
		}
		if _, err := got.decode(); err != nil {
			t.Fatal(err)
		}
	}
}
