package config

import (
	"os"

	"gopkg.in/yaml.v3"
)

type AccessControlRule struct {
	Action   string `yaml:"action"`
	Pubkey   string `yaml:"pubkey"`
	Resource string `yaml:"resource"`
}

// PlatformConfig defines Cloistr unified platform integration settings.
type PlatformConfig struct {
	// Mode can be "platform" (use shared PostgreSQL) or "standalone" (use local config)
	// If empty, defaults to "standalone" for backwards compatibility
	Mode string `yaml:"mode"`

	// DatabaseURL is the connection string for the unified platform database
	// Required when Mode is "platform"
	// Example: postgres://cloistr:password@postgres-rw.db.coldforge.xyz:5432/cloistr
	DatabaseURL string `yaml:"database_url"`

	// ServiceID identifies this service in the platform (default: "blossom")
	ServiceID string `yaml:"service_id"`
}

// StorageConfig defines the blob storage backend configuration.
type StorageConfig struct {
	Backend string             `yaml:"backend"` // "local" or "s3"
	Local   LocalStorageConfig `yaml:"local"`
	S3      S3StorageConfig    `yaml:"s3"`
}

// LocalStorageConfig defines local filesystem storage settings.
type LocalStorageConfig struct {
	Path string `yaml:"path"` // Directory to store blobs
}

// S3StorageConfig defines S3-compatible storage settings.
type S3StorageConfig struct {
	Endpoint  string `yaml:"endpoint"`   // S3-compatible endpoint URL
	Bucket    string `yaml:"bucket"`     // Bucket name
	Region    string `yaml:"region"`     // AWS region
	AccessKey string `yaml:"access_key"` // Access key ID (can use env var)
	SecretKey string `yaml:"secret_key"` // Secret access key (can use env var)
	PathStyle bool   `yaml:"path_style"` // Use path-style addressing (for MinIO/Ceph)
}

// DatabaseConfig defines database connection settings.
type DatabaseConfig struct {
	Driver   string         `yaml:"driver"` // "sqlite" or "postgres"
	SQLite   SQLiteConfig   `yaml:"sqlite"`
	Postgres PostgresConfig `yaml:"postgres"`
}

// SQLiteConfig defines SQLite-specific settings.
type SQLiteConfig struct {
	Path string `yaml:"path"` // Path to SQLite database file
}

// PostgresConfig defines PostgreSQL-specific settings.
type PostgresConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	Database string `yaml:"database"`
	SSLMode  string `yaml:"ssl_mode"`
}

// QuotaConfig defines storage quota settings.
type QuotaConfig struct {
	Enabled       bool  `yaml:"enabled"`
	DefaultBytes  int64 `yaml:"default_bytes"`  // Default quota for new users
	MaxBytes      int64 `yaml:"max_bytes"`      // Maximum allowed quota
	WarnThreshold int   `yaml:"warn_threshold"` // Percentage at which to warn (e.g., 80)
}

// CacheConfig defines optional cache settings (Redis/Dragonfly).
type CacheConfig struct {
	URL string `yaml:"url"` // Redis URL (e.g. redis://host:6379 or redis://:password@host:6379)
	TTL int    `yaml:"ttl"` // Default TTL in seconds (0 = no expiration)
}

// EncryptionConfig defines encryption settings for stored blobs.
type EncryptionConfig struct {
	Enabled   bool   `yaml:"enabled"`    // Enable server-side encryption at rest
	MasterKey string `yaml:"master_key"` // 32-byte hex-encoded master key (KEK)
	// PreviousMasterKeys are retired master keys, kept during a key rotation.
	// They only unwrap DEKs, never wrap new ones. An empty entry refuses to
	// start. Remove them once cmd/rewrap-keys reports nothing left under them.
	PreviousMasterKeys []string `yaml:"previous_master_keys"`
	// The server refuses to start if Enabled is set and MasterKey is empty.
	// WARNING: Losing the master key means losing access to all encrypted data
}

// CDNConfig defines CDN integration settings.
type CDNConfig struct {
	Enabled bool `yaml:"enabled"` // Enable CDN delivery

	// Public URL for direct access (e.g., https://cdn.example.com)
	// Used when the bucket/storage is publicly accessible
	PublicURL string `yaml:"public_url"`

	// Use presigned URLs for private bucket access
	// If true, generates time-limited presigned URLs for downloads
	PresignedURLs bool `yaml:"presigned_urls"`

	// Presigned URL expiry duration (e.g., "1h", "24h")
	// Default: 1h
	PresignedExpiry string `yaml:"presigned_expiry"`

	// Redirect to CDN instead of proxying content
	// If true, returns 302 redirects to CDN URLs
	// If false, proxies content through the API
	Redirect bool `yaml:"redirect"`

	// CacheControl header value for CDN-served content
	// Default: "public, max-age=31536000" (1 year for immutable content)
	CacheControl string `yaml:"cache_control"`
}

// IPFSConfig defines IPFS pinning service configuration.
type IPFSConfig struct {
	Enabled bool `yaml:"enabled"` // Enable IPFS pinning

	// Pinning service endpoint URL (IPFS Pinning Service API compatible)
	// Examples:
	//   - Pinata: https://api.pinata.cloud/psa
	//   - web3.storage: https://api.web3.storage
	//   - Filebase: https://api.filebase.io/v1/ipfs
	Endpoint string `yaml:"endpoint"`

	// Bearer token for authentication
	BearerToken string `yaml:"bearer_token"`

	// Gateway URL for accessing pinned content (optional)
	// Examples:
	//   - Public: https://ipfs.io/ipfs/
	//   - Cloudflare: https://cloudflare-ipfs.com/ipfs/
	//   - Pinata: https://gateway.pinata.cloud/ipfs/
	GatewayURL string `yaml:"gateway_url"`

	// Auto-pin newly uploaded blobs
	AutoPin bool `yaml:"auto_pin"`
}

// ChunkedUploadConfig defines chunked upload settings.
type ChunkedUploadConfig struct {
	Enabled           bool   `yaml:"enabled"`             // Enable chunked uploads
	DefaultChunkSize  int64  `yaml:"default_chunk_size"`  // Default chunk size in bytes (default: 5MB)
	MinChunkSize      int64  `yaml:"min_chunk_size"`      // Minimum chunk size (default: 1MB)
	MaxChunkSize      int64  `yaml:"max_chunk_size"`      // Maximum chunk size (default: 100MB)
	MaxSessionTTL     string `yaml:"max_session_ttl"`     // Maximum session lifetime (default: 24h)
	DefaultSessionTTL string `yaml:"default_session_ttl"` // Default session lifetime (default: 1h)
	TempDir           string `yaml:"temp_dir"`            // Directory for temporary chunks
}

// ExpirationConfig defines blob auto-expiration settings. When enabled, the
// server honors the X-Expiration upload header (an absolute Unix timestamp) and
// runs a background worker that deletes expired blobs.
type ExpirationConfig struct {
	Enabled         bool   `yaml:"enabled"`          // Enable the background cleanup worker
	CleanupInterval string `yaml:"cleanup_interval"` // How often to run cleanup (default: 1h)
	BatchSize       int    `yaml:"batch_size"`       // Max blobs deleted per cleanup run (default: 1000)
	GracePeriod     string `yaml:"grace_period"`     // Delay after expiry before deletion (default: 0s)
}

// UploadTierLimitsConfig defines per-tier upload restrictions.
// Zero values mean "no additional restriction for this tier":
//   - MaxFileBytes == 0: no per-tier file-size cap (global max_upload_size_bytes applies)
//   - AllowedTypePrefixes == nil/empty: no per-tier allowlist (global allowed_mime_types applies)
//   - UploadsPerDay == 0: no per-day cap
type UploadTierLimitsConfig struct {
	// MaxFileBytes is the maximum file size for this tier (bytes). 0 = use global limit.
	MaxFileBytes int64 `yaml:"max_file_bytes"`
	// AllowedTypePrefixes is a list of detected-mime prefixes permitted for this tier.
	// Matching is HasPrefix: "image/" matches image/jpeg, image/png, etc.
	// Empty list = unrestricted (inherits global allowed_mime_types).
	AllowedTypePrefixes []string `yaml:"allowed_type_prefixes"`
	// UploadsPerDay is the maximum number of uploads allowed per calendar day (UTC).
	// 0 = no per-day cap.
	UploadsPerDay int `yaml:"uploads_per_day"`
}

// UploadLimitsConfig defines tier-aware upload enforcement settings.
// Capability is never paywalled; tiers scale limits, not access.
// Set enabled: false (the default) for unrestricted self-hosted operation.
type UploadLimitsConfig struct {
	// Enabled must be true for any limits to apply.
	// When false, behavior is identical to today — no new restrictions.
	Enabled bool `yaml:"enabled"`
	// Anonymous users: NIP-07/extension login or auto-assigned address only.
	Anonymous UploadTierLimitsConfig `yaml:"anonymous"`
	// Named users: claimed a real (non-auto-assigned) address.
	Named UploadTierLimitsConfig `yaml:"named"`
	// Paid users: hold a non-expired quota grant or active subscription.
	Paid UploadTierLimitsConfig `yaml:"paid"`
}

// GCConfig defines the automated garbage-collection worker settings. When
// enabled, a background worker periodically deletes ownerless blobs (blobs with
// no blob_references row). Disabled by default so destructive reconciliation is
// opt-in per deployment.
// MediaMirrorConfig configures the remote-media mirror (custom emoji and other
// third-party images). Durations are strings here and parsed in the service
// layer, matching the rest of this file.
//
// The mirror exists so clients never contact third-party image hosts directly.
// It is OFF by default: it makes outbound requests on behalf of callers, which
// is not a behaviour to acquire silently on an upgrade.
type MediaMirrorConfig struct {
	Enabled bool `yaml:"enabled"`

	// SigningKey is the HMAC key for mirror links (>= 32 bytes). REQUIRED when
	// enabled -- the server refuses to start without it, because an unsigned
	// mirror is an open proxy. Never ship this to a browser.
	SigningKey string `yaml:"signing_key"`

	// SignatureTTL is how long a minted link stays valid ("0" = never expires).
	SignatureTTL string `yaml:"signature_ttl"`

	MaxObjectBytes   int64    `yaml:"max_object_bytes"`
	MaxPixels        int64    `yaml:"max_pixels"`
	MaxDimension     int      `yaml:"max_dimension"`
	AllowedMimeTypes []string `yaml:"allowed_mime_types"`

	FetchTimeout string `yaml:"fetch_timeout"`
	MaxRedirects int    `yaml:"max_redirects"`
	MaxSignBatch int    `yaml:"max_sign_batch"`

	CacheMaxBytes        int64  `yaml:"cache_max_bytes"`
	CacheLowWaterPercent int    `yaml:"cache_low_water_percent"`
	EvictInterval        string `yaml:"evict_interval"`

	NegativeTTL string `yaml:"negative_ttl"`
	RefusedTTL  string `yaml:"refused_ttl"`

	// AllowPrivateAddresses disables SSRF protection. Dangerous in public
	// deployments; only for a self-hoster mirroring from their own LAN.
	AllowPrivateAddresses bool     `yaml:"allow_private_addresses"`
	ExtraDeniedCIDRs      []string `yaml:"extra_denied_cidrs"`

	// OwnerPubkey owns mirrored blobs. Defaults to a synthetic marker key.
	OwnerPubkey string `yaml:"owner_pubkey"`
}


type GCConfig struct {
	Enabled   bool   `yaml:"enabled"`    // Enable the background reconcile worker
	Interval  string `yaml:"interval"`   // How often to reconcile (default: 1h)
	BatchSize int    `yaml:"batch_size"` // Max ownerless blobs deleted per run (default: 1000)
}

// FederationConfig defines Nostr-based federation settings.
type FederationConfig struct {
	Enabled bool `yaml:"enabled"` // Enable federation

	// Mode determines federation behavior:
	// - "publish": Only publish blob events to relays
	// - "subscribe": Only subscribe to blob events from relays
	// - "both": Full federation (publish and subscribe)
	Mode string `yaml:"mode"`

	// Server's Nostr private key for signing federation events
	// Can be nsec or hex format. Required when federation is enabled.
	ServerNsec string `yaml:"server_nsec"`

	// Relay URLs for publishing and subscribing to federation events
	RelayURLs []string `yaml:"relay_urls"`

	// Auto-mirror blobs discovered via federation
	AutoMirror bool `yaml:"auto_mirror"`

	// Minimum reference count before auto-mirroring a blob (default: 2)
	MirrorMinRefs int `yaml:"mirror_min_refs"`

	// Number of worker goroutines for event processing (default: 4)
	WorkerCount int `yaml:"worker_count"`

	// Batch size for event processing (default: 100)
	BatchSize int `yaml:"batch_size"`

	// Max retry attempts for publishing events (default: 3)
	RetryAttempts int `yaml:"retry_attempts"`

	// Delay between retries (default: "1m")
	RetryDelay string `yaml:"retry_delay"`
}

// PaymentConfig defines BUD-07 payment settings.
type PaymentConfig struct {
	Enabled bool `yaml:"enabled"` // Enable payment requirements for uploads

	// Pricing: satoshis per byte (e.g., 0.000001 = 1 sat per MB)
	SatoshisPerByte float64 `yaml:"satoshis_per_byte"`

	// Minimum payment amount in satoshis (to avoid dust)
	MinPaymentSats int64 `yaml:"min_payment_sats"`

	// Free tier: bytes allowed before payment required (0 = no free tier)
	FreeBytesLimit int64 `yaml:"free_bytes_limit"`

	// Payment request expiry in minutes (default: 30)
	RequestExpiryMins int `yaml:"request_expiry_mins"`

	// Lightning Network settings
	Lightning LightningConfig `yaml:"lightning"`

	// Cashu ecash settings
	Cashu CashuConfig `yaml:"cashu"`
}

// LightningConfig defines Lightning Network payment settings.
type LightningConfig struct {
	Enabled bool `yaml:"enabled"` // Enable Lightning payments

	// LND connection settings
	LNDHost  string `yaml:"lnd_host"`  // LND host (e.g., "localhost")
	RESTPort int    `yaml:"rest_port"` // LND REST port (default: 8080)
	Insecure bool   `yaml:"insecure"`  // Use HTTP instead of HTTPS (not recommended)

	// Path to TLS certificate (optional, skips verification if not provided)
	TLSCertPath string `yaml:"tls_cert_path"`

	// Macaroon authentication (one of these is required)
	MacaroonPath string `yaml:"macaroon_path"` // Path to macaroon file
	MacaroonHex  string `yaml:"macaroon_hex"`  // Macaroon as hex string (for env vars)

	// Default invoice memo/description
	InvoiceMemo string `yaml:"invoice_memo"`
}

// CashuConfig defines Cashu ecash payment settings.
type CashuConfig struct {
	Enabled bool `yaml:"enabled"` // Enable Cashu payments

	// Cashu mint URLs (multiple for redundancy)
	MintURLs []string `yaml:"mint_urls"`
}

// TranscodingConfig defines video transcoding settings.
type TranscodingConfig struct {
	// Work directory for temporary transcoding files
	WorkDir string `yaml:"work_dir"`

	// Path to FFmpeg binary (empty = auto-detect)
	FFmpegPath string `yaml:"ffmpeg_path"`

	// Hardware acceleration settings
	HWAccel HWAccelConfig `yaml:"hwaccel"`
}

// HWAccelConfig defines hardware acceleration settings for video transcoding.
type HWAccelConfig struct {
	// Type of hardware acceleration to use
	// Options: "none", "nvenc", "qsv", "vaapi", "auto"
	// Default: "none" (software encoding)
	Type string `yaml:"type"`

	// Device path for VAAPI (e.g., /dev/dri/renderD128)
	// Only used when type is "vaapi"
	Device string `yaml:"device"`

	// Encoder preset (varies by encoder)
	// - NVENC: p1-p7 (p1=fastest, p7=highest quality), default: p4
	// - QSV: veryfast, faster, fast, medium, slow, slower, veryslow
	// - libx264: ultrafast, superfast, veryfast, faster, fast, medium, slow, slower, veryslow
	Preset string `yaml:"preset"`

	// Look-ahead frames for NVENC (0 = disabled)
	// Higher values improve quality but increase latency and memory usage
	LookAhead int `yaml:"look_ahead"`
}

// RateLimitConfig defines a single rate limit.
type RateLimitConfig struct {
	Requests int    `yaml:"requests"` // Max requests per window
	Window   string `yaml:"window"`   // Time window (e.g., "1m", "1h")
}

// RateLimitingConfig defines rate limiting settings.
type RateLimitingConfig struct {
	Enabled bool `yaml:"enabled"` // Enable rate limiting

	// LimitInternalCallers also limits in-cluster callers (a private peer
	// with no client IP header, i.e. one that never passed the public edge).
	// Off by default: those are services like Stash's server, whose users
	// would all share one bucket per pod; such services limit their own users.
	LimitInternalCallers bool `yaml:"limit_internal_callers"`
	// ClientIPHeader mirrors Config.ClientIPHeader; filled in by defaults.
	ClientIPHeader string `yaml:"-"`

	// Per-IP limits (for unauthenticated requests)
	IP struct {
		Download RateLimitConfig `yaml:"download"` // GET requests for blobs
		Upload   RateLimitConfig `yaml:"upload"`   // PUT/POST requests
		General  RateLimitConfig `yaml:"general"`  // All other requests
	} `yaml:"ip"`

	// Per-pubkey limits (for authenticated requests)
	Pubkey struct {
		Download RateLimitConfig `yaml:"download"` // GET requests for blobs
		Upload   RateLimitConfig `yaml:"upload"`   // PUT/POST requests
		General  RateLimitConfig `yaml:"general"`  // All other requests
	} `yaml:"pubkey"`

	// Bandwidth limits
	Bandwidth struct {
		DownloadMBPerMinute int `yaml:"download_mb_per_minute"` // Max download MB per minute
		UploadMBPerMinute   int `yaml:"upload_mb_per_minute"`   // Max upload MB per minute
	} `yaml:"bandwidth"`

	// Whitelist of pubkeys exempt from rate limiting
	WhitelistedPubkeys []string `yaml:"whitelisted_pubkeys"`
}

type Config struct {
	// Legacy field for backwards compatibility - use Database.SQLite.Path instead
	DbPath             string              `yaml:"db_path"`
	LogLevel           string              `yaml:"log_level"`
	ApiAddr            string              `yaml:"api_addr"`
	CdnUrl             string              `yaml:"cdn_url"`
	AdminPubkey        string              `yaml:"admin_pubkey"`
	MaxUploadSizeBytes int                 `yaml:"max_upload_size_bytes"`
	AccessControlRules []AccessControlRule `yaml:"access_control_rules"`
	AllowedMimeTypes   []string            `yaml:"allowed_mime_types"`

	// TrustedProxies are the CIDRs whose ClientIPHeader is believed. Only the
	// in-cluster router should match; any other peer is taken as the client.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// ClientIPHeader is the header the public edge OVERWRITES with the real
	// client address. Never X-Forwarded-For: the edge appends to it, so its
	// leftmost entry is client-controlled.
	ClientIPHeader string `yaml:"client_ip_header"`

	// New configuration sections
	Storage       StorageConfig       `yaml:"storage"`
	Database      DatabaseConfig      `yaml:"database"`
	Quota         QuotaConfig         `yaml:"quota"`
	Cache         CacheConfig         `yaml:"cache"`
	Encryption    EncryptionConfig    `yaml:"encryption"`
	CDN           CDNConfig           `yaml:"cdn"`
	RateLimiting  RateLimitingConfig  `yaml:"rate_limiting"`
	IPFS          IPFSConfig          `yaml:"ipfs"`
	Transcoding   TranscodingConfig   `yaml:"transcoding"`
	ChunkedUpload ChunkedUploadConfig `yaml:"chunked_upload"`
	Federation    FederationConfig    `yaml:"federation"`
	Payment       PaymentConfig       `yaml:"payment"`
	Platform      PlatformConfig      `yaml:"platform"`
	Expiration    ExpirationConfig    `yaml:"expiration"`
	GC            GCConfig            `yaml:"gc"`
	UploadLimits  UploadLimitsConfig  `yaml:"upload_limits"`
	MediaMirror   MediaMirrorConfig   `yaml:"media_mirror"`
}

func NewConfig(path string) (*Config, error) {
	bytes, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	// Expand environment variables in config
	expanded := os.ExpandEnv(string(bytes))

	config := &Config{}
	err = yaml.Unmarshal([]byte(expanded), config)
	if err != nil {
		return nil, err
	}

	// Apply defaults and backwards compatibility
	config.applyDefaults()

	return config, nil
}

// applyDefaults sets default values and handles backwards compatibility.
func (c *Config) applyDefaults() {
	if c.TrustedProxies == nil {
		c.TrustedProxies = []string{
			"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8",
			"::1/128", "fc00::/7",
		}
	}
	if c.ClientIPHeader == "" {
		c.ClientIPHeader = "X-Real-IP"
	}
	c.RateLimiting.ClientIPHeader = c.ClientIPHeader

	// Backwards compatibility: if legacy db_path is set but Database is not configured
	if c.DbPath != "" && c.Database.Driver == "" {
		c.Database.Driver = "sqlite"
		c.Database.SQLite.Path = c.DbPath
	}

	// Default database driver
	if c.Database.Driver == "" {
		c.Database.Driver = "sqlite"
	}

	// Default SQLite path
	if c.Database.Driver == "sqlite" && c.Database.SQLite.Path == "" {
		c.Database.SQLite.Path = "db/database.sqlite3"
	}

	// Default PostgreSQL settings
	if c.Database.Postgres.Port == 0 {
		c.Database.Postgres.Port = 5432
	}
	if c.Database.Postgres.SSLMode == "" {
		c.Database.Postgres.SSLMode = "prefer"
	}

	// Default storage backend
	if c.Storage.Backend == "" {
		c.Storage.Backend = "local"
	}

	// Default local storage path
	if c.Storage.Local.Path == "" {
		c.Storage.Local.Path = "data/blobs"
	}

	// Default S3 settings
	if c.Storage.S3.Region == "" {
		c.Storage.S3.Region = "us-east-1"
	}

	// Default quota settings
	if c.Quota.DefaultBytes == 0 {
		c.Quota.DefaultBytes = 1 * 1024 * 1024 * 1024 // 1 GB
	}
	if c.Quota.MaxBytes == 0 {
		c.Quota.MaxBytes = 100 * 1024 * 1024 * 1024 // 100 GB
	}
	if c.Quota.WarnThreshold == 0 {
		c.Quota.WarnThreshold = 80
	}

	// Default CDN settings
	if c.CDN.PresignedExpiry == "" {
		c.CDN.PresignedExpiry = "1h"
	}
	if c.CDN.CacheControl == "" {
		c.CDN.CacheControl = "public, max-age=31536000" // 1 year for immutable content
	}

	// Default rate limiting settings
	if c.RateLimiting.IP.Download.Requests == 0 {
		c.RateLimiting.IP.Download.Requests = 100
		c.RateLimiting.IP.Download.Window = "1m"
	}
	if c.RateLimiting.IP.Upload.Requests == 0 {
		c.RateLimiting.IP.Upload.Requests = 10
		c.RateLimiting.IP.Upload.Window = "1m"
	}
	if c.RateLimiting.IP.General.Requests == 0 {
		c.RateLimiting.IP.General.Requests = 60
		c.RateLimiting.IP.General.Window = "1m"
	}
	if c.RateLimiting.Pubkey.Download.Requests == 0 {
		c.RateLimiting.Pubkey.Download.Requests = 200
		c.RateLimiting.Pubkey.Download.Window = "1m"
	}
	if c.RateLimiting.Pubkey.Upload.Requests == 0 {
		c.RateLimiting.Pubkey.Upload.Requests = 30
		c.RateLimiting.Pubkey.Upload.Window = "1m"
	}
	if c.RateLimiting.Pubkey.General.Requests == 0 {
		c.RateLimiting.Pubkey.General.Requests = 120
		c.RateLimiting.Pubkey.General.Window = "1m"
	}
	if c.RateLimiting.Bandwidth.DownloadMBPerMinute == 0 {
		c.RateLimiting.Bandwidth.DownloadMBPerMinute = 100 // 100 MB/min default
	}
	if c.RateLimiting.Bandwidth.UploadMBPerMinute == 0 {
		c.RateLimiting.Bandwidth.UploadMBPerMinute = 50 // 50 MB/min default
	}
	// The upload budget is checked against Content-Length before the body is
	// read, so it must at least fit the largest upload we accept; otherwise
	// every upload above it is refused forever.
	if maxMB := (c.MaxUploadSizeBytes + (1<<20 - 1)) >> 20; c.RateLimiting.Bandwidth.UploadMBPerMinute < maxMB {
		c.RateLimiting.Bandwidth.UploadMBPerMinute = maxMB
	}

	// Default IPFS settings
	if c.IPFS.GatewayURL == "" {
		c.IPFS.GatewayURL = "https://ipfs.io/ipfs/"
	}

	// Default transcoding settings
	if c.Transcoding.HWAccel.Type == "" {
		c.Transcoding.HWAccel.Type = "none" // Default to software encoding
	}

	// Default chunked upload settings
	if c.ChunkedUpload.DefaultChunkSize == 0 {
		c.ChunkedUpload.DefaultChunkSize = 5 * 1024 * 1024 // 5MB
	}
	if c.ChunkedUpload.MinChunkSize == 0 {
		c.ChunkedUpload.MinChunkSize = 1 * 1024 * 1024 // 1MB
	}
	if c.ChunkedUpload.MaxChunkSize == 0 {
		c.ChunkedUpload.MaxChunkSize = 100 * 1024 * 1024 // 100MB
	}
	if c.ChunkedUpload.MaxSessionTTL == "" {
		c.ChunkedUpload.MaxSessionTTL = "24h"
	}
	if c.ChunkedUpload.DefaultSessionTTL == "" {
		c.ChunkedUpload.DefaultSessionTTL = "1h"
	}
	if c.ChunkedUpload.TempDir == "" {
		c.ChunkedUpload.TempDir = "/tmp/blossom-chunks"
	}

	// Default expiration settings
	if c.Expiration.CleanupInterval == "" {
		c.Expiration.CleanupInterval = "1h"
	}
	if c.Expiration.BatchSize == 0 {
		c.Expiration.BatchSize = 1000
	}
	if c.Expiration.GracePeriod == "" {
		c.Expiration.GracePeriod = "0s"
	}

	// Default GC worker settings (worker stays disabled unless explicitly enabled)
	if c.GC.Interval == "" {
		c.GC.Interval = "1h"
	}
	if c.GC.BatchSize == 0 {
		c.GC.BatchSize = 1000
	}

	// Default federation settings
	if c.Federation.Mode == "" {
		c.Federation.Mode = "both" // Full federation by default when enabled
	}
	if c.Federation.MirrorMinRefs == 0 {
		c.Federation.MirrorMinRefs = 2
	}
	if c.Federation.WorkerCount == 0 {
		c.Federation.WorkerCount = 4
	}
	if c.Federation.BatchSize == 0 {
		c.Federation.BatchSize = 100
	}
	if c.Federation.RetryAttempts == 0 {
		c.Federation.RetryAttempts = 3
	}
	if c.Federation.RetryDelay == "" {
		c.Federation.RetryDelay = "1m"
	}

	// Default payment settings
	if c.Payment.SatoshisPerByte == 0 {
		c.Payment.SatoshisPerByte = 0.000001 // 1 sat per MB
	}
	if c.Payment.MinPaymentSats == 0 {
		c.Payment.MinPaymentSats = 1 // Minimum 1 sat
	}
	if c.Payment.RequestExpiryMins == 0 {
		c.Payment.RequestExpiryMins = 30 // 30 minute expiry
	}
	if c.Payment.Lightning.RESTPort == 0 {
		c.Payment.Lightning.RESTPort = 8080
	}
	if c.Payment.Lightning.InvoiceMemo == "" {
		c.Payment.Lightning.InvoiceMemo = "Blossom Upload"
	}

	// Default platform settings (standalone mode for backwards compatibility)
	if c.Platform.Mode == "" {
		c.Platform.Mode = "standalone"
	}
	if c.Platform.ServiceID == "" {
		c.Platform.ServiceID = "blossom"
	}
}

// GetDatabasePath returns the SQLite database path for backwards compatibility.
func (c *Config) GetDatabasePath() string {
	if c.Database.SQLite.Path != "" {
		return c.Database.SQLite.Path
	}
	return c.DbPath
}

// ApplyDefaults applies default values to the config.
// This is called automatically by NewConfig, but can be called manually
// when creating config structs directly (e.g., in tests).
func (c *Config) ApplyDefaults() {
	c.applyDefaults()
}

// IsPlatformMode returns true if running in unified platform mode.
func (c *Config) IsPlatformMode() bool {
	return c.Platform.Mode == "platform"
}

// IsStandaloneMode returns true if running in standalone mode.
func (c *Config) IsStandaloneMode() bool {
	return c.Platform.Mode == "" || c.Platform.Mode == "standalone"
}
