package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSpotsHandler(t *testing.T) {
	tests := []struct {
		name   string
		spots  []map[string]string
		err    error
		status int
		body   string
	}{
		{name: "no geomagnetic spots", status: http.StatusOK, body: "[]"},
		{name: "existing spot", spots: []map[string]string{{"sid": "D99315", "status": "vacant"}}, status: http.StatusOK, body: `[{"sid":"D99315","status":"vacant"}]`},
		{name: "store error", err: errors.New("store unavailable"), status: http.StatusInternalServerError, body: "store unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := spotsHandler(func(context.Context) ([]map[string]string, error) { return tt.spots, tt.err })
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/spots", nil))
			if response.Code != tt.status || strings.TrimSpace(response.Body.String()) != tt.body {
				t.Fatalf("got HTTP %d %q, want HTTP %d %q", response.Code, response.Body.String(), tt.status, tt.body)
			}
			if tt.status == http.StatusOK && response.Header().Get("Content-Type") != "application/json" {
				t.Errorf("unexpected Content-Type: %s", response.Header().Get("Content-Type"))
			}
		})
	}
}
