package tdx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Only the opt-in internal mirror creates this receipt ledger. Source versions
// describe TDX observations; sequence numbers describe immutable deliveries.
const sharedReceipts = `CREATE TABLE IF NOT EXISTS tdx_shared_receipts_v1 (
	layer text NOT NULL CHECK (layer IN ('spot','segment')),
	seq bigint NOT NULL CHECK (seq > 0),
	digest text NOT NULL,
	PRIMARY KEY(layer,seq)
)`

// SharedCursor also works on an empty database without creating any tables.
func SharedCursor(ctx context.Context, pool *pgxpool.Pool, layer string) (int64, error) {
	if !validSharedLayer(layer) {
		return 0, errors.New("invalid shared layer")
	}
	var installed bool
	err := pool.QueryRow(ctx, "SELECT to_regclass(current_schema() || '.tdx_shared_receipts_v1') IS NOT NULL").Scan(&installed)
	if err != nil || !installed {
		return 0, err
	}
	var cursor int64
	err = pool.QueryRow(ctx, "SELECT COALESCE(max(seq),0) FROM tdx_shared_receipts_v1 WHERE layer=$1", layer).Scan(&cursor)
	return cursor, err
}

func applyShared(ctx context.Context, tx pgx.Tx, packet SharedLayer, now time.Time) (bool, error) {
	part, err := packet.decode()
	if err != nil {
		return false, err
	}
	var digest string
	err = tx.QueryRow(ctx, "SELECT digest FROM tdx_shared_receipts_v1 WHERE layer=$1 AND seq=$2", packet.Layer, packet.Sequence).Scan(&digest)
	if err == nil {
		if digest != packet.SHA256 {
			return false, fmt.Errorf("%s/%d conflicts with committed snapshot", packet.Layer, packet.Sequence)
		}
		return false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	var next int64
	if err = tx.QueryRow(ctx, "SELECT COALESCE(max(seq),0)+1 FROM tdx_shared_receipts_v1 WHERE layer=$1", packet.Layer).Scan(&next); err != nil {
		return false, err
	}
	if packet.Sequence != next {
		return false, fmt.Errorf("%s: expected sequence %d, received %d", packet.Layer, next, packet.Sequence)
	}
	rows, err := part.Snapshot.rows(part.Layer, 3*time.Minute, now)
	if err != nil {
		return false, err
	}
	if _, err = storeSnapshot(ctx, tx, part.Snapshot, rows, now, part.Layer, part.Layer == "spot"); err != nil {
		return false, err
	}
	// storeSnapshot normally stages just one snapshot per transaction. The
	// mirror may consume several in a row before exposing a recovered watch.
	if _, err = tx.Exec(ctx, "DROP TABLE pg_temp.tdx_stage"); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, "INSERT INTO tdx_shared_receipts_v1(layer,seq,digest) VALUES($1,$2,$3)", packet.Layer, packet.Sequence, packet.SHA256)
	return err == nil, err
}

func withSharedTransaction(ctx context.Context, pool *pgxpool.Pool, apply func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(73624611)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, sharedReceipts); err != nil {
			return err
		}
		return apply(tx)
	})
}

func ApplySharedLayer(ctx context.Context, pool *pgxpool.Pool, packet SharedLayer, now time.Time) (bool, error) {
	var applied bool
	err := withSharedTransaction(ctx, pool, func(tx pgx.Tx) error {
		var err error
		applied, err = applyShared(ctx, tx, packet, now)
		return err
	})
	return applied && err == nil, err
}

// CatchUpSharedLayer reads the contiguous history before taking the DB lock.
// Maps, watch transitions and receipts become visible together, so a sender
// cannot claim an occupied event halfway through replaying its recovery.
// Spool on disk to keep memory bounded to one layer snapshot at a time.
func CatchUpSharedLayer(ctx context.Context, pool *pgxpool.Pool, client *http.Client, baseURL, layer string, now time.Time) (int, error) {
	cursor, err := SharedCursor(ctx, pool, layer)
	if err != nil {
		return 0, err
	}
	first, err := ReadSharedLayer(ctx, client, baseURL, layer, cursor+1)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	f, err := os.CreateTemp("", "tdx-layer-replay-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	for packet := first; ; {
		if err = writeSharedObject(f, packet); err != nil {
			return 0, err
		}
		packet, err = ReadSharedLayer(ctx, client, baseURL, layer, packet.Sequence+1)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	dec := json.NewDecoder(f)
	count := 0
	err = withSharedTransaction(ctx, pool, func(tx pgx.Tx) error {
		if now.IsZero() {
			now = time.Now()
		}
		for {
			var packet SharedLayer
			if err := dec.Decode(&packet); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			applied, err := applyShared(ctx, tx, packet, now)
			if err != nil {
				return err
			}
			if applied {
				count++
			}
		}
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
