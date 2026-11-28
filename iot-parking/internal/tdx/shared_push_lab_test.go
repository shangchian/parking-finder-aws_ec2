//go:build sharedsnapshotlab

package tdx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const sharedLabPushToken = "shared-snapshot-lab-device-token"

// Use the application's sender and only substitute its credential, clock and
// provider endpoint. Fail closed even if urllib attempts to use a proxy or DNS.
const sharedLabSend = `
import ipaddress, json, runpy, sys
from datetime import datetime
from urllib.parse import urlsplit

script, url, timestamp = sys.argv[1:]
endpoint = urlsplit(url)
assert endpoint.scheme == "http" and ipaddress.ip_address(endpoint.hostname).is_loopback
target = (endpoint.hostname, endpoint.port)
def local_only(event, args):
    if event == "socket.connect" and args[1] != target:
        raise RuntimeError("non-lab connection refused")
    if event == "socket.getaddrinfo" and args[:2] != target:
        raise RuntimeError("non-lab name resolution refused")
sys.addaudithook(local_only)

send = runpy.run_path(script)["send"]
send.__globals__["URL"] = url
send.__globals__["PROJECT"] = "snapshot-lab"
send.__globals__["time"].time = lambda: datetime.fromisoformat(timestamp).timestamp()
print(json.dumps(send(json.load(sys.stdin), "snapshot-lab-credential")))
`

func sendSharedLabPush(t *testing.T, pool *pgxpool.Pool, now time.Time) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	job, err := claimPush(ctx, pool, now)
	if err != nil {
		t.Fatalf("claim shared snapshot notification: %v", err)
	}
	if job == nil {
		t.Logf("shared snapshot sender: no deliverable event at %s", now.UTC().Format(time.RFC3339Nano))
		return "", false
	}
	verified, err := confirmPush(ctx, pool, job, now)
	if err != nil || verified == nil || verified.EventID != job.EventID || verified.Token != sharedLabPushToken {
		t.Fatalf("shared snapshot notification or test recipient did not pass confirmation: %v", err)
	}
	type providerPayload struct {
		Message struct {
			Token   string
			Data    map[string]string
			Android struct {
				TTL                   string
				RestrictedPackageName string `json:"restricted_package_name"`
				Notification          struct{ Tag string }
			}
			APNS struct{ Headers map[string]string }
		}
	}
	const path = "/v1/projects/snapshot-lab/messages:send"
	receipts := make(chan providerPayload, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload providerPayload
		if r.Method != http.MethodPost || r.URL.Path != path || r.Header.Get("Authorization") != "Bearer snapshot-lab-credential" ||
			json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&payload) != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		receipts <- payload
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"name":"projects/snapshot-lab/messages/received"}`)
	}))
	defer server.Close()
	script, err := filepath.Abs("../../dev/push-sender.py")
	if err != nil {
		t.Fatal(err)
	}
	jobJSON, err := json.Marshal(verified)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "python3", "-I", "-B", "-c", sharedLabSend, script, server.URL+path, now.UTC().Format(time.RFC3339Nano))
	cmd.Env = []string{"NO_PROXY=*"}
	cmd.Stdin = bytes.NewReader(jobJSON)
	status, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(status)) != `["sent", 0]` || len(receipts) != 1 {
		t.Fatalf("sender status %q, provider receipts %d, error %v", status, len(receipts), err)
	}
	payload := (<-receipts).Message
	if payload.Token != sharedLabPushToken || payload.Data["type"] != "REROUTE" || payload.Data["v"] != "1" || payload.Data["eventId"] != job.EventID {
		t.Fatal("provider received incorrect reroute data or recipient")
	}
	var ttl time.Duration
	switch verified.Platform {
	case "android":
		ttl, err = time.ParseDuration(payload.Android.TTL)
		remaining := verified.Until.Sub(now)
		if err != nil || ttl <= 0 || ttl > remaining+time.Millisecond || remaining-ttl >= 2*time.Second ||
			payload.Android.RestrictedPackageName != internalBundle || payload.Android.Notification.Tag != job.EventID {
			t.Fatalf("invalid Android envelope or TTL %q (remaining %s)", payload.Android.TTL, remaining)
		}
	case "ios":
		headers := payload.APNS.Headers
		expiration, err := strconv.ParseInt(headers["apns-expiration"], 10, 64)
		ttl = time.Unix(expiration, 0).Sub(now)
		if err != nil || expiration != verified.Until.Unix() || ttl <= 0 || headers["apns-topic"] != internalBundle || headers["apns-collapse-id"] != job.EventID {
			t.Fatalf("invalid APNs envelope or expiration %q", headers["apns-expiration"])
		}
	default:
		t.Fatal("unsupported test platform", verified.Platform)
	}
	if err := finishPush(ctx, pool, job, "sent", now, 0); err != nil {
		t.Fatal(err)
	}
	var acknowledged bool
	if err := pool.QueryRow(ctx, "SELECT done AND lease IS NULL FROM tdx_push_outbox WHERE event_id=$1", job.EventID).Scan(&acknowledged); err != nil || !acknowledged {
		t.Fatalf("delivery acknowledgement not persisted: %v", err)
	}
	t.Logf("shared snapshot sender: event=%s platform=%s ttl=%s provider=loopback HTTP=200 count=1 ack=done", job.EventID, verified.Platform, ttl)
	return job.EventID, true
}
