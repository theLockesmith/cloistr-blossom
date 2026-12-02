package service

import (
	"context"
	"fmt"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// refuseServerEncrypted errors for a blob stored with server-side encryption,
// for operations that read the storage object directly: that object is
// ciphertext and must never be published as the blob's content. It fails
// closed when the blob's metadata cannot be read.
func refuseServerEncrypted(ctx context.Context, blobs core.BlobStorage, hash string) error {
	if blobs == nil {
		return fmt.Errorf("blob %s: metadata unavailable", hash)
	}
	desc, err := blobs.GetDescriptor(ctx, hash)
	if err != nil {
		return fmt.Errorf("%w: %v", core.ErrBlobNotFound, err)
	}
	if desc.EncryptionMode == core.EncryptionModeServer {
		return fmt.Errorf("blob %s: %w", hash, core.ErrBlobServerEncrypted)
	}
	return nil
}
