package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCheck(t *testing.T) {
	for _, status := range []int{200, 204, 404, 500} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		err := check(server.Client(), server.URL)
		server.Close()
		if (err == nil) != (status >= 200 && status < 300) {
			t.Errorf("status %d: unexpected result %v", status, err)
		}
	}
}

func TestCheckTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	if err := check(&http.Client{Timeout: 20 * time.Millisecond}, server.URL); err == nil {
		t.Fatal("expected timeout")
	}
}
