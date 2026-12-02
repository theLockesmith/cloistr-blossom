package service

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/hashing"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/mimetypes"
)

type batchService struct {
	config      core.BatchConfig
	blobStorage core.BlobStorage
	storage     storage.StorageBackend
	quota       core.QuotaService
	limits      core.UploadLimitsService // nil means no tier limits
	expiration  core.ExpirationService
	cdnBaseURL  string
	jobs        sync.Map // jobID -> *core.BatchJob
	log         *zap.Logger
}

// NewBatchService creates a new batch service.
func NewBatchService(
	blobStorage core.BlobStorage,
	storageBackend storage.StorageBackend,
	quota core.QuotaService,
	limits core.UploadLimitsService,
	expiration core.ExpirationService,
	config core.BatchConfig,
	cdnBaseURL string,
	log *zap.Logger,
) (core.BatchService, error) {
	return &batchService{
		config:      config,
		blobStorage: blobStorage,
		storage:     storageBackend,
		quota:       quota,
		limits:      limits,
		expiration:  expiration,
		cdnBaseURL:  cdnBaseURL,
		log:         log,
	}, nil
}

// Upload handles batch upload of multiple files.
func (s *batchService) Upload(ctx context.Context, req *core.BatchUploadRequest) (*core.BatchUploadResponse, error) {
	if len(req.Files) == 0 {
		return nil, fmt.Errorf("no files provided")
	}

	if len(req.Files) > s.config.MaxUploadFiles {
		return nil, fmt.Errorf("too many files: max %d allowed", s.config.MaxUploadFiles)
	}

	// Calculate total size
	var totalSize int64
	for _, f := range req.Files {
		totalSize += f.Size
	}

	if totalSize > s.config.MaxUploadSizeBytes {
		return nil, fmt.Errorf("total size %d exceeds max %d bytes", totalSize, s.config.MaxUploadSizeBytes)
	}

	// Check quota if quota service is available
	if s.quota != nil && s.quota.IsEnabled() {
		if err := s.quota.CheckQuota(ctx, req.Pubkey, totalSize); err != nil {
			return nil, fmt.Errorf("quota check failed: %w", err)
		}
	}

	response := &core.BatchUploadResponse{
		JobID:      uuid.New().String(),
		TotalFiles: len(req.Files),
		Results:    make([]core.BatchItemResult, len(req.Files)),
	}

	// Process files (could be parallelized for large batches)
	encMode := core.EncryptionMode(req.EncryptionMode)
	if encMode == "" {
		encMode = core.EncryptionModeNone
	}

	now := time.Now().Unix()
	var chargeSize int64

	for i, file := range req.Files {
		result := core.BatchItemResult{
			Index:    i,
			Filename: file.Filename,
		}

		// Read file data
		data, err := io.ReadAll(file.Reader)
		if err != nil {
			result.Success = false
			result.Error = fmt.Sprintf("failed to read file: %v", err)
			response.FailureCount++
			response.Results[i] = result
			continue
		}

		if s.config.MaxFileSizeBytes > 0 && int64(len(data)) > s.config.MaxFileSizeBytes {
			result.Success = false
			result.Error = core.ErrFileSizeLimit.Error()
			response.FailureCount++
			response.Results[i] = result
			continue
		}

		storedType := mimetypes.Resolve(data, file.MimeType)
		if s.limits != nil {
			if err := s.limits.CheckUpload(ctx, req.Pubkey, storedType, len(data)); err != nil {
				result.Success = false
				result.Error = err.Error()
				response.FailureCount++
				response.Results[i] = result
				continue
			}
		}

		// Calculate hash
		hash, err := hashing.Hash(data)
		if err != nil {
			result.Success = false
			result.Error = fmt.Sprintf("failed to hash file: %v", err)
			response.FailureCount++
			response.Results[i] = result
			continue
		}
		result.Hash = hash

		if req.AllowedHashes != nil && !slices.Contains(req.AllowedHashes, hash) {
			result.Success = false
			result.Error = "auth token does not authorize uploading this file"
			response.FailureCount++
			response.Results[i] = result
			continue
		}

		// Save blob with deduplication
		blob, newReference, err := s.blobStorage.SaveWithDedup(
			ctx,
			req.Pubkey,
			hash,
			fmt.Sprintf("%s/%s", s.cdnBaseURL, hash),
			int64(len(data)),
			storedType,
			data,
			now,
			encMode,
		)
		if err != nil {
			result.Success = false
			result.Error = fmt.Sprintf("failed to save: %v", err)
			response.FailureCount++
			response.Results[i] = result
			continue
		}

		if s.limits != nil {
			s.limits.RecordUpload(ctx, req.Pubkey)
		}

		result.Success = true
		result.Size = blob.Size
		result.MimeType = blob.Type
		result.URL = blob.Url
		response.SuccessCount++
		// Charge once per blob the key owns (not again for a re-upload).
		if newReference {
			chargeSize += blob.Size
		}

		// Apply expiration if requested
		if req.ExpiresIn > 0 && s.expiration != nil {
			ttl := time.Duration(req.ExpiresIn) * time.Second
			if err := s.expiration.SetExpirationTTL(ctx, hash, ttl); err != nil {
				s.log.Warn("failed to set expiration", zap.String("hash", hash), zap.Error(err))
			}
		}

		response.Results[i] = result
	}

	// Update quota if successful
	if s.quota != nil && s.quota.IsEnabled() && chargeSize > 0 {
		if err := s.quota.IncrementUsage(ctx, req.Pubkey, chargeSize); err != nil {
			s.log.Warn("failed to update quota", zap.Error(err))
		}
	}

	return response, nil
}

// Download streams an archive of the requested blobs. Repeated hashes are
// fetched once. The request is checked up front from blob metadata alone:
// more than MaxDownloadFiles distinct blobs or more than MaxDownloadBytes of
// content is refused before anything is read. The archive is then written
// into a pipe one blob at a time, so memory holds one blob, not the archive.
// The response's Size is 0 because the archive length is not known in advance.
func (s *batchService) Download(ctx context.Context, req *core.BatchDownloadRequest) (io.ReadCloser, *core.BatchDownloadResponse, error) {
	hashes := uniqueHashes(req.Hashes)
	if len(hashes) == 0 {
		return nil, nil, fmt.Errorf("%w: no hashes provided", core.ErrBatchBadRequest)
	}
	if len(hashes) > s.config.MaxDownloadFiles {
		return nil, nil, fmt.Errorf("%w: max %d distinct files allowed", core.ErrBatchTooManyFiles, s.config.MaxDownloadFiles)
	}

	format := req.Format
	if format == "" {
		format = "zip"
	}
	contentType, extension := "", ""
	switch format {
	case "zip":
		contentType, extension = "application/zip", ".zip"
	case "tar":
		contentType, extension = "application/x-tar", ".tar"
	case "tar.gz":
		contentType, extension = "application/gzip", ".tar.gz"
	default:
		return nil, nil, fmt.Errorf("%w: unsupported format: %s", core.ErrBatchBadRequest, format)
	}

	var results []core.BatchItemResult
	var entries []archiveEntry
	var totalSize int64
	for i, hash := range hashes {
		result := core.BatchItemResult{Index: i, Hash: hash}
		blob, err := s.blobStorage.GetDescriptor(ctx, hash)
		if err != nil {
			result.Error = fmt.Sprintf("blob not found: %v", err)
			results = append(results, result)
			continue
		}
		totalSize += blob.Size
		if totalSize > s.config.MaxDownloadBytes {
			return nil, nil, fmt.Errorf("%w: max %d bytes", core.ErrBatchTooLarge, s.config.MaxDownloadBytes)
		}
		filename := hash
		if blob.Type != "" {
			filename = s.addExtension(hash, blob.Type)
		}
		entries = append(entries, archiveEntry{hash: hash, filename: filename})
		result.Success = true
		result.Size = blob.Size
		result.MimeType = blob.Type
		result.Filename = filename
		results = append(results, result)
	}

	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(s.writeArchive(ctx, pw, format, entries))
	}()

	return pr, &core.BatchDownloadResponse{
		Filename:    fmt.Sprintf("batch-download-%d%s", time.Now().Unix(), extension),
		ContentType: contentType,
		FileCount:   len(entries),
		Results:     results,
	}, nil
}

type archiveEntry struct{ hash, filename string }

// uniqueHashes drops repeats, keeping first-seen order.
func uniqueHashes(hashes []string) []string {
	seen := make(map[string]bool, len(hashes))
	var out []string
	for _, h := range hashes {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

// writeArchive writes each entry's content to w as it is loaded. A blob that
// cannot be loaded ends the archive with an error: the headers are already
// sent, so a truncated archive is the only way left to say it failed.
func (s *batchService) writeArchive(ctx context.Context, w io.Writer, format string, entries []archiveEntry) error {
	content := func(hash string) ([]byte, error) {
		// GetFromHash returns plaintext for a server-encrypted blob; the
		// storage object would be ciphertext.
		blob, err := s.blobStorage.GetFromHash(ctx, hash)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", hash, err)
		}
		if len(blob.Blob) == 0 && blob.Size > 0 {
			return nil, fmt.Errorf("read %s: content unavailable", hash)
		}
		return blob.Blob, nil
	}

	if format == "zip" {
		zw := zip.NewWriter(w)
		for _, e := range entries {
			data, err := content(e.hash)
			if err != nil {
				return err
			}
			fw, err := zw.Create(e.filename)
			if err != nil {
				return err
			}
			if _, err := fw.Write(data); err != nil {
				return err
			}
		}
		return zw.Close()
	}

	var gw *gzip.Writer
	if format == "tar.gz" {
		gw = gzip.NewWriter(w)
		w = gw
	}
	tw := tar.NewWriter(w)
	for _, e := range entries {
		data, err := content(e.hash)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.filename, Mode: 0644, Size: int64(len(data))}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if gw != nil {
		return gw.Close()
	}
	return nil
}

// Delete removes multiple blobs.
func (s *batchService) Delete(ctx context.Context, pubkey string, req *core.BatchDeleteRequest) (*core.BatchDeleteResponse, error) {
	if len(req.Hashes) == 0 {
		return nil, fmt.Errorf("no hashes provided")
	}

	if len(req.Hashes) > s.config.MaxDeleteFiles {
		return nil, fmt.Errorf("too many files: max %d allowed", s.config.MaxDeleteFiles)
	}

	response := &core.BatchDeleteResponse{
		TotalRequested: len(req.Hashes),
		Results:        make([]core.BatchItemResult, len(req.Hashes)),
	}

	var totalFreedSize int64

	for i, hash := range req.Hashes {
		result := core.BatchItemResult{
			Index: i,
			Hash:  hash,
		}

		// Check if user has reference to this blob
		hasRef, err := s.blobStorage.HasReference(ctx, pubkey, hash)
		if err != nil {
			result.Success = false
			result.Error = fmt.Sprintf("failed to check reference: %v", err)
			response.FailureCount++
			response.Results[i] = result
			continue
		}

		if !hasRef {
			result.Success = false
			result.Error = "not found or not authorized"
			response.FailureCount++
			response.Results[i] = result
			continue
		}

		// Get size before deletion for quota update
		blob, err := s.blobStorage.GetFromHash(ctx, hash)
		var blobSize int64
		if err == nil {
			blobSize = blob.Size
		}

		// Delete reference (and blob if last reference)
		// Credited only when this call removed the reference (nil error), so
		// a concurrent delete of the same reference is credited once.
		_, err = s.blobStorage.DeleteReference(ctx, pubkey, hash)
		if errors.Is(err, core.ErrReferenceNotFound) {
			result.Success = false
			result.Error = "not found or not authorized"
			response.FailureCount++
			response.Results[i] = result
			continue
		}
		if err != nil {
			result.Success = false
			result.Error = fmt.Sprintf("failed to delete: %v", err)
			response.FailureCount++
			response.Results[i] = result
			continue
		}

		result.Success = true
		result.Size = blobSize
		response.SuccessCount++
		totalFreedSize += blobSize
		response.Results[i] = result
	}

	// Update quota
	if s.quota != nil && s.quota.IsEnabled() && totalFreedSize > 0 {
		if err := s.quota.DecrementUsage(ctx, pubkey, totalFreedSize); err != nil {
			s.log.Warn("failed to update quota after deletion", zap.Error(err))
		}
	}

	return response, nil
}

// Status checks the status of multiple blobs.
func (s *batchService) Status(ctx context.Context, req *core.BatchStatusRequest) (*core.BatchStatusResponse, error) {
	if len(req.Hashes) == 0 {
		return nil, fmt.Errorf("no hashes provided")
	}
	if len(uniqueHashes(req.Hashes)) > s.config.MaxDownloadFiles {
		return nil, fmt.Errorf("%w: max %d distinct hashes allowed", core.ErrBatchTooManyFiles, s.config.MaxDownloadFiles)
	}

	response := &core.BatchStatusResponse{
		Items: make([]core.BatchStatusItem, len(req.Hashes)),
	}

	for i, hash := range req.Hashes {
		item := core.BatchStatusItem{
			Hash: hash,
		}

		// Metadata only: GetFromHash would load (and decrypt) the whole blob.
		blob, err := s.blobStorage.GetDescriptor(ctx, hash)
		if err == nil {
			item.Exists = true
			item.Size = blob.Size
			item.MimeType = blob.Type
			item.Created = blob.Uploaded
			item.URL = blob.Url
		}

		response.Items[i] = item
	}

	return response, nil
}

// GetJob retrieves the status of an async batch job.
func (s *batchService) GetJob(ctx context.Context, jobID string) (*core.BatchJob, error) {
	if job, ok := s.jobs.Load(jobID); ok {
		return job.(*core.BatchJob), nil
	}
	return nil, fmt.Errorf("job not found: %s", jobID)
}

// CancelJob cancels a pending or in-progress batch job.
func (s *batchService) CancelJob(ctx context.Context, jobID string) error {
	if job, ok := s.jobs.Load(jobID); ok {
		j := job.(*core.BatchJob)
		if j.Status == core.BatchStatusPending || j.Status == core.BatchStatusProcessing {
			j.Status = core.BatchStatusFailed
			j.Error = "cancelled"
			j.CompletedAt = time.Now().Unix()
			return nil
		}
		return fmt.Errorf("job cannot be cancelled in status: %s", j.Status)
	}
	return fmt.Errorf("job not found: %s", jobID)
}

// CleanupExpiredJobs removes old job records.
func (s *batchService) CleanupExpiredJobs(ctx context.Context) (int, error) {
	cutoff := time.Now().Add(-s.config.JobTTL).Unix()
	var count int

	s.jobs.Range(func(key, value interface{}) bool {
		job := value.(*core.BatchJob)
		if job.CompletedAt > 0 && job.CompletedAt < cutoff {
			s.jobs.Delete(key)
			count++
		}
		return true
	})

	return count, nil
}

// addExtension adds a file extension based on MIME type.
func (s *batchService) addExtension(filename, mimeType string) string {
	extensions := map[string]string{
		"image/jpeg":       ".jpg",
		"image/png":        ".png",
		"image/gif":        ".gif",
		"image/webp":       ".webp",
		"image/svg+xml":    ".svg",
		"video/mp4":        ".mp4",
		"video/webm":       ".webm",
		"video/quicktime":  ".mov",
		"audio/mpeg":       ".mp3",
		"audio/wav":        ".wav",
		"audio/ogg":        ".ogg",
		"application/pdf":  ".pdf",
		"text/plain":       ".txt",
		"text/html":        ".html",
		"text/css":         ".css",
		"application/json": ".json",
		"application/xml":  ".xml",
	}

	if ext, ok := extensions[mimeType]; ok {
		return filename + ext
	}
	return filename
}

// Ensure interface compliance
var _ core.BatchService = (*batchService)(nil)
