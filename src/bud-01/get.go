package bud01

import (
	"context"
	"errors"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// ErrBlobUndecryptable means the blob exists but this server cannot decrypt
// it: no master key is configured, or none of its keys opens the blob's DEK.
var ErrBlobUndecryptable = errors.New("blob exists but cannot be decrypted by this server")

// GetBlob returns a blob with its content loaded.
func GetBlob(
	ctx context.Context,
	services core.Services,
	hash string,
) (*core.Blob, error) {
	blob, err := services.Blob().GetFromHash(ctx, hash)
	if err != nil {
		if errors.Is(err, encryption.ErrKeyUnavailable) || errors.Is(err, encryption.ErrDecryptionFailed) {
			return nil, ErrBlobUndecryptable
		}
		return nil, core.ErrBlobNotFound
	}

	return blob, nil
}
