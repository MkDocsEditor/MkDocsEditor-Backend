package configuration

import "time"

type (
	ServerConfiguration struct {
		Host string `yaml:"host"`
		Port int    `yaml:"port"`
		// InstanceName is shown by clients in onboarding screens (default: host of WikiURL,
		// else of auth.clientUrl, else of the request)
		InstanceName string `yaml:"instanceName"`
		// WikiURL is the published MkDocs site, reported by GET /server-info/
		WikiURL string `yaml:"wikiUrl"`
		// BackendURL is the public base URL of this API, used in connect links (default:
		// derived from the request)
		BackendURL string `yaml:"backendUrl"`
		// MaxUploadBytes is the largest file of an upload: an upload URL (MCP tool
		// request_upload, docs/mcp.md), POST /resource/ and a file registered at
		// /reservations/ (default 64 MiB)
		MaxUploadBytes int64 `yaml:"maxUploadBytes"`
		// Reservations limits the files that clients register before they send them, see
		// docs/offline-resources.md
		Reservations ReservationsConfiguration `yaml:"reservations"`
		// TrustedProxies are the addresses (CIDRs or IPs) of reverse proxies whose
		// X-Forwarded-For and X-Forwarded-Proto headers are trusted
		TrustedProxies []string `yaml:"trustedProxies"`
		// Metrics configures the Prometheus metrics, see docs/metrics.md
		Metrics MetricsConfiguration `yaml:"metrics"`
		// Auth configures accounts and sessions, see docs/auth.md
		Auth AuthConfiguration `yaml:"auth"`
		CORS CorsConfiguration `yaml:"cors"`
		// Push configures Web Push, see docs/push.md
		Push PushConfiguration `yaml:"push"`
		// Models configures the rendering of 3D models, see docs/models.md
		Models ModelsConfiguration `yaml:"models"`
	}

	ReservationsConfiguration struct {
		// MaxPendingBytes is the sum of the declared sizes of the registered files that an
		// account may have pending (default 1 GiB)
		MaxPendingBytes int64 `yaml:"maxPendingBytes"`
		// MaxPending is the number of registered files that an account may have pending
		// (default 500)
		MaxPending int `yaml:"maxPending"`
		// MaxPages is the number of registrations of pages and folders that an account may have
		// stored: created, rejected and expired ones, until they leave the table 30 days after
		// they are finished (default 1000)
		MaxPages int `yaml:"maxPages"`
		// PendingDays is how long a registration lasts without activity before it expires
		// (default 30)
		PendingDays int `yaml:"pendingDays"`
	}

	ModelsConfiguration struct {
		// Disabled turns model rendering off: no .scad renders and no model thumbnails.
		// GET /resource/{id}/model/ still returns .stl files.
		Disabled bool `yaml:"disabled"`
		// OpenSCAD is the openscad binary, a name in PATH or a path (default "openscad").
		// Without it, .scad files are not rendered.
		OpenSCAD string `yaml:"openscad"`
		// Timeout ends a render that takes longer (default 60s)
		Timeout time.Duration `yaml:"timeout"`
		// MaxConcurrent is the number of renders that run at the same time (default 2)
		MaxConcurrent int `yaml:"maxConcurrent"`
		// MemoryLimit is the address space limit of openscad in MiB (default 2048, -1: none)
		MemoryLimit int `yaml:"memoryLimit"`
		// MaxModelBytes is the largest STL that openscad may write and that gets a thumbnail
		// (default 256 MiB)
		MaxModelBytes int64 `yaml:"maxModelBytes"`
		// LibraryPaths are folders outside the docs folder that .scad files may use, for
		// libraries like BOSL2. They become OPENSCADPATH.
		LibraryPaths []string `yaml:"libraryPaths"`
	}

	PushConfiguration struct {
		// Disabled turns Web Push off
		Disabled bool `yaml:"disabled"`
		// AllowedHosts are the push services the server sends to, as host or host:port.
		// Without any, push is off.
		AllowedHosts []string `yaml:"allowedHosts"`
		// Subject is the contact in the VAPID tokens, a mailto: or https: URL
		// (default: backendUrl, else wikiUrl, else mailto:mkdocseditor@localhost)
		Subject string `yaml:"subject"`
	}

	MetricsConfiguration struct {
		// Enabled serves /metrics on a port of its own
		Enabled bool `yaml:"enabled"`
		// Host the metrics server listens on (default: server.host)
		Host string `yaml:"host"`
		// Port the metrics server listens on (default 9413)
		Port int `yaml:"port"`
		// EventLog writes the sync events as JSON lines to stdout
		EventLog bool `yaml:"eventLog"`
	}

	AuthConfiguration struct {
		// Disabled turns authentication off: every request is the anonymous admin (development only)
		Disabled bool `yaml:"disabled"`
		// ClientURL is the web client, used for setup, invite and reset links
		ClientURL string `yaml:"clientUrl"`
		// SessionIdleTimeout ends sessions that were not used for this long (default 720h)
		SessionIdleTimeout time.Duration `yaml:"sessionIdleTimeout"`
		// SessionMaxLifetime ends sessions this long after the login (default 2160h)
		SessionMaxLifetime time.Duration `yaml:"sessionMaxLifetime"`
		// CookieSecure is "auto" (default), "always" or "never"
		CookieSecure string `yaml:"cookieSecure"`
		// SecretKeyFile holds the server key (default <stateDir>/auth.key)
		SecretKeyFile string `yaml:"secretKeyFile"`
		// AuditRetention is how long audit events are kept (default 8760h)
		AuditRetention time.Duration `yaml:"auditRetention"`
		// RateLimits of the login endpoints
		RateLimits RateLimitConfiguration `yaml:"rateLimits"`
		// WebAuthn configures passkeys
		WebAuthn WebAuthnConfiguration `yaml:"webauthn"`
		// Users are imported once into the account database, then ignored
		Users []UserConfiguration `yaml:"users"`
	}

	RateLimitConfiguration struct {
		// Disabled turns all rate limits off (automated tests only)
		Disabled bool `yaml:"disabled"`
		// PerIPBurst is the burst of the per-IP token bucket (default 20)
		PerIPBurst int `yaml:"perIpBurst"`
		// PerIPRefill adds one token to the per-IP bucket every this long (default 6s)
		PerIPRefill time.Duration `yaml:"perIpRefill"`
		// AccountFailuresBeforeBackoff is the number of failures per account before the
		// exponential backoff starts (default 5)
		AccountFailuresBeforeBackoff int `yaml:"accountFailuresBeforeBackoff"`
		// MaxBackoff caps the backoff (default 15m)
		MaxBackoff time.Duration `yaml:"maxBackoff"`
	}

	WebAuthnConfiguration struct {
		// RPID is the relying party id (default: host of clientUrl)
		RPID string `yaml:"rpId"`
		// RPName is shown by authenticators (default MkDocsEditor)
		RPName string `yaml:"rpName"`
		// Origins are the allowed web origins (default: origin of clientUrl and the CORS origins)
		Origins []string `yaml:"origins"`
		// Android apps that may use the passkeys
		Android []AndroidAppConfiguration `yaml:"android"`
		// ServeAssetLinks serves /.well-known/assetlinks.json from the backend
		ServeAssetLinks bool `yaml:"serveAssetLinks"`
	}

	AndroidAppConfiguration struct {
		PackageName            string   `yaml:"packageName"`
		SHA256CertFingerprints []string `yaml:"sha256CertFingerprints"`
	}

	UserConfiguration struct {
		Username string `yaml:"username"`
		// PasswordHash is a bcrypt hash, see "mkdocsrest hash-password"
		PasswordHash string `yaml:"passwordHash"`
		// DisplayName is shown to other users and used as the git author name (optional)
		DisplayName string `yaml:"displayName"`
		// Email is used as the git author email (optional)
		Email string `yaml:"email"`
		// Role is one of admin, editor, reader (default: editor)
		Role string `yaml:"role"`
		// Color overrides the colour derived from the username, e.g. "#1971c2" (optional)
		Color string `yaml:"color"`
	}

	CorsConfiguration struct {
		AllowedOrigins []string `yaml:"allowedOrigins"`
		AllowedMethods []string `yaml:"allowedMethods"`
	}
)
