package service

import (
	"context"
	"database/sql"
	"fmt"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
)

// RewrapReport counts what RewrapDEKs found and did. It holds blob hashes,
// never key material.
type RewrapReport struct {
	Total     int      // server-encrypted blobs examined
	Current   int      // DEK already under the current master key
	Previous  int      // DEK under a previous key: rewrapped, or would be in a dry run
	Rewrapped int      // DEKs written back under the current key (apply only)
	Changed   []string // row changed between read and write; left for a rerun
	Failed    []string // no configured key opens the DEK; left untouched
}

// RewrapDEKs moves every server-encrypted blob's DEK onto enc's current master
// key, reading it with any of enc's keys. Only blobs.encrypted_dek changes; the
// stored bytes are encrypted with the DEK itself and stay as they are.
//
// With apply false nothing is written: each DEK is unwrapped and counted. With
// apply true each new wrap is checked under the current key before it is
// written, and the write only lands if the row still holds the DEK that was
// read, so a concurrent change is reported rather than overwritten. Rows
// already under the current key are skipped, which makes a rerun safe.
func RewrapDEKs(ctx context.Context, database *sql.DB, enc *encryption.Encryptor, apply bool, batchSize int, log *zap.Logger) (*RewrapReport, error) {
	if !enc.IsEnabled() {
		return nil, encryption.ErrKeyUnavailable
	}
	if batchSize <= 0 {
		batchSize = 500
	}
	report := &RewrapReport{}

	after := ""
	for {
		rows, err := database.QueryContext(ctx,
			`SELECT hash, encrypted_dek FROM blobs
			 WHERE encryption_mode = 'server' AND hash > $1
			 ORDER BY hash LIMIT $2`, after, batchSize)
		if err != nil {
			return report, fmt.Errorf("read blobs after %q: %w", after, err)
		}
		var batch []rewrapRow
		for rows.Next() {
			var r rewrapRow
			var wrapped sql.NullString
			if err := rows.Scan(&r.hash, &wrapped); err != nil {
				rows.Close()
				return report, fmt.Errorf("read blobs: %w", err)
			}
			r.wrapped = wrapped.String
			batch = append(batch, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return report, fmt.Errorf("read blobs: %w", err)
		}
		if len(batch) == 0 {
			return report, nil
		}
		after = batch[len(batch)-1].hash

		var toWrite []rewrapRow
		for _, r := range batch {
			report.Total++
			newWrapped, rewrapped, err := enc.RewrapDEK(r.wrapped)
			switch {
			case err != nil:
				report.Failed = append(report.Failed, r.hash)
				log.Error("no configured master key opens this blob's DEK", zap.String("hash", r.hash))
			case !rewrapped:
				report.Current++
			default:
				report.Previous++
				r.rewrapped = newWrapped
				toWrite = append(toWrite, r)
			}
		}

		if apply && len(toWrite) > 0 {
			if err := writeRewrapped(ctx, database, toWrite, report); err != nil {
				return report, err
			}
		}
		log.Info("rewrap batch done",
			zap.Bool("apply", apply),
			zap.Int("examined", report.Total),
			zap.Int("previous_key", report.Previous),
			zap.Int("rewrapped", report.Rewrapped),
			zap.Int("failed", len(report.Failed)))

		if len(batch) < batchSize {
			return report, nil
		}
	}
}

type rewrapRow struct{ hash, wrapped, rewrapped string }

func writeRewrapped(ctx context.Context, database *sql.DB, rows []rewrapRow, report *RewrapReport) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rewrap batch: %w", err)
	}
	defer tx.Rollback()
	var written int
	var changed []string
	for _, r := range rows {
		res, err := tx.ExecContext(ctx,
			`UPDATE blobs SET encrypted_dek = $1
			 WHERE hash = $2 AND encryption_mode = 'server' AND encrypted_dek = $3`,
			r.rewrapped, r.hash, r.wrapped)
		if err != nil {
			return fmt.Errorf("rewrap blob %s: %w", r.hash, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("rewrap blob %s: %w", r.hash, err)
		}
		if n == 0 {
			changed = append(changed, r.hash)
			continue
		}
		written++
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit rewrap batch: %w", err)
	}
	report.Rewrapped += written
	report.Changed = append(report.Changed, changed...)
	return nil
}
