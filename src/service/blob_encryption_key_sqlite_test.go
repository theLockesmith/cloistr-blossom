package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

const (
	testKeyA = "0101010101010101010101010101010101010101010101010101010101010101"
	testKeyB = "0202020202020202020202020202020202020202020202020202020202020202"
)

// encryptedBlobFixture saves one blob through a service holding keyHex and
// returns its database plus a constructor for a second service reading it.
func encryptedBlobFixture(t *testing.T, keyHex, hash string, data []byte) (*sql.DB, func(*encryption.Encryptor) core.BlobStorage) {
	t.Helper()
	database, err := db.NewDBWithConfig(
		db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/enc.sqlite3"},
		"../../db/migrations",
	)
	if err != nil {
		t.Fatalf("open sqlite test database: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	queries := db.New(database)
	store, err := storage.NewLocalStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	newService := func(enc *encryption.Encryptor) core.BlobStorage {
		s, err := NewBlobService(database, queries, store, enc, "http://test.invalid", zap.NewNop())
		if err != nil {
			t.Fatalf("NewBlobService: %v", err)
		}
		return s
	}

	enc, err := encryption.NewEncryptor(keyHex)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	const pubkey = "0000000000000000000000000000000000000000000000000000000000000001"
	if _, err := newService(enc).Save(context.Background(), pubkey, hash, "", int64(len(data)), "text/plain", data, 1, core.EncryptionModeServer); err != nil {
		t.Fatalf("save: %v", err)
	}
	return database, newService
}

// A blob stored with server-side encryption used to come back as raw
// ciphertext from a server with no master key: GetFromHash decrypted only
// when an encryptor was configured, and otherwise returned the stored bytes
// as if they were the file. An unset ENCRYPTION_MASTER_KEY expands to an
// empty master_key, which turned encryption off without a word.
func TestGetFromHash_ServerEncryptedBlobWithoutKeyIsRefused(t *testing.T) {
	const hash = "00000000000000000000000000000000000000000000000000000000000000a1"
	data := []byte("plaintext the client uploaded")
	_, newService := encryptedBlobFixture(t, testKeyA, hash, data)

	blob, err := newService(nil).GetFromHash(context.Background(), hash)
	if err == nil {
		t.Fatalf("GetFromHash with no key served %d bytes instead of refusing", len(blob.Blob))
	}
	if !errors.Is(err, encryption.ErrKeyUnavailable) {
		t.Errorf("err = %v, want ErrKeyUnavailable", err)
	}
}

func TestGetFromHash_ServerEncryptedBlobWithWrongKeyIsRefused(t *testing.T) {
	const hash = "00000000000000000000000000000000000000000000000000000000000000a2"
	_, newService := encryptedBlobFixture(t, testKeyA, hash, []byte("secret"))

	wrong, err := encryption.NewEncryptor(testKeyB)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	if _, err := newService(wrong).GetFromHash(context.Background(), hash); !errors.Is(err, encryption.ErrDecryptionFailed) {
		t.Errorf("err = %v, want ErrDecryptionFailed", err)
	}
}

// During a rotation the server holds the new key as master_key and the old
// one as a previous key: blobs wrapped under either must still be served.
func TestGetFromHash_PreviousKeyStillDecrypts(t *testing.T) {
	const hash = "00000000000000000000000000000000000000000000000000000000000000a3"
	data := []byte("uploaded before the rotation")
	_, newService := encryptedBlobFixture(t, testKeyA, hash, data)

	rotated, err := encryption.NewEncryptor(testKeyB, testKeyA)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	blob, err := newService(rotated).GetFromHash(context.Background(), hash)
	if err != nil {
		t.Fatalf("GetFromHash: %v", err)
	}
	if !bytes.Equal(blob.Blob, data) {
		t.Errorf("served %q, want %q", blob.Blob, data)
	}
}

func mustEncryptor(t *testing.T, key string, previous ...string) *encryption.Encryptor {
	t.Helper()
	enc, err := encryption.NewEncryptor(key, previous...)
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}
	return enc
}

func TestCheckEncryptionKeys(t *testing.T) {
	ctx := context.Background()
	const hash = "00000000000000000000000000000000000000000000000000000000000000b1"
	database, _ := encryptedBlobFixture(t, testKeyA, hash, []byte("stored under key A"))

	cases := []struct {
		name      string
		enabled   bool
		masterKey string
		enc       *encryption.Encryptor
		wantErr   string
	}{
		// ENCRYPTION_MASTER_KEY unset expands to an empty master_key.
		{"enabled with empty key", true, "", nil, "master_key is empty"},
		{"encrypted blobs but encryption off", false, "", nil, "no master key is configured"},
		{"wrong key", true, testKeyB, mustEncryptor(t, testKeyB), "open none"},
		{"right key", true, testKeyA, mustEncryptor(t, testKeyA), ""},
		{"rotation: new key, old as previous", true, testKeyB, mustEncryptor(t, testKeyB, testKeyA), ""},
		{"rotation staged: old key, new as previous", true, testKeyA, mustEncryptor(t, testKeyA, testKeyB), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckEncryptionKeys(ctx, database, tc.enabled, tc.masterKey, tc.enc, zap.NewNop())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// A server with no encrypted blobs and encryption off has nothing to protect.
func TestCheckEncryptionKeys_NoEncryptedBlobs(t *testing.T) {
	database, err := db.NewDBWithConfig(
		db.DBConfig{Driver: "sqlite", DSN: t.TempDir() + "/empty.sqlite3"},
		"../../db/migrations",
	)
	if err != nil {
		t.Fatalf("open sqlite test database: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := CheckEncryptionKeys(context.Background(), database, false, "", nil, zap.NewNop()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
