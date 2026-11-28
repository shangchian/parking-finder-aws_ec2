//go:build fluttercontract

package tdx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

// The fixture controls belong to this loopback test server only. The Flutter
// client uses the real HTTP handlers, installation storage adapter and models.
func TestFlutterWatchContract(t *testing.T) {
	pool := disposablePostGIS(t)
	var seconds atomic.Int64
	now := func() time.Time { return observed.Add(time.Duration(seconds.Load()) * time.Second) }
	load := func(sec, status int) error {
		_, err := Import(context.Background(), pool, streetSnapshot(sec, status), 80*time.Second, observed.Add(time.Duration(sec)*time.Second))
		if err == nil {
			seconds.Store(int64(sec))
		}
		return err
	}
	if err := load(0, 2); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterWatches(mux, pool, now)
	steps := map[string][2]int{"occupied": {12, 1}, "fresh-occupied": {85, 1}, "free": {91, 2}, "reserved": {92, 3}, "next-free": {95, 2}}
	mux.HandleFunc("POST /fixture/{step}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("step")
		if key == "near-expired" {
			seconds.Store(80)
		} else if key == "all-expired" {
			seconds.Store(90)
		} else {
			step, ok := steps[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if err := load(step[0], step[1]); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		w.WriteHeader(204)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "fvm", "flutter", "test", "--no-pub", "--reporter", "expanded", "--dart-define=TDX_TEST_API="+server.URL, "test/contract/tdx_watch_http.dart")
	cmd.Dir = "../../../../App"
	logs, err := cmd.CombinedOutput()
	t.Log(string(logs))
	if err != nil {
		t.Fatal(err)
	}
}
