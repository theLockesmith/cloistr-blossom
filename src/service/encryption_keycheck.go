package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
)

// keyCheckSample is how many of the newest server-encrypted blobs the startup
// check tries to unwrap.
const keyCheckSample = 20

// CheckEncryptionKeys refuses a key setup that would leave stored blobs
// unreadable, so the server fails at startup instead of serving errors (or,
// before GetFromHash refused it, ciphertext) per request. It errors when
// encryption is enabled with an empty master key, when server-encrypted blobs
// exist and no key is configured, and when the configured keys open none of
// the newest server-encrypted blobs' DEKs. Some of the sample failing is
// logged, not fatal, so one damaged row cannot keep the server down.
// enc is nil when encryption is off.
func CheckEncryptionKeys(ctx context.Context, database *sql.DB, enabled bool, masterKey string, enc *encryption.Encryptor, log *zap.Logger) error {
	if enabled && masterKey == "" {
		return errors.New("encryption.enabled is true but encryption.master_key is empty (is ENCRYPTION_MASTER_KEY set?)")
	}

	rows, err := database.QueryContext(ctx,
		`SELECT hash, encrypted_dek FROM blobs WHERE encryption_mode = 'server' ORDER BY created DESC LIMIT $1`,
		keyCheckSample)
	if err != nil {
		return fmt.Errorf("read server-encrypted blobs: %w", err)
	}
	defer rows.Close()

	var sampled, opened int
	var failed []string
	for rows.Next() {
		var hash string
		var wrapped sql.NullString
		if err := rows.Scan(&hash, &wrapped); err != nil {
			return fmt.Errorf("read server-encrypted blobs: %w", err)
		}
		sampled++
		if enc == nil {
			continue
		}
		if _, _, err := enc.UnwrapDEK(wrapped.String); err == nil {
			opened++
		} else {
			failed = append(failed, hash)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read server-encrypted blobs: %w", err)
	}

	switch {
	case sampled == 0:
		return nil
	case enc == nil:
		return errors.New("blobs are stored with server-side encryption but no master key is configured; set encryption.enabled and encryption.master_key")
	case opened == 0:
		return fmt.Errorf("the configured master key(s) open none of the %d newest server-encrypted blobs; wrong ENCRYPTION_MASTER_KEY?", sampled)
	case len(failed) > 0:
		log.Error("some server-encrypted blobs cannot be decrypted with the configured master key(s)",
			zap.Int("sampled", sampled),
			zap.Strings("hashes", failed))
	}
	return nil
}
