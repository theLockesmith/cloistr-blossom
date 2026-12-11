package service

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/cache"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/cashu"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/lightning"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/ratelimit"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/redact"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
	"git.aegis-hq.xyz/coldforge/cloistr-common/platform"
	"go.uber.org/zap"
)

type services struct {
	blobs         core.BlobStorage
	acrs          core.ACRStorage
	mimes         core.MimeTypeService
	settings      core.SettingService
	stats         core.StatService
	quota         core.QuotaService
	moderation    core.ModerationService
	media         core.MediaService
	video         core.VideoService
	cdn           core.CDNService
	ipfs          core.IPFSService
	torrent       core.TorrentService
	chunkedUpload core.ChunkedUploadService
	notifications core.NotificationService
	expiration    core.ExpirationService
	gc            core.GCService
	replication   core.ReplicationService
	batch         core.BatchService
	aiModeration  core.AIModerationService
	federation    core.FederationService
	analytics     core.AnalyticsService
	payment       core.PaymentService
	uploadLimits  core.UploadLimitsService
	mediaMirror   core.MediaMirrorService
	tusUploads    core.TusUploadStore
	adminSessions core.AdminSessionStore
	cache         cache.Cache
	conf          *config.Config
}

func New(
	ctx context.Context,
	database *sql.DB,
	queries *db.Queries,
	conf *config.Config,
	appCache cache.Cache,
	log *zap.Logger,
) core.Services {
	// Initialize storage backend
	storageBackend, err := initStorageBackend(ctx, conf, log)
	if err != nil {
		log.Fatal("failed to initialize storage backend", zap.Error(err))
	}

	// Initialize encryption if configured
	var encryptor *encryption.Encryptor
	if conf.Encryption.Enabled && conf.Encryption.MasterKey != "" {
		encryptor, err = encryption.NewEncryptor(conf.Encryption.MasterKey, conf.Encryption.PreviousMasterKeys...)
		if err != nil {
			log.Fatal("failed to initialize encryption", zap.Error(err))
		}
		log.Info("server-side encryption enabled",
			zap.Bool("previous_keys", encryptor.HasPreviousKeys()))
	} else {
		log.Info("server-side encryption disabled")
	}
	if err := CheckEncryptionKeys(ctx, database, conf.Encryption.Enabled, conf.Encryption.MasterKey, encryptor, log); err != nil {
		log.Fatal("refusing to start: encryption keys do not fit the stored blobs", zap.Error(err))
	}

	blobService, err := NewBlobService(
		database,
		queries,
		storageBackend,
		encryptor,
		conf.CdnUrl,
		log,
	)
	if err != nil {
		log.Fatal(err.Error())
	}

	// Initialize ACR and Quota services based on platform mode.
	// platformClient is saved here so it can be reused by uploadLimitsService.
	var acrService core.ACRStorage
	var quotaService core.QuotaService
	var platformClient *platform.Client // nil in standalone mode

	if conf.IsPlatformMode() {
		// Platform mode: use unified platform database
		log.Info("initializing services in platform mode",
			zap.String("database_url", redact.URL(conf.Platform.DatabaseURL)),
			zap.String("service_id", conf.Platform.ServiceID))

		platformClient, err = platform.NewClient(platform.Config{
			Mode:        platform.ModePlatform,
			DatabaseURL: conf.Platform.DatabaseURL,
			ServiceID:   conf.Platform.ServiceID,
		})
		if err != nil {
			log.Fatal("failed to initialize platform client", zap.Error(redact.Err(err)))
		}

		acrService, err = NewPlatformACRService(platformClient, log)
		if err != nil {
			log.Fatal("failed to initialize platform ACR service", zap.Error(err))
		}

		quotaService, err = NewPlatformQuotaService(
			platformClient,
			conf.Quota.DefaultBytes,
			conf.Quota.MaxBytes,
			conf.Quota.Enabled,
			log,
		)
		if err != nil {
			log.Fatal("failed to initialize platform quota service", zap.Error(err))
		}
	} else {
		// Standalone mode: use local config and database
		log.Info("initializing services in standalone mode")

		acrService, err = NewACRService(conf, log)
		if err != nil {
			log.Fatal(err.Error())
		}

		quotaService, err = NewQuotaService(queries, &conf.Quota, log)
		if err != nil {
			log.Fatal(err.Error())
		}
	}

	settingsService, err := NewSettingService(
		conf.MaxUploadSizeBytes,
	)
	if err != nil {
		log.Fatal(err.Error())
	}

	mimeTypeService, err := NewMimeTypeService(
		ctx,
		queries,
		conf,
		log,
	)
	if err != nil {
		log.Fatal(err.Error())
	}

	statService, err := NewStatService(queries)
	if err != nil {
		log.Fatal(err.Error())
	}

	moderationService, err := NewModerationService(queries, blobService, quotaService, log)
	if err != nil {
		log.Fatal(err.Error())
	}

	// Default to in-memory cache if none provided
	if appCache == nil {
		appCache = cache.NewMemoryCache(100 * 1024 * 1024) // 100MB
	}

	// Upload limits service: tier-aware enforcement of mime, size, and daily caps.
	// Uses the platform client for tier resolution in platform mode (nil → standalone → TierNamed).
	// The rate limiter is backed by the same cache as the rest of the service.
	uploadLimitsRateLimiter := ratelimit.NewRateLimiter(appCache, ratelimit.WithLogger(log), ratelimit.WithName("upload_daily"))
	uploadLimitsService, err := NewUploadLimitsService(
		&conf.UploadLimits,
		platformClient,
		uploadLimitsRateLimiter,
		log,
	)
	if err != nil {
		log.Fatal("failed to initialize upload limits service", zap.Error(err))
	}
	if conf.UploadLimits.Enabled {
		log.Info("upload limits enforcement enabled",
			zap.Int64("anonymous_max_bytes", conf.UploadLimits.Anonymous.MaxFileBytes),
			zap.Int("anonymous_uploads_per_day", conf.UploadLimits.Anonymous.UploadsPerDay),
			zap.Int64("named_max_bytes", conf.UploadLimits.Named.MaxFileBytes),
			zap.Int("named_uploads_per_day", conf.UploadLimits.Named.UploadsPerDay),
		)
	}

	mediaService, err := NewMediaService(blobService, storageBackend, appCache, DefaultMediaConfig(), log)
	if err != nil {
		log.Fatal(err.Error())
	}

	videoService, err := NewVideoService(blobService, storageBackend, appCache, VideoConfig{
		WorkDir:    conf.Transcoding.WorkDir,
		FFmpegPath: conf.Transcoding.FFmpegPath,
		CDNBaseUrl: conf.CdnUrl,
		HWAccel: core.HWAccelConfig{
			Type:      core.HWAccelType(conf.Transcoding.HWAccel.Type),
			Device:    conf.Transcoding.HWAccel.Device,
			Preset:    conf.Transcoding.HWAccel.Preset,
			LookAhead: conf.Transcoding.HWAccel.LookAhead,
		},
	}, log)
	if err != nil {
		log.Fatal(err.Error())
	}

	cdnService, err := NewCDNService(storageBackend, CDNServiceConfig{
		CDNConfig:  &conf.CDN,
		CDNBaseURL: conf.CdnUrl,
	}, log)
	if err != nil {
		log.Fatal(err.Error())
	}

	ipfsService, err := NewIPFSService(blobService, storageBackend, appCache, &conf.IPFS, log)
	if err != nil {
		log.Fatal(err.Error())
	}

	torrentService := NewTorrentService(blobService, storageBackend, appCache, log)

	var chunkedUploadService core.ChunkedUploadService
	if conf.ChunkedUpload.Enabled {
		chunkedUploadService, err = NewChunkedUploadService(
			database,
			queries,
			storageBackend,
			blobService,
			quotaService,
			uploadLimitsService,
			&conf.ChunkedUpload,
			conf.CdnUrl,
			log,
		)
		if err != nil {
			log.Fatal("failed to initialize chunked upload service", zap.Error(err))
		}
		log.Info("chunked upload service enabled",
			zap.Int64("default_chunk_size", conf.ChunkedUpload.DefaultChunkSize),
			zap.String("temp_dir", conf.ChunkedUpload.TempDir))
	}

	// Initialize notification service for real-time updates
	notificationService := NewNotificationService(log)
	log.Info("notification service initialized")

	// Initialize expiration service
	expirationService := NewExpirationService(database, queries, storageBackend, quotaService, expirationConfigFromYAML(conf), log)
	log.Info("expiration service initialized",
		zap.Bool("cleanup_enabled", conf.Expiration.Enabled))

	// Initialize garbage-collection / reconciliation service
	gcService := NewGCService(database, queries, storageBackend, gcConfigFromYAML(conf), log)
	log.Info("gc reconciliation service initialized",
		zap.Bool("worker_enabled", conf.GC.Enabled))

	// Initialize replication service (nil if not configured)
	var replicationService core.ReplicationService

	// Initialize batch service
	batchConfig := core.DefaultBatchConfig()
	batchConfig.MaxFileSizeBytes = int64(conf.MaxUploadSizeBytes)
	batchService, err := NewBatchService(
		blobService,
		storageBackend,
		quotaService,
		uploadLimitsService,
		expirationService,
		batchConfig,
		conf.CdnUrl,
		log,
	)
	if err != nil {
		log.Fatal("failed to initialize batch service", zap.Error(err))
	}
	log.Info("batch service initialized")

	// Initialize AI moderation service
	aiModerationService, err := NewAIModerationService(
		core.DefaultAIModerationConfig(),
		appCache,
		moderationService,
		log,
	)
	if err != nil {
		log.Fatal("failed to initialize AI moderation service", zap.Error(err))
	}
	log.Info("AI moderation service initialized")

	// Initialize federation service
	federationService, err := NewFederationService(
		conf.Federation,
		conf.CdnUrl,
		queries,
		storageBackend,
		conf.MaxUploadSizeBytes,
		log,
	)
	if err != nil {
		log.Fatal("failed to initialize federation service", zap.Error(err))
	}
	if conf.Federation.Enabled {
		log.Info("federation service initialized",
			zap.String("mode", conf.Federation.Mode),
			zap.Int("relay_count", len(conf.Federation.RelayURLs)))
	}

	// Initialize analytics service
	analyticsService, err := NewAnalyticsService(queries, log)
	if err != nil {
		log.Fatal("failed to initialize analytics service", zap.Error(err))
	}
	log.Info("analytics service initialized")

	// Initialize payment service (BUD-07)
	var paymentService core.PaymentService
	if conf.Payment.Enabled {
		// Initialize Lightning client if configured
		var lightningClient core.LightningClient
		if conf.Payment.Lightning.Enabled {
			lightningClient, err = lightning.NewClient(&conf.Payment.Lightning, log)
			if err != nil {
				log.Warn("failed to initialize Lightning client, Lightning payments disabled", zap.Error(err))
			} else if lightningClient.IsConnected() {
				log.Info("Lightning client initialized")
			}
		}

		// Initialize Cashu client if configured
		var cashuClient core.CashuClient
		if conf.Payment.Cashu.Enabled {
			cashuClient, err = cashu.NewClient(&conf.Payment.Cashu, log)
			if err != nil {
				log.Warn("failed to initialize Cashu client, Cashu payments disabled", zap.Error(err))
			} else if cashuClient.IsConnected() {
				log.Info("Cashu client initialized")
			}
		}

		paymentService, err = NewPaymentService(&conf.Payment, queries, lightningClient, cashuClient, log)
		if err != nil {
			log.Fatal("failed to initialize payment service", zap.Error(err))
		}
		log.Info("payment service initialized",
			zap.Float64("satoshis_per_byte", conf.Payment.SatoshisPerByte),
			zap.Int64("free_bytes_limit", conf.Payment.FreeBytesLimit),
			zap.Bool("lightning_enabled", conf.Payment.Lightning.Enabled),
			zap.Bool("cashu_enabled", conf.Payment.Cashu.Enabled))
	}

	// Media mirror. A construction failure here is fatal on purpose: the only
	// ways it fails are a missing/short signing key and a malformed deny CIDR,
	// and both would leave the mirror running as an open proxy or with a hole
	// where an operator thought they had a fence. Better to refuse to boot
	// than to serve in that state.
	mediaMirrorService, err := NewMediaMirrorService(
		queries,
		blobService,
		mediaMirrorConfigFromYAML(conf),
		log,
	)
	if err != nil {
		log.Fatal("failed to initialize media mirror service", zap.Error(err))
	}
	if conf.MediaMirror.Enabled {
		log.Info("media mirror enabled",
			zap.Int64("max_object_bytes", conf.MediaMirror.MaxObjectBytes),
			zap.Int64("cache_max_bytes", conf.MediaMirror.CacheMaxBytes))
	}

	return &services{
		blobs:         blobService,
		acrs:          acrService,
		mimes:         mimeTypeService,
		settings:      settingsService,
		stats:         statService,
		quota:         quotaService,
		moderation:    moderationService,
		media:         mediaService,
		video:         videoService,
		cdn:           cdnService,
		ipfs:          ipfsService,
		torrent:       torrentService,
		chunkedUpload: chunkedUploadService,
		notifications: notificationService,
		expiration:    expirationService,
		gc:            gcService,
		replication:   replicationService,
		batch:         batchService,
		aiModeration:  aiModerationService,
		federation:    federationService,
		analytics:     analyticsService,
		payment:       paymentService,
		uploadLimits:  uploadLimitsService,
		mediaMirror:   mediaMirrorService,
		tusUploads:    NewTusStore(database, queries, storageBackend, log),
		adminSessions: NewAdminSessionStore(queries, log),
		cache:         appCache,
		conf:          conf,
	}
}

func (s *services) Blob() core.BlobStorage {
	return s.blobs
}

func (s *services) ACR() core.ACRStorage {
	return s.acrs
}

func (s *services) Mime() core.MimeTypeService {
	return s.mimes
}

func (s *services) Settings() core.SettingService {
	return s.settings
}

func (s *services) Stats() core.StatService {
	return s.stats
}

func (s *services) Quota() core.QuotaService {
	return s.quota
}

func (s *services) Moderation() core.ModerationService {
	return s.moderation
}

func (s *services) Media() core.MediaService {
	return s.media
}

func (s *services) Video() core.VideoService {
	return s.video
}

func (s *services) CDN() core.CDNService {
	return s.cdn
}

func (s *services) IPFS() core.IPFSService {
	return s.ipfs
}

func (s *services) Torrent() core.TorrentService {
	return s.torrent
}

func (s *services) ChunkedUpload() core.ChunkedUploadService {
	return s.chunkedUpload
}

func (s *services) Notifications() core.NotificationService {
	return s.notifications
}

func (s *services) Expiration() core.ExpirationService {
	return s.expiration
}

func (s *services) GC() core.GCService {
	return s.gc
}

func (s *services) Replication() core.ReplicationService {
	return s.replication
}

func (s *services) Batch() core.BatchService {
	return s.batch
}

func (s *services) AIModeration() core.AIModerationService {
	return s.aiModeration
}

func (s *services) Federation() core.FederationService {
	return s.federation
}

func (s *services) Analytics() core.AnalyticsService {
	return s.analytics
}

func (s *services) Payment() core.PaymentService {
	return s.payment
}

func (s *services) Cache() cache.Cache {
	return s.cache
}

func (s *services) UploadLimits() core.UploadLimitsService {
	return s.uploadLimits
}

func (s *services) TusUploads() core.TusUploadStore {
	return s.tusUploads
}

func (s *services) AdminSessions() core.AdminSessionStore {
	return s.adminSessions
}

func (s *services) MediaMirror() core.MediaMirrorService {
	return s.mediaMirror
}

func (s *services) Init(ctx context.Context) error {
	// Start the blob expiration cleanup worker. It is a no-op when
	// expiration.enabled is false (see StartCleanupWorker).
	s.expiration.StartCleanupWorker(ctx)
	// Start the GC reconcile worker. No-op when gc.enabled is false.
	s.gc.StartWorker(ctx)
	// Start the media mirror eviction worker. No-op when the mirror is
	// disabled. Unlike GC this never deletes user content -- it only releases
	// the mirror's own claim on cached remote media -- so it arms whenever the
	// mirror is on rather than needing its own opt-in.
	s.mediaMirror.StartWorker(ctx)
	return nil
}

// expirationConfigFromYAML maps the YAML expiration config onto the core
// ExpirationConfig, parsing duration strings and falling back to defaults on
// any parse error so a malformed value can never crash startup.
func expirationConfigFromYAML(conf *config.Config) core.ExpirationConfig {
	cfg := core.DefaultExpirationConfig()
	cfg.Enabled = conf.Expiration.Enabled

	if conf.Expiration.BatchSize > 0 {
		cfg.BatchSize = conf.Expiration.BatchSize
	}
	if d, err := time.ParseDuration(conf.Expiration.CleanupInterval); err == nil && d > 0 {
		cfg.CleanupInterval = d
	}
	if d, err := time.ParseDuration(conf.Expiration.GracePeriod); err == nil && d >= 0 {
		cfg.GracePeriod = d
	}

	return cfg
}

// gcConfigFromYAML maps the YAML gc config onto the core GCConfig, parsing the
// interval string and falling back to defaults on any parse error so a
// malformed value can never crash startup.
func gcConfigFromYAML(conf *config.Config) core.GCConfig {
	cfg := core.DefaultGCConfig()
	cfg.Enabled = conf.GC.Enabled

	if conf.GC.BatchSize > 0 {
		cfg.BatchSize = conf.GC.BatchSize
	}
	if d, err := time.ParseDuration(conf.GC.Interval); err == nil && d > 0 {
		cfg.Interval = d
	}

	return cfg
}

// mediaMirrorConfigFromYAML maps the YAML media_mirror section onto the core
// config, parsing duration strings and falling back to defaults on a parse
// error.
//
// Note which fields do NOT fall back silently: the signing key is passed
// through untouched, so an absent or short key surfaces as a startup failure in
// NewMediaMirrorService rather than being quietly replaced with something
// workable. A mirror that starts with a default signing key would be an open
// proxy with a key an attacker could read out of this repository.
func mediaMirrorConfigFromYAML(conf *config.Config) core.MediaMirrorConfig {
	cfg := core.DefaultMediaMirrorConfig()
	m := conf.MediaMirror

	cfg.Enabled = m.Enabled
	cfg.SigningKey = m.SigningKey
	cfg.AllowPrivateAddresses = m.AllowPrivateAddresses

	if len(m.ExtraDeniedCIDRs) > 0 {
		cfg.ExtraDeniedCIDRs = m.ExtraDeniedCIDRs
	}
	if len(m.AllowedMimeTypes) > 0 {
		cfg.AllowedMimeTypes = m.AllowedMimeTypes
	}
	if m.OwnerPubkey != "" {
		cfg.OwnerPubkey = m.OwnerPubkey
	}
	if m.MaxObjectBytes > 0 {
		cfg.MaxObjectBytes = m.MaxObjectBytes
	}
	if m.MaxPixels > 0 {
		cfg.MaxPixels = m.MaxPixels
	}
	if m.MaxDimension > 0 {
		cfg.MaxDimension = m.MaxDimension
	}
	if m.MaxRedirects > 0 {
		cfg.MaxRedirects = m.MaxRedirects
	}
	if m.MaxSignBatch > 0 {
		cfg.MaxSignBatch = m.MaxSignBatch
	}
	if m.CacheMaxBytes > 0 {
		cfg.CacheMaxBytes = m.CacheMaxBytes
	}
	if m.CacheLowWaterPercent > 0 && m.CacheLowWaterPercent <= 100 {
		cfg.CacheLowWaterPercent = m.CacheLowWaterPercent
	}

	// SignatureTTL is the one duration where an explicit "0" is meaningful
	// ("links never expire"), so it is parsed without the > 0 guard the others
	// use -- otherwise the documented default could not be written down.
	if d, err := time.ParseDuration(m.SignatureTTL); err == nil && d >= 0 {
		cfg.SignatureTTL = d
	}
	if d, err := time.ParseDuration(m.FetchTimeout); err == nil && d > 0 {
		cfg.FetchTimeout = d
	}
	if d, err := time.ParseDuration(m.EvictInterval); err == nil && d > 0 {
		cfg.EvictInterval = d
	}
	if d, err := time.ParseDuration(m.NegativeTTL); err == nil && d >= 0 {
		cfg.NegativeTTL = d
	}
	if d, err := time.ParseDuration(m.RefusedTTL); err == nil && d >= 0 {
		cfg.RefusedTTL = d
	}

	return cfg
}

// initStorageBackend creates the appropriate storage backend based on config.
func initStorageBackend(ctx context.Context, conf *config.Config, log *zap.Logger) (storage.StorageBackend, error) {
	switch conf.Storage.Backend {
	case "s3":
		log.Info("initializing S3 storage backend",
			zap.String("endpoint", conf.Storage.S3.Endpoint),
			zap.String("bucket", conf.Storage.S3.Bucket),
			zap.String("region", conf.Storage.S3.Region))

		return storage.NewS3Storage(ctx, storage.S3Config{
			Endpoint:  conf.Storage.S3.Endpoint,
			Bucket:    conf.Storage.S3.Bucket,
			Region:    conf.Storage.S3.Region,
			AccessKey: conf.Storage.S3.AccessKey,
			SecretKey: conf.Storage.S3.SecretKey,
			PathStyle: conf.Storage.S3.PathStyle,
		})

	case "local", "":
		log.Info("initializing local storage backend",
			zap.String("path", conf.Storage.Local.Path))

		return storage.NewLocalStorage(conf.Storage.Local.Path)

	default:
		return nil, fmt.Errorf("unknown storage backend: %s", conf.Storage.Backend)
	}
}
