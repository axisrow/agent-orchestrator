package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// Existing CDC high water (not MAX(change_log.seq), which can decrease after
// retention or DeleteSession). The session seed's existing trigger writes
// this atomically; neither manual Spawn nor replay needs a new writer.
const runOccupancyCDCSequenceSQL = `SELECT COALESCE(
(SELECT seq FROM sqlite_sequence WHERE name='change_log'), 0)`

// Only compact occupancy identity metadata, never prompts, reports, provider
// data or CDC payload. Ordered reads and a typed streaming encoding avoid
// delimiter aliases and unbounded transcript copies.
const runOccupancyWorkersSQL = `SELECT id, revision FROM sessions
WHERE kind='worker' AND is_terminated=0 ORDER BY id`
const runOccupancyClaimsSQL = `SELECT id, status, attempt_count, session_id, spawn_client_request_id
FROM batch_intake_items WHERE status IN ('pending','claimed') ORDER BY id`

// The conservative floor counts each nonterminated worker once, plus claims
// without such a linked row. Exited/paused/unconfirmed workers do not create
// free capacity merely by changing activity; no runtime is touched.
const durableOccupancyFloorSQL = `SELECT
(SELECT COUNT(*) FROM sessions WHERE kind = 'worker' AND is_terminated = 0)
+
(SELECT COUNT(*) FROM batch_intake_items i WHERE i.status = 'claimed' AND NOT EXISTS
 (SELECT 1 FROM sessions s WHERE s.id = i.session_id AND s.kind = 'worker' AND s.is_terminated = 0))`

// runOccupancyQueryer is the read subset of gen.DBTX. All callers must pass the
// same transaction as the existing window/lease check, never a pool that can
// observe different commits between queries.
type runOccupancyQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type batchRunOccupancyBasis struct {
	CDCSequence int64
	Digest      string
	Floor       int
}

func readBatchRunOccupancyBasis(ctx context.Context, tx runOccupancyQueryer) (batchRunOccupancyBasis, error) {
	var out batchRunOccupancyBasis
	if tx == nil {
		return out, errors.New("occupancy requires its own transaction")
	}
	if err := tx.QueryRowContext(ctx, runOccupancyCDCSequenceSQL).Scan(&out.CDCSequence); err != nil {
		return out, err
	}
	if out.CDCSequence < 0 {
		return out, errors.New("invalid CDC sequence")
	}
	if err := tx.QueryRowContext(ctx, durableOccupancyFloorSQL).Scan(&out.Floor); err != nil {
		return out, err
	}
	if out.Floor < 0 {
		return out, errors.New("invalid occupancy floor")
	}

	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	// Domain-separate the two ordered streams. An empty section is also
	// encoded, so section boundaries and nullable identities are unambiguous.
	if err := encoder.Encode("batch-occupancy-v1:workers"); err != nil {
		return out, err
	}
	workerRows, err := tx.QueryContext(ctx, runOccupancyWorkersSQL)
	if err != nil {
		return out, err
	}
	if err := encodeRunWorkers(workerRows, encoder); err != nil {
		return out, err
	}
	if err := encoder.Encode("batch-occupancy-v1:items"); err != nil {
		return out, err
	}
	itemRows, err := tx.QueryContext(ctx, runOccupancyClaimsSQL)
	if err != nil {
		return out, err
	}
	if err := encodeRunItems(itemRows, encoder); err != nil {
		return out, err
	}
	out.Digest = hex.EncodeToString(hash.Sum(nil))
	return out, nil
}

func encodeRunWorkers(rows *sql.Rows, encoder *json.Encoder) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row struct {
			ID       string
			Revision int64
		}
		if err := rows.Scan(&row.ID, &row.Revision); err != nil {
			return err
		}
		if row.ID == "" || row.Revision < 0 {
			return errors.New("invalid worker occupancy identity")
		}
		if err := encoder.Encode(row); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return rows.Close()
}

func encodeRunItems(rows *sql.Rows, encoder *json.Encoder) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row struct {
			ID, Status string
			Attempt    int64
			Session    sql.NullString
			Request    string
		}
		if err := rows.Scan(&row.ID, &row.Status, &row.Attempt, &row.Session, &row.Request); err != nil {
			return err
		}
		if row.ID == "" || row.Request == "" || row.Attempt < 0 ||
			(row.Status != "pending" && row.Status != "claimed") {
			return errors.New("invalid batch occupancy identity")
		}
		if err := encoder.Encode(row); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return rows.Close()
}
