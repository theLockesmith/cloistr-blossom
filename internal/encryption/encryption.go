// Package encryption provides server-side encryption at rest using AES-256-GCM.
//
// Architecture:
//   - Each blob gets a unique DEK (Data Encryption Key)
//   - DEKs are encrypted with the master KEK (Key Encryption Key)
//   - Blobs are encrypted with their DEK using AES-256-GCM
//   - The encrypted DEK and nonce are stored alongside the blob
//
// This provides:
//   - Per-blob unique keys (compromise of one doesn't expose others)
//   - Fast key rotation (just re-encrypt DEKs, not blobs)
//   - Protection against storage system compromise
package encryption

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// EncryptionMode represents the encryption state of a blob.
type EncryptionMode string

const (
	// ModeNone indicates plaintext storage (no encryption).
	ModeNone EncryptionMode = "none"
	// ModeServer indicates server-side encryption at rest.
	ModeServer EncryptionMode = "server"
	// ModeE2E indicates end-to-end encryption (client-encrypted, server cannot decrypt).
	ModeE2E EncryptionMode = "e2e"
)

// EncryptedBlob contains an encrypted blob and its metadata.
type EncryptedBlob struct {
	Ciphertext     []byte // Encrypted blob data
	EncryptedDEK   string // Base64-encoded DEK encrypted with KEK
	Nonce          string // Base64-encoded 12-byte nonce
	OriginalSize   int64  // Size before encryption
	EncryptionMode EncryptionMode
}

// Encryptor handles blob encryption and decryption.
type Encryptor struct {
	kek    []byte      // Key Encryption Key (master key)
	kekGCM cipher.AEAD // GCM cipher for encrypting DEKs
	// previous holds retired master keys. They only unwrap DEKs, never wrap
	// them, so blobs stored before a key rotation stay readable until their
	// DEKs are rewrapped under the current key.
	previous []cipher.AEAD
}

var (
	ErrInvalidKeyLength   = errors.New("key must be 32 bytes (256 bits)")
	ErrInvalidHexKey      = errors.New("key must be valid hex-encoded 32 bytes")
	ErrDecryptionFailed   = errors.New("decryption failed: invalid ciphertext or key")
	ErrEncryptionDisabled = errors.New("encryption is not enabled")
	// ErrPreviousIsCurrent means a previous master key equals the current one.
	ErrPreviousIsCurrent = errors.New("is the same as the current master key")
	// ErrEmptyPreviousKey means a previous master key entry is empty.
	ErrEmptyPreviousKey = errors.New("previous master key is empty")
	// ErrKeyUnavailable means a blob is stored with server-side encryption
	// but this server has no master key to decrypt it with.
	ErrKeyUnavailable = errors.New("blob is server-side encrypted but no master key is configured")
)

// NewEncryptor creates a new Encryptor with the given master key.
// The key should be 32 bytes (256 bits) hex-encoded. previousKeysHex are
// retired master keys, used only to unwrap DEKs wrapped before a rotation.
// An empty entry is refused: it is almost always an unset environment
// variable, and skipping it would leave old DEKs unreadable without a word.
func NewEncryptor(masterKeyHex string, previousKeysHex ...string) (*Encryptor, error) {
	if masterKeyHex == "" {
		return nil, ErrEncryptionDisabled
	}

	kek, kekGCM, err := parseKEK(masterKeyHex)
	if err != nil {
		return nil, err
	}

	e := &Encryptor{
		kek:    kek,
		kekGCM: kekGCM,
	}
	for i, h := range previousKeysHex {
		if h == "" {
			return nil, fmt.Errorf("previous master key %d: %w", i, ErrEmptyPreviousKey)
		}
		prev, gcm, err := parseKEK(h)
		if err != nil {
			return nil, fmt.Errorf("previous master key %d: %w", i, err)
		}
		// The current key listed as previous would make a rewrap report
		// nothing to do while the rotation is not actually done.
		if subtle.ConstantTimeCompare(prev, kek) == 1 {
			return nil, fmt.Errorf("previous master key %d: %w", i, ErrPreviousIsCurrent)
		}
		e.previous = append(e.previous, gcm)
	}
	return e, nil
}

func parseKEK(keyHex string) ([]byte, cipher.AEAD, error) {
	kek, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, nil, ErrInvalidHexKey
	}

	if len(kek) != 32 {
		return nil, nil, ErrInvalidKeyLength
	}

	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create AES cipher: %w", err)
	}

	kekGCM, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create GCM cipher: %w", err)
	}
	return kek, kekGCM, nil
}

// GenerateMasterKey generates a new random 32-byte master key and returns it hex-encoded.
func GenerateMasterKey() (string, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return "", fmt.Errorf("failed to generate random key: %w", err)
	}
	return hex.EncodeToString(key), nil
}

// Encrypt encrypts plaintext data using server-side encryption.
// Returns the encrypted blob with all necessary metadata for decryption.
func (e *Encryptor) Encrypt(plaintext []byte) (*EncryptedBlob, error) {
	// Generate a unique DEK for this blob
	dek := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return nil, fmt.Errorf("failed to generate DEK: %w", err)
	}

	// Create cipher for data encryption
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, fmt.Errorf("failed to create data cipher: %w", err)
	}

	dataGCM, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("failed to create data GCM: %w", err)
	}

	// Generate nonce for data encryption
	dataNonce := make([]byte, dataGCM.NonceSize())
	if _, err := io.ReadFull(rand.Reader, dataNonce); err != nil {
		return nil, fmt.Errorf("failed to generate data nonce: %w", err)
	}

	// Encrypt the data
	ciphertext := dataGCM.Seal(nil, dataNonce, plaintext, nil)

	encryptedDEK, err := e.wrapDEK(dek)
	if err != nil {
		return nil, err
	}

	return &EncryptedBlob{
		Ciphertext:     ciphertext,
		EncryptedDEK:   encryptedDEK,
		Nonce:          base64.StdEncoding.EncodeToString(dataNonce),
		OriginalSize:   int64(len(plaintext)),
		EncryptionMode: ModeServer,
	}, nil
}

// Decrypt decrypts an encrypted blob using its metadata.
func (e *Encryptor) Decrypt(encrypted *EncryptedBlob) ([]byte, error) {
	if encrypted.EncryptionMode == ModeNone {
		// Not encrypted, return as-is
		return encrypted.Ciphertext, nil
	}

	if encrypted.EncryptionMode == ModeE2E {
		// E2E encrypted, server cannot decrypt - return ciphertext
		return encrypted.Ciphertext, nil
	}

	dek, _, err := e.UnwrapDEK(encrypted.EncryptedDEK)
	if err != nil {
		return nil, err
	}

	// Create cipher for data decryption
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, fmt.Errorf("failed to create data cipher: %w", err)
	}

	dataGCM, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("failed to create data GCM: %w", err)
	}

	// Decode the data nonce
	dataNonce, err := base64.StdEncoding.DecodeString(encrypted.Nonce)
	if err != nil {
		return nil, fmt.Errorf("failed to decode nonce: %w", err)
	}

	// Validate nonce size
	if len(dataNonce) != dataGCM.NonceSize() {
		return nil, ErrDecryptionFailed
	}

	// Decrypt the data
	plaintext, err := dataGCM.Open(nil, dataNonce, encrypted.Ciphertext, nil)
	if err != nil {
		return nil, ErrDecryptionFailed
	}

	return plaintext, nil
}

// wrapDEK encrypts dek under the current master key. The result is base64 of
// nonce (12 bytes) + encrypted key + auth tag.
func (e *Encryptor) wrapDEK(dek []byte) (string, error) {
	kekNonce := make([]byte, e.kekGCM.NonceSize())
	if _, err := io.ReadFull(rand.Reader, kekNonce); err != nil {
		return "", fmt.Errorf("failed to generate KEK nonce: %w", err)
	}
	return base64.StdEncoding.EncodeToString(e.kekGCM.Seal(kekNonce, kekNonce, dek, nil)), nil
}

// UnwrapDEK decrypts a wrapped DEK, trying the current master key first and
// then each previous key. keyIndex is 0 for the current key and i+1 for the
// i-th previous key. It fails with ErrDecryptionFailed if no key opens it.
func (e *Encryptor) UnwrapDEK(encryptedDEKb64 string) (dek []byte, keyIndex int, err error) {
	encryptedDEK, err := base64.StdEncoding.DecodeString(encryptedDEKb64)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to decode encrypted DEK: %w", err)
	}
	for i, gcm := range append([]cipher.AEAD{e.kekGCM}, e.previous...) {
		if len(encryptedDEK) < gcm.NonceSize() {
			return nil, 0, ErrDecryptionFailed
		}
		dek, err := gcm.Open(nil, encryptedDEK[:gcm.NonceSize()], encryptedDEK[gcm.NonceSize():], nil)
		if err == nil {
			return dek, i, nil
		}
	}
	return nil, 0, ErrDecryptionFailed
}

// RewrapDEK moves a wrapped DEK onto the current master key. A DEK already
// under the current key comes back unchanged with rewrapped false. The new
// wrap is unwrapped again and compared before it is returned, so a caller
// never stores a wrap the current key cannot open.
func (e *Encryptor) RewrapDEK(encryptedDEKb64 string) (newDEKb64 string, rewrapped bool, err error) {
	dek, keyIndex, err := e.UnwrapDEK(encryptedDEKb64)
	if err != nil {
		return "", false, err
	}
	if keyIndex == 0 {
		return encryptedDEKb64, false, nil
	}
	newDEKb64, err = e.wrapDEK(dek)
	if err != nil {
		return "", false, err
	}
	check, checkIndex, err := e.UnwrapDEK(newDEKb64)
	if err != nil || checkIndex != 0 || subtle.ConstantTimeCompare(check, dek) != 1 {
		return "", false, fmt.Errorf("rewrapped DEK failed its check under the current key")
	}
	return newDEKb64, true, nil
}

// HasPreviousKeys reports whether retired master keys are configured.
func (e *Encryptor) HasPreviousKeys() bool {
	return e != nil && len(e.previous) > 0
}

// IsEnabled returns true if the encryptor is configured and enabled.
func (e *Encryptor) IsEnabled() bool {
	return e != nil && len(e.kek) == 32
}
