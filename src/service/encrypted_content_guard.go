package service

import (
	"context"
	"fmt"
	"io"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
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

// openRawObject opens a blob's storage object for callers that need the
// stored bytes themselves (torrent pieces, IPFS content, transcoder input).
// It refuses a server-encrypted blob, whose object is ciphertext, so the guard
// sits at the read rather than relying on each entry point to call it first.
func openRawObject(ctx context.Context, blobs core.BlobStorage, store storage.StorageBackend, hash string) (io.ReadCloser, error) {
	if err := refuseServerEncrypted(ctx, blobs, hash); err != nil {
		return nil, err
	}
	return store.Get(ctx, hash)
}
