package tdx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// SharedLayer carries one complete collector output. Sequences start at one
// independently for spots and segments and survive publisher restarts.
type SharedLayer struct {
	Layer    string          `json:"layer"`
	Sequence int64           `json:"sequence"`
	SHA256   string          `json:"sha256"`
	Payload  json.RawMessage `json:"payload"`
}

// Bounds both downloads and local reads. Current city-wide layers fit well
// within 64 MiB including their static catalogs and the envelope.
const maxSharedObject = 64 << 20

func validSharedLayer(layer string) bool { return layer == "spot" || layer == "segment" }

func sharedDigest(payload []byte) string {
	sum := sha256.Sum256(bytes.TrimSpace(payload))
	return hex.EncodeToString(sum[:])
}

func NewSharedLayer(sequence int64, part LayerSnapshot) (SharedLayer, error) {
	if sequence < 1 || !validSharedLayer(part.Layer) {
		return SharedLayer{}, errors.New("invalid shared snapshot identity")
	}
	raw, err := json.Marshal(part)
	if err != nil {
		return SharedLayer{}, err
	}
	return SharedLayer{Layer: part.Layer, Sequence: sequence, SHA256: sharedDigest(raw), Payload: raw}, nil
}

func (p SharedLayer) decode() (LayerSnapshot, error) {
	if !validSharedLayer(p.Layer) || p.Sequence < 1 || len(p.Payload) > maxSharedObject || p.SHA256 != sharedDigest(p.Payload) {
		return LayerSnapshot{}, errors.New("invalid shared snapshot identity, size or checksum")
	}
	var part LayerSnapshot
	if err := json.Unmarshal(p.Payload, &part); err != nil {
		return LayerSnapshot{}, err
	}
	if part.Layer != p.Layer {
		return LayerSnapshot{}, errors.New("snapshot body and envelope name different layers")
	}
	return part, nil
}

func sharedFilename(sequence int64) string { return strconv.FormatInt(sequence, 10) + ".json" }

func readSharedObject(reader io.Reader, layer string, seq int64) (SharedLayer, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxSharedObject+1))
	if err != nil {
		return SharedLayer{}, err
	}
	if len(data) > maxSharedObject {
		return SharedLayer{}, errors.New("shared snapshot envelope too large")
	}
	var p SharedLayer
	if err := json.Unmarshal(data, &p); err != nil {
		return SharedLayer{}, fmt.Errorf("invalid snapshot envelope: %w", err)
	}
	if p.Layer != layer || p.Sequence != seq {
		return SharedLayer{}, errors.New("shared snapshot identity differs from requested object")
	}
	if _, err := p.decode(); err != nil {
		return SharedLayer{}, err
	}
	return p, nil
}

// Preserve interior JSON bytes between publisher, HTTP transport and local
// replay. Re-marshaling a RawMessage can compact whitespace and escape '<'.
func writeSharedObject(w io.Writer, p SharedLayer) error {
	header := fmt.Sprintf(`{"layer":%q,"sequence":%d,"sha256":%q,"payload":`, p.Layer, p.Sequence, p.SHA256)
	raw := bytes.TrimSpace(p.Payload)
	if len(header)+len(raw)+1 > maxSharedObject {
		return errors.New("shared snapshot envelope too large")
	}
	if _, err := io.WriteString(w, header); err != nil {
		return err
	}
	if _, err := w.Write(raw); err != nil {
		return err
	}
	_, err := io.WriteString(w, "}")
	return err
}

// PublishSharedLayer writes into a publisher-owned local spool. Atomic link
// makes an object visible only after its contents are complete and synced,
// while refusing to overwrite a different concurrent winner.
func PublishSharedLayer(spool string, p SharedLayer) error {
	if spool == "" {
		return errors.New("shared snapshot directory is required")
	}
	part, err := p.decode()
	if err != nil {
		return err
	}
	if _, err := part.Snapshot.rows(part.Layer, 3*time.Minute, time.Now()); err != nil {
		return fmt.Errorf("incomplete shared snapshot: %w", err)
	}
	dir := filepath.Join(spool, p.Layer)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if p.Sequence > 1 {
		before, err := os.Stat(filepath.Join(dir, sharedFilename(p.Sequence-1)))
		if err != nil {
			return fmt.Errorf("missing previous snapshot %s/%d: %w", p.Layer, p.Sequence-1, err)
		}
		if !before.Mode().IsRegular() {
			return errors.New("previous snapshot is not a file")
		}
	}

	tmp, err := os.CreateTemp(dir, ".publishing-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = writeSharedObject(tmp, p)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	path := filepath.Join(dir, sharedFilename(p.Sequence))
	if err := os.Link(tmp.Name(), path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		existing, err := os.Open(path)
		if err != nil {
			return err
		}
		defer existing.Close()
		prior, err := readSharedObject(existing, p.Layer, p.Sequence)
		if err != nil {
			return err
		}
		if prior.SHA256 != p.SHA256 {
			return errors.New("conflicting contents for published snapshot")
		}
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ReadSharedLayer retrieves one immutable object. A missing next object is
// distinct from invalid bytes and transient network errors.
func ReadSharedLayer(ctx context.Context, client *http.Client, baseURL, layer string, seq int64) (SharedLayer, error) {
	if !validSharedLayer(layer) || seq < 1 {
		return SharedLayer{}, errors.New("invalid shared snapshot identity")
	}
	base, err := url.Parse(baseURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.Fragment != "" || base.RawQuery != "" || base.ForceQuery {
		return SharedLayer{}, errors.New("invalid shared snapshot source URL")
	}
	if base.Scheme != "https" && !(base.Scheme == "http" && net.ParseIP(base.Hostname()).IsLoopback()) {
		return SharedLayer{}, errors.New("shared snapshot source requires HTTPS or a loopback HTTP address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath(layer, sharedFilename(seq)).String(), nil)
	if err != nil {
		return SharedLayer{}, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	// Copy the settings so concurrent reads do not mutate a caller's client.
	getter := *client
	getter.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if getter.Timeout == 0 {
		getter.Timeout = 30 * time.Second
	}
	res, err := getter.Do(req)
	if err != nil {
		return SharedLayer{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return SharedLayer{}, fmt.Errorf("snapshot %s/%d: %w", layer, seq, os.ErrNotExist)
	}
	if res.StatusCode != http.StatusOK {
		return SharedLayer{}, fmt.Errorf("snapshot source returned HTTP %d", res.StatusCode)
	}
	if res.ContentLength > maxSharedObject {
		return SharedLayer{}, errors.New("shared snapshot envelope too large")
	}
	return readSharedObject(res.Body, layer, seq)
}
