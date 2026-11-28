package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestReadCredentials(t *testing.T) {
	creds, err := readCredentials(strings.NewReader("TDX_CLIENT_ID='test-id'\nTDX_CLIENT_SECRET=mock=secret\n"))
	if err != nil || creds.id != "test-id" || creds.secret != "mock=secret" {
		t.Fatal("expected the quoted ID and the full secret")
	}
	if _, err := readCredentials(strings.NewReader("TDX_CLIENT_SECRET=mock=secret")); err == nil {
		t.Fatal("missing ID accepted")
	}
}

func TestQueryFirst(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tokenStatus int
		spotStatus  int
		body        string
		wantErr     string
	}{
		{"Tainan live format", 200, 200, `{"CurbSpotParkingAvailabilities":[{"ParkingSpotID":"first","SpotStatus":2},{"ParkingSpotID":"second"}]}`, ""},
		{"documented format", 200, 200, `{"Items":[{"ParkingSpotID":"first","SpotStatus":2}]}`, ""},
		{"token denied", 401, 0, "", "HTTP 401"},
		{"rate limited", 200, 429, "", "HTTP 429"},
		{"empty", 200, 200, `{"CurbSpotParkingAvailabilities":[]}`, "沒有回傳車格"},
		{"missing array", 200, 200, `{}`, "缺少車格資料陣列"},
		{"bad item", 200, 200, `{"Items":[{}]}`, "ParkingSpotID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				status, body := tc.spotStatus, tc.body
				switch calls {
				case 1:
					if r.Method != http.MethodPost || r.URL.String() != tokenURL ||
						r.ParseForm() != nil || r.PostForm.Get("grant_type") != "client_credentials" ||
						r.PostForm.Get("client_id") != "test-id" || r.PostForm.Get("client_secret") != "mock=secret" {
						t.Fatal("unexpected token request")
					}
					status, body = tc.tokenStatus, `{"access_token":"test-token"}`
				case 2:
					if r.Method != http.MethodGet || r.URL.Host != "tdx.transportdata.tw" ||
						r.URL.Path != "/api/basic/v1/Parking/OnStreet/ParkingSpotAvailability/City/Tainan" ||
						r.URL.Query().Get("$top") != "1" || r.URL.Query().Get("$format") != "JSON" ||
						r.Header.Get("Authorization") != "Bearer test-token" {
						t.Fatal("unexpected spot request")
					}
				default:
					t.Fatal("unexpected additional request")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			var out bytes.Buffer
			err := queryFirst(client, credentials{"test-id", "mock=secret"}, &out)
			if tc.tokenStatus != http.StatusOK && calls != 1 {
				t.Fatal("queried spots after token failure")
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || out.Len() != 0 {
					t.Fatalf("unexpected error or output: %v, %q", err, &out)
				}
				return
			}
			var spot map[string]any
			if err != nil || json.Unmarshal(out.Bytes(), &spot) != nil || spot["ParkingSpotID"] != "first" || spot["SpotStatus"] != 2.0 {
				t.Fatalf("expected only the first complete item, got %q (%v)", &out, err)
			}
		})
	}
}
