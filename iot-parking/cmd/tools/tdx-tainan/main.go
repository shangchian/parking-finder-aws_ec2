// Command tdx-tainan reads the Tainan parking feeds and can stream map updates.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"iot-parking/internal/tdx"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	tokenURL = "https://tdx.transportdata.tw/auth/realms/TDXConnect/protocol/openid-connect/token"
	spotsURL = "https://tdx.transportdata.tw/api/basic/v1/Parking/OnStreet/ParkingSpotAvailability/City/Tainan?$top=1&$format=JSON"
)

type credentials struct {
	id     string
	secret string
}

func readCredentials(r io.Reader) (credentials, error) {
	var creds credentials
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		switch strings.TrimSpace(key) {
		case "TDX_CLIENT_ID":
			creds.id = value
		case "TDX_CLIENT_SECRET":
			creds.secret = value
		}
	}
	if err := scanner.Err(); err != nil {
		return credentials{}, err
	}
	if creds.id == "" || creds.secret == "" {
		return credentials{}, errors.New("tdx.env 缺少 TDX_CLIENT_ID 或 TDX_CLIENT_SECRET")
	}
	return creds, nil
}

func decodeResponse(client *http.Client, req *http.Request, target any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
		return errors.New("TDX 回應格式與預期的 JSON 不符")
	}
	return nil
}

type grant struct {
	AccessToken string `json:"access_token"`
	Expires     int    `json:"expires_in"`
}

func accessToken(client *http.Client, creds credentials) (grant, error) {
	return accessTokenContext(context.Background(), client, creds)
}

func accessTokenContext(ctx context.Context, client *http.Client, creds credentials) (grant, error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {creds.id},
		"client_secret": {creds.secret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return grant{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token grant
	if err := decodeResponse(client, req, &token); err != nil {
		return grant{}, fmt.Errorf("TDX 取得權杖失敗：%w", err)
	}
	if token.AccessToken == "" {
		return grant{}, errors.New("TDX 權杖回應缺少 access_token")
	}

	return token, nil
}

func queryFirst(client *http.Client, creds credentials, out io.Writer) error {
	token, err := accessToken(client, creds)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, spotsURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	req.Header.Set("Accept", "application/json")
	var result struct {
		CurbSpotParkingAvailabilities []json.RawMessage `json:"CurbSpotParkingAvailabilities"`
		Items                         []json.RawMessage `json:"Items"`
	}
	if err := decodeResponse(client, req, &result); err != nil {
		return fmt.Errorf("TDX 台南車格查詢失敗：%w", err)
	}
	// The live Tainan endpoint uses the named list. The published schema uses Items.
	spots := result.CurbSpotParkingAvailabilities
	if spots == nil {
		spots = result.Items
	}
	if spots == nil {
		return errors.New("TDX 回應缺少車格資料陣列")
	}
	if len(spots) == 0 {
		return errors.New("TDX 查詢成功，但台南目前沒有回傳車格資料")
	}
	var spot struct {
		ID string `json:"ParkingSpotID"`
	}
	if err := json.Unmarshal(spots[0], &spot); err != nil || spot.ID == "" {
		return errors.New("TDX 第一筆資料缺少有效的 ParkingSpotID")
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(spots[0])
}

func run() error {
	if len(os.Args) > 1 && os.Args[1] == "publish-shared-object" {
		if len(os.Args) != 4 {
			return errors.New("use publish-shared-object DIR SEQUENCE")
		}
		return publishSharedObject(os.Args[2], os.Args[3], os.Stdin)
	}
	if len(os.Args) > 1 && (os.Args[1] == "publish-shared" || os.Args[1] == "mirror-shared") {
		if len(os.Args) != 3 {
			return errors.New("use publish-shared DIR or mirror-shared BASE_URL")
		}
		if os.Args[1] == "publish-shared" {
			return publishShared(os.Args[2], os.Stdin)
		}
		return mirrorShared(context.Background(), os.Args[2])
	}
	if len(os.Args) == 2 && os.Args[1] == "import-map-layers" {
		return importMapLayers(os.Stdin, os.Stderr)
	}
	snapshot := flag.Bool("snapshot", false, "collect complete Tainan feeds as a JSON snapshot")
	cacheFile := flag.String("static-cache", "", "optional local path for public static geometry")
	watch := flag.Bool("watch", false, "stream complete snapshots each minute until interrupted")
	mapLayers := flag.Bool("map-layers", false, "emit completed spot and segment layers separately for the map importer")
	timings := flag.Bool("timings", false, "write collection timing events to stderr")
	flag.Parse()
	if flag.NArg() != 0 || (*mapLayers && !*snapshot && !*watch) {
		return errors.New("use -snapshot or -watch with -map-layers, or the import-map-layers subcommand")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	file, err := os.Open(filepath.Join(home, ".config", "parking-finder", "tdx.env"))
	if err != nil {
		return err
	}
	defer file.Close()
	creds, err := readCredentials(file)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if !*snapshot && !*watch {
		return queryFirst(client, creds, os.Stdout)
	}
	var cache tdx.StaticCache
	if *cacheFile != "" {
		if f, e := os.Open(*cacheFile); e == nil {
			_ = json.NewDecoder(f).Decode(&cache)
			f.Close()
		}
	}
	var token grant
	var expires time.Time
	var logger *slog.Logger
	if *timings {
		logger = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	collector := tdx.Collector{Client: client, BaseURL: "https://tdx.transportdata.tw/api/basic/v1/Parking/OnStreet", Timing: logger}
	if *watch && *mapLayers {
		return watchMapLayers(context.Background(), collector, func(ctx context.Context) (grant, error) {
			return accessTokenContext(ctx, client, creds)
		}, &cache, *cacheFile, os.Stdout, time.Minute)
	}
	streamSeq := 1
	for cycle := 1; ; cycle++ {
		var timing *slog.Logger
		started := time.Now()
		if logger != nil {
			timing = logger.With("cycle", cycle)
			timing.Info("tdx.snapshot_started")
		}
		if !time.Now().Before(expires) {
			token, err = accessToken(client, creds)
			expires = time.Now().Add(time.Duration(token.Expires)*time.Second - 30*time.Second)
		}
		if err == nil {
			collector.Token, collector.Timing = token.AccessToken, timing
			err = writeCycle(collector, &cache, *cacheFile, *mapLayers, os.Stdout, &streamSeq, started)
		}
		if err != nil && timing != nil {
			timing.Info("tdx.snapshot_failed", "elapsed_ms", time.Since(started).Milliseconds())
		}
		if !*watch {
			return err
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			expires = time.Time{}
		}
		time.Sleep(time.Minute)
	}
}
func saveStaticCache(cache *tdx.StaticCache, cacheFile string) error {
	b, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(cacheFile), ".tdx-static-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), cacheFile)
}

func sendSnapshot(out io.Writer, timing *slog.Logger, nextSeq *int, started time.Time, hit bool, data tdx.Snapshot, payload any) error {
	seq := *nextSeq
	if timing != nil {
		timing.Info("tdx.snapshot_ready", "stream_seq", seq, "elapsed_ms", time.Since(started).Milliseconds(), "static_cache_hit", hit, "spot_source", data.LiveSpots.SourceTime, "spot_version", data.LiveSpots.Version, "segment_source", data.LiveSegments.SourceTime, "segment_version", data.LiveSegments.Version)
	}
	if err := json.NewEncoder(out).Encode(payload); err != nil {
		return err
	}
	*nextSeq = seq + 1
	if timing != nil {
		timing.Info("tdx.snapshot_sent", "stream_seq", seq, "elapsed_ms", time.Since(started).Milliseconds())
	}
	return nil
}

func writeCycle(collector tdx.Collector, cache *tdx.StaticCache, cacheFile string, mapLayers bool, out io.Writer, nextSeq *int, started time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	previous := cache.Fetched
	cacheSaved := false
	emit := func(layer string, data tdx.Snapshot, payload any) error {
		hit := previous.Equal(cache.Fetched)
		if cacheFile != "" && !hit && !cacheSaved {
			if err := saveStaticCache(cache, cacheFile); err != nil {
				return err
			}
			cacheSaved = true
		}
		timing := collector.Timing
		if timing != nil {
			timing = timing.With("layer", layer)
		}
		return sendSnapshot(out, timing, nextSeq, started, hit, data, payload)
	}
	if mapLayers {
		return collector.CollectMapLayers(ctx, cache, func(s tdx.LayerSnapshot) error {
			return emit(s.Layer, s.Snapshot, s)
		})
	}
	s, err := collector.Collect(ctx, cache)
	if err != nil {
		return err
	}
	return emit("full", s, s)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
