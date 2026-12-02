//go:build integration

package service

import (
	"context"
	"fmt"
	"testing"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
)

// RewrapDEKs and CheckEncryptionKeys against Postgres, the production database.
func TestRewrapDEKs_Postgres(t *testing.T) {
	if integrationDB == nil {
		t.Skip("no ephemeral postgres available; start docker to run rewrap integration tests")
	}
	ctx := context.Background()
	oldKey := mustEncryptor(t, testKeyA)
	rotated := mustEncryptor(t, testKeyB, testKeyA)
	newOnly := mustEncryptor(t, testKeyB)

	var hashes []string
	for i := 0; i < 7; i++ {
		h := fmt.Sprintf("%064x", 0xe0000+i)
		sealed, err := oldKey.Encrypt([]byte(h))
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		if _, err := integrationDB.Exec(
			`INSERT INTO blobs (pubkey, hash, type, size, blob, created, encryption_mode, encrypted_dek, encryption_nonce, original_size)
			 VALUES ('p', $1, 'text/plain', $2, $3, $4, 'server', $5, $6, $7)`,
			h, len(sealed.Ciphertext), sealed.Ciphertext, 1000+i, sealed.EncryptedDEK, sealed.Nonce, sealed.OriginalSize); err != nil {
			t.Fatalf("insert %s: %v", h, err)
		}
		hashes = append(hashes, h)
	}
	t.Cleanup(func() {
		for _, h := range hashes {
			_, _ = integrationDB.Exec(`DELETE FROM blobs WHERE hash = $1`, h)
		}
	})

	if err := CheckEncryptionKeys(ctx, integrationDB, true, testKeyB, newOnly, zap.NewNop()); err == nil {
		t.Fatal("startup check passed with a key that opens none of the stored DEKs")
	}
	if err := CheckEncryptionKeys(ctx, integrationDB, true, testKeyB, rotated, zap.NewNop()); err != nil {
		t.Fatalf("startup check with old key as previous: %v", err)
	}

	if _, err := RewrapDEKs(ctx, integrationDB, rotated, false, 3, zap.NewNop()); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	report, err := RewrapDEKs(ctx, integrationDB, rotated, true, 3, zap.NewNop())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if report.Rewrapped < len(hashes) || len(report.Changed) != 0 {
		t.Fatalf("apply report = %+v", report)
	}

	for _, h := range hashes {
		var wrapped, nonce string
		var ciphertext []byte
		if err := integrationDB.QueryRow(`SELECT encrypted_dek, encryption_nonce, blob FROM blobs WHERE hash = $1`, h).Scan(&wrapped, &nonce, &ciphertext); err != nil {
			t.Fatalf("read %s: %v", h, err)
		}
		plain, err := newOnly.Decrypt(&encryption.EncryptedBlob{Ciphertext: ciphertext, EncryptedDEK: wrapped, Nonce: nonce, EncryptionMode: encryption.ModeServer})
		if err != nil || string(plain) != h {
			t.Fatalf("%s does not decrypt under the new key alone: %v", h, err)
		}
	}

	if err := CheckEncryptionKeys(ctx, integrationDB, true, testKeyB, newOnly, zap.NewNop()); err != nil {
		t.Fatalf("startup check with only the new key after rewrap: %v", err)
	}
	again, err := RewrapDEKs(ctx, integrationDB, rotated, true, 3, zap.NewNop())
	if err != nil || again.Rewrapped != 0 {
		t.Fatalf("rerun rewrapped %d (err %v), want 0", again.Rewrapped, err)
	}
}
