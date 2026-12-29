package api

import (
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/middleware"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/audit"
	"github.com/jincaiw/GoDDI/internal/auth"
	"github.com/jincaiw/GoDDI/internal/clustercoord"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/configdraft"
	"github.com/jincaiw/GoDDI/internal/configver"
	"github.com/jincaiw/GoDDI/internal/database"
	"github.com/jincaiw/GoDDI/internal/dhcp/leasepolicy"
	"github.com/jincaiw/GoDDI/internal/federation"
	"github.com/jincaiw/GoDDI/internal/license"
	"github.com/jincaiw/GoDDI/internal/metrics"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// clusterCoordinator is the process-wide ADR-0005 coordinator, set before the
// router is built. The router needs it to serve the peer endpoints, and passing it
// through the config would put a live object into a value type.
var clusterCoordinator *clustercoord.Coordinator

// SetClusterCoordinator publishes the coordinator for the peer endpoints.
func SetClusterCoordinator(c *clustercoord.Coordinator) { clusterCoordinator = c }

// NewRouter creates and configures the main API router.
func NewRouter(cfg *config.Config, db *database.DB) http.Handler {
	r := chi.NewRouter()

	// Licence endpoints read and write the installed licence file. The service
	// is installed here so the handlers stay stateless.
	if cfg.License.Enabled() {
		licenseFile := cfg.License.File
		if licenseFile == "" {
			licenseFile = config.DefaultLicenseFile
		}
		handler.InitLicenseService(&handler.LicenseService{
			File:      licenseFile,
			PublicKey: cfg.License.PublicKeyBytes(),
		})
	}

	// Create handlers with dependencies.
	h := handler.NewHandlers(db.DB, cfg.Security.JWTSecret, cfg.Security.EncryptionKey, cfg.Security.LoginRateLimit, cfg.Security.LoginRateWindow)

	// Config validation happens before serving. Fail closed for direct
	// callers that pass invalid federation policy to NewRouter.
	provider, providerErr := federation.New(cfg.SSO, nil)
	if providerErr != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Invalid identity policy", http.StatusServiceUnavailable)
		})
	}
	h.OIDC = provider
	// Create RBAC manager for middleware.
	rbacMgr := rbac.NewRBACManager(db.DB)

	// Create audit manager for middleware.
	auditMgr := audit.NewAuditManager(db.DB)

	// Create JWT manager for middleware. Config validation already enforces a
	// sane secret, but never continue silently if creation fails.
	jwtMgr, jwtErr := auth.NewJWTManager(cfg.Security.JWTSecret)
	if jwtErr != nil {
		slog.Error("invalid JWT secret; authentication will reject all tokens", "error", jwtErr)
	}

	// Create session manager for JWT session validation.
	sessMgr := auth.NewSessionManager(db.DB)
	tokenMgr := auth.NewTokenManager(db.DB)

	// Global middleware.
	r.Use(chimw.RequestID)
	// Forwarding headers are accepted only from explicitly configured proxy CIDRs.
	// Direct deployments keep RemoteAddr, so a client cannot spoof rate-limit or
	// audit identities with X-Forwarded-For/X-Real-IP.
	r.Use(middleware.TrustedRealIP(cfg.Security.TrustedProxyCIDRs))
	r.Use(middleware.Logger)
	r.Use(chimw.Recoverer)
	r.Use(chimw.Timeout(60 * time.Second))
	r.Use(middleware.CORS(cfg))
	// Security headers. HSTS is only sent when the server itself terminates
	// TLS; behind a TLS-terminating reverse proxy the proxy should emit it.
	r.Use(securityHeaders(cfg.Server.TLS.Enabled))
	// Record API request metrics (method/route-pattern/status labels).
	r.Use(metrics.MetricsMiddleware)

	// Limit request body size to 10MB to prevent OOM attacks.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
			next.ServeHTTP(w, r)
		})
	})

	// Health check. Liveness only: it answers whether the process is running,
	// never whether it is degraded. See handler.Health for why degradation
	// must not fail a liveness probe.
	r.Get("/health", handler.Health)

	// Readiness. Degradation is reported here, unauthenticated because a
	// probe that needs a credential is a probe an orchestrator cannot use,
	// and deliberately coarse: the level and nothing else. The detail behind
	// it is reconnaissance and is served from the authenticated route below,
	// for the same reason /metrics is authenticated.
	r.Get("/ready", handler.Ready)

	// OpenAPI documentation (public, no sensitive data). Can be disabled
	// for hardened deployments via server.expose_openapi / env
	// GODDI_SERVER_EXPOSE_OPENAPI.
	if cfg.Server.ExposeOpenAPI {
		r.Get("/api/v1/openapi.json", OpenAPIHandler)
	}

	// Prometheus metrics endpoint.
	// Authenticated: the payload exposes request volumes, route patterns and
	// status distributions, which is useful reconnaissance for an attacker.
	// The allowlist applies here too: metrics are part of the management
	// surface, not a probe.
	//
	// The allowlist is the outer of the two, matching the order the API group
	// below uses. Refusing by address before any credential work means a source
	// that will be refused regardless does not get to spend the server's
	// database round-trips, and does not learn from a 401-then-403 difference
	// whether the token it presented was valid.
	if cfg.Metrics.Enabled {
		r.With(middleware.AdminAllowList(cfg.Security.AdminAllowCIDRs)).
			With(middleware.Authentication(jwtMgr, sessMgr, tokenMgr, db.DB), h.CurrentAuthority).
			Handle(cfg.Metrics.Path, metrics.PrometheusHandler())
	}

	// ADR-0013 configuration replication: the author serves its configuration
	// tables as a JSON snapshot here. It is authorised by the shared-secret
	// header, not a session, so it lives outside /api/v1 and its admin
	// allowlist. The handler fails closed (503) when no token is configured, so
	// registering it unconditionally cannot expose the configuration.
	r.Get("/internal/cluster/config/snapshot",
		handler.ConfigSnapshotHandler(db.DB, cfg.Cluster.NodeName, cfg.Cluster.ConfigReplicationToken))

	// ADR-0005 coordinator peer endpoints: vote and lease acknowledgement. Like
	// the snapshot endpoint they sit outside /api/v1 and its admin allowlist,
	// and are authorised by the shared peer token rather than a session. They
	// are registered only when the coordinator is enabled, so a deployment that
	// does not use it exposes nothing new.
	if cfg.ClusterCoord.Enabled {
		if coord := clusterCoordinator; coord != nil {
			token := cfg.ClusterCoord.PeerToken
			r.Post("/internal/cluster/coord/vote", clustercoord.VoteHandler(coord, token))
			r.Post("/internal/cluster/coord/ack", clustercoord.AckHandler(coord, token))
		}
	}

	// API v1 routes.
	r.Route("/api/v1", func(r chi.Router) {
		// The management surface, and the only place the allowlist is applied
		// without qualification. /health and /ready are registered above it on
		// purpose: they belong to the orchestrator, not to the console, and an
		// orchestrator whose probe is refused restarts the process -- so a
		// mistyped entry here would cause the outage it was meant to prevent.
		r.Use(handler.EnterpriseStaticProblems)
		r.Use(middleware.AdminAllowList(cfg.Security.AdminAllowCIDRs))
		// Licence enforcement sits on the management surface only. The DHCP and
		// DNS listeners never pass through this router, which is the point: an
		// expired licence stops configuration changes, not the network.
		// The decision is computed once at router construction rather than per
		// request: the licence changes when an operator installs one, which
		// restarts nothing, so a per-request read would be the only way to pick
		// it up -- but a per-request file read on every management call is a
		// cost paid by every request for a value that changes almost never.
		// Installing a licence therefore takes effect at the next start, which
		// is documented rather than silently assumed.
		if cfg.License.Enabled() {
			r.Use(middleware.LicenseGate(licenseDecision(cfg)))
		}
		// Public routes (no auth required).
		r.Group(func(r chi.Router) {
			r.Post("/auth/init", h.InitAdmin)
			r.Get("/auth/oidc", h.SSOAvailability)
			r.Get("/auth/oidc/start", h.BeginSSO)
			r.Get("/auth/oidc/callback", h.SSOCallback)
			r.Post("/auth/oidc/complete", h.CompleteSSO)
			r.Post("/auth/login", h.Login)
			r.Post("/auth/refresh", h.RefreshToken)
		})

		// Authenticated routes.
		r.Group(func(r chi.Router) {
			r.Use(middleware.Authentication(jwtMgr, sessMgr, tokenMgr, db.DB), h.CurrentAuthority)
			r.Use(middleware.CSRFProtection(cfg))
			r.Use(handler.EnterpriseStaticBodyLimit)
			// Audit authenticated write operations across every API resource. The
			// middleware itself skips read-only requests, so it does not audit the
			// audit-log listing endpoint while still covering DNS/debug mutations.
			// Keep it after authentication so user identity is available in the entry.
			r.Use(audit.AuditMiddleware(auditMgr))
			// ADR-0005 single-author rule: on a deployment that marks this node
			// as not the configuration author, configuration writes are refused
			// (409) instead of producing a second, divergent revision. Reads and
			// the data planes are unaffected.
			r.Use(middleware.ConfigAuthor(cfg.Cluster.IsConfigAuthor(), cfg.Cluster.NodeName))

			// Auth.
			r.Post("/auth/logout", h.Logout)
			r.Get("/auth/me", h.GetCurrentUser)
			r.Post("/auth/change-password", h.ChangePassword)
			// Login lockout administration: an account locked out by repeated
			// failures cannot log in to unlock itself, so an administrator
			// must be able to list and clear lockouts.
			r.With(rbac.RequirePermission(rbacMgr, "user", "read")).Get("/auth/lockouts", h.ListLockouts)
			r.With(rbac.RequirePermission(rbacMgr, "user", "write")).Post("/auth/unlock", h.UnlockUser)
			r.Post("/auth/totp/setup", h.SetupTOTP)
			r.Post("/auth/totp/verify", h.VerifyAndEnableTOTP)
			r.Post("/auth/totp/disable", h.DisableTOTPHandler)
			r.Get("/auth/sessions", h.ListSessions)
			r.Delete("/auth/sessions/{id}", h.DeleteSession)

			// Users - with RBAC.
			r.Route("/users", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "user", "read"), rbac.RequirePermission(rbacMgr, "role", "read"), rbac.RequirePermission(rbacMgr, "role", "write")).Post("/{id}/access-preview", h.PreviewAccess)
				r.With(rbac.RequirePermission(rbacMgr, "user", "read")).Get("/", h.ListUsers)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write")).Post("/", h.CreateUser)
				r.With(rbac.RequirePermission(rbacMgr, "user", "read")).Get("/{id}", h.GetUser)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write")).Put("/{id}", h.UpdateUser)
				r.With(rbac.RequirePermission(rbacMgr, "user", "delete")).Delete("/{id}", h.DeleteUser)
				// Assigning a role IS granting permissions. Gating it on user:write
				// alone would let a holder of user:read+user:write read the admin
				// role's UUID from any user and hand it to themselves, defeating the
				// role:write boundary that exists to prevent exactly that.
				r.With(rbac.RequirePermission(rbacMgr, "user", "write"), rbac.RequirePermission(rbacMgr, "role", "write")).Post("/{id}/roles", h.AssignUserRoles)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write")).Delete("/{id}/roles/{roleId}", h.RemoveUserRole)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write")).Post("/{id}/groups", h.AssignUserGroup)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write")).Delete("/{id}/groups/{groupId}", h.RemoveUserGroup)
			})

			// Groups - with RBAC.
			r.Route("/groups", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "group", "read")).Get("/", h.ListGroups)
				r.With(rbac.RequirePermission(rbacMgr, "group", "write")).Post("/", h.CreateGroup)
				r.With(rbac.RequirePermission(rbacMgr, "group", "read")).Get("/{id}", h.GetGroup)
				r.With(rbac.RequirePermission(rbacMgr, "group", "write")).Put("/{id}", h.UpdateGroup)
				r.With(rbac.RequirePermission(rbacMgr, "group", "delete")).Delete("/{id}", h.DeleteGroup)
				r.With(rbac.RequirePermission(rbacMgr, "group", "write")).Post("/{id}/roles", h.AssignGroupRoles)
				r.With(rbac.RequirePermission(rbacMgr, "group", "write")).Delete("/{id}/roles/{roleId}", h.RemoveGroupRole)
			})

			// Roles - with RBAC.
			r.Route("/roles", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "role", "read")).Get("/", h.ListRoles)
				r.With(rbac.RequirePermission(rbacMgr, "role", "write")).Post("/", h.CreateRole)
				r.With(rbac.RequirePermission(rbacMgr, "role", "read")).Get("/{id}", h.GetRole)
				r.With(rbac.RequirePermission(rbacMgr, "role", "write")).Put("/{id}", h.UpdateRole)
				r.With(rbac.RequirePermission(rbacMgr, "role", "delete")).Delete("/{id}", h.DeleteRole)
				r.With(rbac.RequirePermission(rbacMgr, "role", "write")).Post("/{id}/permissions", h.AssignRolePermissions)
				r.With(rbac.RequirePermission(rbacMgr, "role", "write")).Put("/{id}/permissions", h.SetRolePermissions)
				r.With(rbac.RequirePermission(rbacMgr, "role", "write")).Delete("/{id}/permissions/{permId}", h.RemoveRolePermission)
			})

			// Permissions.
			r.Route("/permissions", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "role", "read")).Get("/", h.ListPermissionsHandler)
			})

			// API Tokens - with RBAC.
			r.Route("/tokens", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "token", "read")).Get("/", h.ListAPITokens)
				r.With(rbac.RequirePermission(rbacMgr, "token", "write")).Post("/", h.CreateAPIToken)
				r.With(rbac.RequirePermission(rbacMgr, "token", "delete")).Delete("/{id}", h.DeleteAPIToken)
			})

			// Audit Logs - with audit middleware.
			r.Route("/logs", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "audit", "read")).Get("/audit", h.ListAuditLogs)
				r.With(rbac.RequirePermission(rbacMgr, "audit", "read")).Get("/login", h.ListLoginHistory)
			})

			// DNS Zones.
			r.Route("/dns/zones", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/", handler.ListDNSZones)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/", handler.CreateDNSZone)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Post("/batch-delete", handler.BatchDeleteDNSZones)
				r.Route("/{id}", func(r chi.Router) {
					r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/", handler.GetDNSZone)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Put("/", handler.UpdateDNSZone)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "delete"), handler.RequireZonePermission("delete")).Delete("/", handler.DeleteDNSZone)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/import", handler.ImportZoneFile)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/export", handler.ExportZoneFile)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/sync", handler.SyncSecondaryZone)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("view")).Post("/clone", handler.CloneDNSZone)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/convert", handler.ConvertDNSZone)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/dnssec", handler.GetDNSSECStatus)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/dnssec/enable", handler.EnableDNSSEC)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/dnssec/disable", handler.DisableDNSSEC)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/dnssec/rotate", handler.RotateDNSSECKeys)
					// DNSSEC key lifecycle, DS export and NSEC3 params (Technitium parity).
					r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/dnssec/ds", handler.GetZoneDSRecords)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/dnssec/keys", handler.GenerateDNSSECKey)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/dnssec/keys/promote", handler.PromoteDNSSECStandbyKeys)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Put("/dnssec/keys/{keyId}", handler.ToggleDNSSECKey)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "delete"), handler.RequireZonePermission("delete")).Delete("/dnssec/keys/{keyId}", handler.DeleteDNSSECKey)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/dnssec/nsec3", handler.GetZoneNSEC3Params)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Put("/dnssec/nsec3", handler.SetZoneNSEC3Params)
					// Zone enable/disable + history + per-zone permissions (Technitium parity).
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/enable", handler.EnableDNSZone)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/disable", handler.DisableDNSZone)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/history", handler.GetZoneHistory)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/permissions", handler.GetZonePermissions)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Put("/permissions", handler.SetZonePermissions)
					r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/catalog/members", handler.GetCatalogMembers)
					// Zone transfer authorization (AXFR/IXFR TSIG + CIDR bindings).
					r.Route("/transfers", func(r chi.Router) {
						r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/", handler.ListZoneTransfers)
						r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/", handler.CreateZoneTransfer)
						r.With(rbac.RequirePermission(rbacMgr, "dns", "delete"), handler.RequireZonePermission("delete")).Delete("/{transferId}", handler.DeleteZoneTransfer)
					})
				})
			})

			// DNS Records.
			r.Route("/dns/zones/{zoneId}/records", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/", handler.ListDNSRecords)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Post("/", handler.CreateDNSRecord)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), handler.RequireZonePermission("view")).Get("/{id}", handler.GetDNSRecord)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), handler.RequireZonePermission("modify")).Put("/{id}", handler.UpdateDNSRecord)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete"), handler.RequireZonePermission("delete")).Delete("/{id}", handler.DeleteDNSRecord)
			})

			// TSIG keys (RFC 8945).
			r.Route("/dns/tsig/keys", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/", handler.ListTSIGKeysHandler)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/", handler.CreateTSIGKeyHandler)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/{id}", handler.DeleteTSIGKeyHandler)
			})

			// DNS Records batch operations.
			r.Route("/dns/records", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/batch", handler.BatchCreateRecords)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/batch", handler.BatchDeleteRecords)
			})

			// DNS Forwarders.
			r.Route("/dns/forwarders", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/", handler.ListDNSForwarders)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/", handler.CreateDNSForwarder)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Put("/{id}", handler.UpdateDNSForwarder)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/{id}", handler.DeleteDNSForwarder)
			})

			// DNS Conditional Forwarders.
			r.Route("/dns/conditional-forwarders", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/", handler.ListConditionalForwarders)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/", handler.CreateConditionalForwarder)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Put("/{id}", handler.UpdateConditionalForwarder)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/{id}", handler.DeleteConditionalForwarder)
			})

			// DNS Cache.
			r.Route("/dns/cache", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/", handler.GetDNSCacheStats)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/entries", handler.ListDNSCacheEntries)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/", handler.FlushDNSCache)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/{name}/{type}", handler.FlushDNSCacheEntry)
			})

			// DNS Client (debug query).
			r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Post("/dns/client", handler.ExecuteDNSQuery)

			// DNS Security - Block Lists.
			r.Route("/dns/security/blocklists", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/", handler.ListBlockLists)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/", handler.CreateBlockList)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Post("/flush", handler.FlushBlockLists)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/{id}", handler.GetBlockList)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Put("/{id}", handler.UpdateBlockList)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/{id}", handler.DeleteBlockList)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/{id}/refresh", handler.RefreshBlockList)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/{id}/rules", handler.ListBlockRules)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/{id}/rules", handler.AddBlockRule)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/{listId}/rules/{ruleId}", handler.DeleteBlockRule)
			})

			// DNS Security - Blocking master switch / temporary disable.
			r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/dns/security/blocking-status", handler.GetBlockingStatus)
			r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/dns/security/temporary-disable", handler.TemporaryDisableBlocking)

			// DNS Security - Allow Lists.
			r.Route("/dns/security/allowlists", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/", handler.ListAllowRules)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/", handler.AddAllowRule)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/import", handler.ImportAllowRules)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/export", handler.ExportAllowRules)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Post("/flush", handler.FlushAllowRules)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/{id}", handler.DeleteAllowRule)
			})

			// DNS Security - Client Policies.
			r.Route("/dns/security/policies", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/", handler.ListClientPolicies)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/", handler.CreateClientPolicy)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Put("/{id}", handler.UpdateClientPolicy)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "delete")).Delete("/{id}", handler.DeleteClientPolicy)
			})

			// DNS Query Logs (new API).
			r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/logs/dns", handler.ListDNSQueryLogs)
			r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/logs/dns/export", handler.ExportDNSQueryLogs)

			// DNS Encryption Listeners (DoT/DoH/DoQ). Implemented in
			// handler.configureListener; these are not 501 stubs.
			r.Route("/dns/listeners", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Put("/dot", handler.ConfigureDoT)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Put("/doh", handler.ConfigureDoH)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Put("/doq", handler.ConfigureDoQ)
			})

			// DHCP Scopes.
			r.Route("/dhcp/scopes", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/", handler.ListDHCPScopes)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write")).Post("/", handler.CreateDHCPScope)
				r.Route("/{id}", func(r chi.Router) {
					r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/", handler.GetDHCPScope)
					r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write")).Put("/", handler.UpdateDHCPScope)
					r.With(rbac.RequirePermission(rbacMgr, "dhcp", "delete")).Delete("/", handler.DeleteDHCPScope)
				})
			})

			r.With(rbac.RequirePermission(rbacMgr, "settings", "read"), rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/ddi/draft-impact", handler.DraftScopeImpacts)
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "read"), rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/ddi/branch-options", handler.BranchOptions)
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "read"), rbac.RequirePermission(rbacMgr, "dns", "read"), rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/ddi/branch-plan", handler.PreviewBranch)
			r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/dhcp/pool-incidents", handler.PoolIncidents)
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read"), rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/ddi/host-readiness", handler.HostReadiness)
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/ddi/imports/addresses", handler.MigrateCSV("addresses"))
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "write")).Post("/ddi/imports/reservations", handler.MigrateCSV("reservations"))
			r.With(rbac.RequirePermission(rbacMgr, "dns", "read"), rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/ddi/imports/records", handler.MigrateCSV("records"))
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/ipam/inventory-options", handler.InventoryOptions)
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/ddi/imports/assets", handler.MigrateCSV("assets"))
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/ddi/inventory", handler.ReconcileInventory)
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "ipam", "write"), rbac.RequirePermission(rbacMgr, "dhcp", "read")).Post("/ddi/inventory/reviews", handler.ReconcileInventory)
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/ipam/ipv6/prefixes", handler.IPv6PrefixPlan)
			r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/dhcp/v6/bindings", handler.IPv6Bindings)
			// DHCP Leases.
			r.Route("/dhcp/leases", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/", handler.ListDHCPLeases)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/{id}", handler.GetDHCPLease)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/{id}/reservation", handler.LeaseReservation)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "write")).Post("/{id}/reservation", handler.LeaseReservation)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "delete")).Delete("/{id}", handler.DeleteDHCPLease)
			})

			// DHCP Reservations.
			r.Route("/dhcp/reservations", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/", handler.ListDHCPReservations)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write")).Post("/", handler.CreateDHCPReservation)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/{id}", handler.GetDHCPReservation)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write")).Put("/{id}", handler.UpdateDHCPReservation)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "delete")).Delete("/{id}", handler.DeleteDHCPReservation)
			})

			// DHCP Options.
			r.Route("/dhcp/options", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/", handler.ListDHCPOptions)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write")).Post("/", handler.CreateDHCPOption)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write")).Put("/{id}", handler.UpdateDHCPOption)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "delete")).Delete("/{id}", handler.DeleteDHCPOption)
			})

			// DHCP HA Extension (501).
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/dhcp/ha", handler.GetDHCPHAConfig)

			// DHCP Logs.
			r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/logs/dhcp", handler.ListDHCPLogs)

			// Enterprise STATIC creation stays closed until tenant and writer authority exist.
			r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/ddi/tenants/{tenantId}/ipam/spaces/{spaceId}/allocations", handler.EnterpriseStaticAllocation)

			r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/ipam/retirement-audit", handler.ListIPAMRetirementAudit)

			// IPAM Spaces.
			r.Route("/ipam/spaces", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/", handler.ListIPAMSpaces)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/", handler.CreateIPAMSpace)
				r.Route("/{id}", func(r chi.Router) {
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/", handler.GetIPAMSpace)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Put("/", handler.UpdateIPAMSpace)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "delete")).Delete("/", handler.DeleteIPAMSpace)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/restore", handler.RestoreIPAMSpace)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "delete")).Post("/purge", handler.PurgeIPAMSpace)
				})
			})

			// IPAM Subnets.
			r.Route("/ipam/subnets", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/", handler.ListIPAMSubnets)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/", handler.CreateIPAMSubnet)
				r.Route("/{id}", func(r chi.Router) {
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/", handler.GetIPAMSubnet)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Put("/", handler.UpdateIPAMSubnet)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "delete")).Delete("/", handler.DeleteIPAMSubnet)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/restore", handler.RestoreIPAMSubnet)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "delete")).Post("/purge", handler.PurgeIPAMSubnet)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/stats", handler.GetIPAMSubnetStats)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/dependencies", handler.GetIPAMSubnetDependencies)
					// A preview of a write, so it needs the write permission:
					// a reader has nothing to do with it. The fingerprint it
					// returns is what the create call is checked against.
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/dhcp-scope-plan", handler.PlanDHCPScope)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/generate-dhcp-scope", handler.GenerateDHCPScope)
					r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/generate-reverse-zone", handler.GenerateReverseZone)
				})
			})

			// IPAM Addresses.
			r.Route("/ipam/addresses", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/", handler.ListIPAMAddresses)
				// Static segments before "/{id}" so the router does not treat
				// "view" as an address id.
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), handler.WithIPAMAddressViewPermissions(rbacMgr)).Get("/view", handler.GetIPAMAddressView)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "read"), handler.WithIPAMAddressViewPermissions(rbacMgr)).Get("/history", handler.IPAMAddressEvents)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/{id}", handler.GetIPAMAddress)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Put("/{id}", handler.UpdateIPAMAddress)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/{id}/transition", handler.TransitionIPAMAddress)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/{id}/dns-links", handler.GetIPAMAddressDNSLinks)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/allocate", handler.AllocateIP)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/release", handler.ReleaseIP)
			})

			// IPAM Import/Export.
			r.Route("/ipam", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/import", handler.ImportIPAMData)
				// The dry run reads and never writes, so `read` is enough. It
				// has to be registered before the bare /import path is not an
				// issue: chi matches whole segments, and these are two.
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Post("/import/preview", handler.PreviewIPAMImport)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/export", handler.ExportIPAMData)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/integrity", handler.GetIPAMIntegrity)
			})

			// Audit Logs (legacy route).
			r.Route("/audit-logs", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "audit", "read")).Get("/", h.ListAuditLogs)
			})

			// --- Phase 7: Dashboard, Backup, Settings, Tasks ---

			// Dashboard.
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/dashboard", handler.GetDashboard(rbacMgr))
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/dashboard/top", handler.GetDashboardTop)
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/stats", handler.GetStats)
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/stats/top", handler.GetTopStats)

			// Backup.
			r.Route("/backup", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/", handler.ListBackupsHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "write")).Post("/", handler.CreateBackupHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/{id}", handler.GetBackupHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "write")).Post("/{id}/restore", handler.RestoreBackupHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "write")).Delete("/{id}", handler.DeleteBackupHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/{id}/download", handler.DownloadBackupHandler)
			})

			// System Settings.
			r.Route("/settings", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/", handler.ListSettingsHandler)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Put("/", handler.UpdateSettingsHandler)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Put("/{key}", handler.UpdateSingleSettingHandler)
			})

			// Tasks.
			r.Route("/tasks", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/", handler.ListTasksHandler)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/{id}", handler.GetTaskHandler)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/{id}/cancel", handler.CancelTaskHandler)
			})

			// Configuration publishing: revision history, diff, rollback and
			// the release queue.
			//
			// Guarded by the settings permission rather than a new one: this
			// is a cross-domain administrative path (it can publish DNS, DHCP
			// and IPAM configuration at once), so it belongs with the other
			// system-wide operations instead of being reachable by every
			// domain writer.
			r.Route("/config", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/types", handler.ListConfigTypes)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/revisions", handler.ListConfigRevisions)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/revisions/{id}", handler.GetConfigRevision)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/diff", handler.DiffConfigRevisions)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/publish", handler.PublishConfigRevision)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/rollback", handler.RollbackConfigRevision)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/releases", handler.ListConfigReleases)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/releases/retry", handler.RetryConfigReleases)
			})

			// --- Phase 8: Extension Points (501 Not Implemented) ---

			// SSO.
			r.Route("/sso", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/", handler.GetSSOSettings)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Put("/", handler.UpdateSSOSettings)
			})

			// ADR-0013 read-only replication status for the console. The shared
			// replication secret is never returned. Author/standalone roles are
			// derived from configuration; follower health comes from the durable
			// apply watermark through the same handler the tests exercise.
			// ADR-0005 coordinator status: the role, term and epoch this node
			// believes. The drill and an operator both need this; reading it
			// from logs would make a role change a matter of log formatting.
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/cluster/coordinator",
				handler.CoordinatorStatusHandler(clusterCoordinator))

			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/cluster/config-replication",
				handler.ConfigReplicationStatusHandler(db.DB, handler.ConfigReplicationInfo{
					Enabled:         cfg.Cluster.ConfigReplication,
					IsAuthor:        cfg.Cluster.IsConfigAuthor(),
					Source:          cfg.Cluster.ConfigReplicationSource,
					IntervalSeconds: cfg.Cluster.ConfigReplicationInterval,
					NodeID:          cfg.Cluster.NodeName,
				}))

			// Licence status and installation. These two are on the licence
			// gate's exemption list on purpose: an expired installation has to
			// be able to see why it is expired and install a renewal through
			// the API, or the only remedy is editing files by hand.
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/system/license", handler.GetLicenseStatus)
			r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/system/license/install", handler.InstallLicense)

			// Cluster.
			r.Route("/cluster", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/", handler.GetClusterNodes)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/", handler.AddClusterNode)
			})

			// App Marketplace.
			r.Route("/apps", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/", handler.ListAppsHandler)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/{id}/install", handler.InstallAppHandler)
			})

			// Legacy system routes (backward compatibility).
			r.Route("/system/settings", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/", handler.ListSettingsHandler)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Put("/{key}", handler.UpdateSingleSettingHandler)
			})

			// Data-plane readiness detail: the level /ready reports, plus
			// which plane is degraded, why, and the numbers behind it. It is
			// the same permission as the other cross-domain system reads.
			r.Route("/system/dataplane", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/", handler.DataPlaneStatus)
			})

			r.Route("/system/backups", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/{id}/coverage", handler.BackupEvidence)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read"), rbac.RequirePermission(rbacMgr, "backup", "write")).Post("/{id}/rehearse", handler.BackupEvidence)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/", handler.ListBackupsHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "write")).Post("/", handler.CreateBackupHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "write")).Post("/{id}/restore", handler.RestoreBackupHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "write")).Delete("/{id}", handler.DeleteBackupHandler)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/{id}/download", handler.DownloadBackupHandler)
			})
		})
	})

	// API v2 routes.
	//
	// The v2 contract owns its own response shape: v1's {code,message,data,meta}
	// envelope is forbidden by the v2 schemas, so these handlers are separate
	// from the v1 ones rather than aliases. Authentication, the admin allowlist
	// and RBAC are shared: a different response shape is not a reason to weaken
	// who can reach the data.
	// The draft service owns the config_drafts tables and is read by the v2
	// config routes. It is built here from the control-plane database so the
	// handler never opens its own connection or keeps a second store.
	v2handler.SetDraftService(configdraft.New(db.DB))
	v2RevisionService := configver.NewService(db.DB)
	v2RevisionService.SetDraftCreator(configdraft.New(db.DB))
	// Every adapter the v2 surface can publish through must be registered here.
	// Without this the publish endpoint answered "no adapter registered for
	// resource type" for every resource: the whole publish path was dead while
	// the draft and validate endpoints worked, so nothing failed until an
	// operator tried to activate a change.
	if err := v2RevisionService.Register(configver.NewDHCPScopeAdapter()); err != nil {
		slog.Error("registering the DHCP scope publish adapter failed", "error", err)
	}
	if err := v2RevisionService.Register(configver.NewIPAMSubnetAdapter()); err != nil {
		slog.Error("registering the IPAM subnet publish adapter failed", "error", err)
	}
	// Display settings are governed too: PATCH /system/presentation is
	// draft-write, so the change only reaches the settings table through
	// validate and publish.
	// The settings manager is installed by the process into the system
	// container; the router does not construct it. Registering only when it is
	// present keeps a router built without one from claiming it can publish
	// settings it cannot reach.
	if handler.SystemServices != nil && handler.SystemServices.SettingsMgr != nil {
		if err := v2RevisionService.Register(
			configver.NewPresentationAdapter()); err != nil {
			slog.Error("registering the presentation publish adapter failed", "error", err)
		}
	}
	// The DNS adapters need a store that can reload synchronously: a revision is
	// only applied once the data plane answers from the new content.
	if handler.DNSServices != nil && handler.DNSServices.ZoneStore != nil {
		if err := v2RevisionService.Register(
			configver.NewDNSZoneAdapter(handler.DNSServices.ZoneStore)); err != nil {
			slog.Error("registering the DNS zone publish adapter failed", "error", err)
		}
		if err := v2RevisionService.Register(
			configver.NewDNSRecordsAdapter(handler.DNSServices.ZoneStore)); err != nil {
			slog.Error("registering the DNS records publish adapter failed", "error", err)
		}
	}
	v2handler.SetConfigverService(v2RevisionService)
	// The draft impact view must not invent data-plane counts. Install the
	// real lease store when this process owns one; otherwise the endpoint
	// answers 503 instead of claiming there are no leases.
	v2handler.SetImpactProvider(nil)
	if svc := handler.DHCPServices; svc != nil && !svc.LeasesAreReplica && svc.ActiveLeaseDB != nil {
		v2handler.SetImpactProvider(func() (v2handler.ImpactCounts, error) {
			var counts v2handler.ImpactCounts
			err := svc.ActiveLeaseDB.QueryRow(`SELECT
        (SELECT COUNT(*) FROM dhcp_leases WHERE status = 'active' AND `+leasepolicy.PossiblyLiveSQL+`),
				(SELECT COUNT(*) FROM resource_hold),
				(SELECT COUNT(*) FROM dhcp_leases WHERE status = 'conflict' AND `+leasepolicy.PossiblyLiveSQL+`)`).
				Scan(&counts.ActiveLeases, &counts.Held, &counts.Quarantined)
			return counts, err
		})
	}
	v2handler.SetSessionDeps(jwtMgr.CSRFKey(), sessMgr)
	v2handler.SetAuthDeps(v2handler.AuthDeps{LocalAllowed: h.LocalAllowed,
		DB: db.DB, CSRFKey: jwtMgr.CSRFKey(), Sessions: sessMgr,
		TOTP:       auth.NewTOTPManager(db.DB, "GoDDI", cfg.Security.EncryptionKey),
		AuditLogin: auditMgr.LogLogin,
		RateLimit: auth.NewRateLimiter(db.DB, cfg.Security.LoginRateLimit,
			time.Duration(cfg.Security.LoginRateWindow)*time.Second),
	})
	// The status endpoint reports the same enforcement decision the router
	// uses to gate writes. A node with no verifiable licence has no bound
	// nodes to report, so boundNodes is zero rather than an invented count.
	v2handler.SetLicenseInfo(v2handler.LicenseInfo{
		Status: string(licenseDecision(cfg).Status), BoundNodes: 0,
	})

	// Preauth auth routes deliberately live on a separate top-level mux: there
	// is no subject yet, so they must not run Authentication or CSRF middleware.
	// chi does not allow defining routes before middleware on the same mux.
	r.Route("/api/v2/auth", func(r chi.Router) {
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if id := chimw.GetReqID(req.Context()); id != "" {
					w.Header().Set("X-Request-Id", id)
				}
				next.ServeHTTP(w, req)
			})
		})
		// Auth POSTs are mutations and must leave an audit row. Preflight is a
		// read, so it is covered by the read-audit middleware instead.
		r.Use(audit.AuditMiddleware(auditMgr))
		r.Use(audit.ReadAuditMiddleware(auditMgr))
		r.Get("/preflight", v2handler.Preflight)
		r.Post("/login", v2handler.Login)
		r.Post("/mfa/enroll", v2handler.MfaEnroll)
		r.Post("/mfa/confirm", v2handler.MfaConfirm)
		r.Post("/mfa/verify", v2handler.MfaVerify)
		// Reauth and logout need a real subject and session, so they run the
		// same Authentication and CSRF middleware as the rest of the API.
		r.Group(func(r chi.Router) {
			r.Use(middleware.Authentication(jwtMgr, sessMgr, tokenMgr, db.DB), h.CurrentAuthority)
			r.Use(middleware.CSRFProtection(cfg))
			r.Use(audit.ReadAuditMiddleware(auditMgr))
			r.Get("/session", v2handler.GetAuthSession)
			r.Post("/reauth", v2handler.Reauth)
			r.Post("/logout", v2handler.Logout)
		})
	})

	r.Route("/api/v2", func(r chi.Router) {
		// chi's RequestID middleware puts the id in the request context. Copy
		// it to the response so every v2 Problem can carry it in its body and
		// clients can match a refusal to the server's access log.
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if id := chimw.GetReqID(req.Context()); id != "" {
					w.Header().Set("X-Request-Id", id)
				}
				next.ServeHTTP(w, req)
			})
		})
		r.Use(handler.EnterpriseStaticProblems)
		r.Use(middleware.AdminAllowList(cfg.Security.AdminAllowCIDRs))
		r.Group(func(r chi.Router) {
			r.Use(middleware.Authentication(jwtMgr, sessMgr, tokenMgr, db.DB), h.CurrentAuthority)
			r.Use(middleware.CSRFProtection(cfg))
			r.Use(audit.AuditMiddleware(auditMgr))
			r.Use(audit.ReadAuditMiddleware(auditMgr))

			r.Route("/dns", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftMutation).Post("/zones/import", v2handler.ImportDNSZones)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftMutation).Post("/zones/import-preview", v2handler.PreviewDNSZones)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftMutation).Post("/zones", v2handler.CreateDNSZone)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/zones", v2handler.ListZones)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/zones/{id}", v2handler.GetZone)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftMutation).Post("/records", v2handler.CreateDNSRecord)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftMutation).Patch("/resolver", v2handler.PatchDNSResolver)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftMutation).Patch("/records/{id}", v2handler.PatchDNSRecord)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftCAS).Delete("/records/{id}", v2handler.DeleteDNSRecord)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftMutation).Patch("/zones/{id}", v2handler.PatchDNSZone)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftCAS).Delete("/zones/{id}", v2handler.DeleteDNSZone)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/records", v2handler.ListRecords)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/records/{id}", v2handler.GetRecord)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftMutation).Post("/forwarders", v2handler.CreateDNSForwarder)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/forwarders", v2handler.ListForwarders)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/forwarders/{id}", v2handler.GetForwarder)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftMutation).Patch("/forwarders/{id}", v2handler.PatchDNSForwarder)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftCAS).Delete("/forwarders/{id}", v2handler.DeleteDNSForwarder)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/views", v2handler.ListDNSViews)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/views/{id}", v2handler.GetDNSView)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftMutation).Patch("/views/{id}", v2handler.PatchDNSView)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftCAS).Delete("/views/{id}", v2handler.DeleteDNSView)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftMutation).Post("/policies", v2handler.CreateDNSPolicy)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"),
					v2contract.DraftMutation).Post("/views", v2handler.CreateDNSView)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/policies", v2handler.ListDNSPolicies)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/policies/{id}", v2handler.GetDNSPolicy)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftMutation).Patch("/policies/{id}", v2handler.PatchDNSPolicy)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write"), v2contract.DraftCAS).Delete("/policies/{id}", v2handler.DeleteDNSPolicy)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/query-logs", v2handler.ListQueryLogs)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/cache/flush", v2handler.FlushDNSCache)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "write")).Post("/diagnose", v2handler.DiagnoseDNS)
				r.With(rbac.RequirePermission(rbacMgr, "dns", "read")).Get("/resolver", v2handler.GetResolver)
			})
			r.Route("/dhcp", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"),
					v2contract.DraftMutation).Post("/options", v2handler.CreateDHCPOption)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"),
					v2contract.DraftMutation).Post("/reservations", v2handler.CreateDHCPReservation)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write")).Post("/diagnose", v2handler.DiagnoseDHCP)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/classes", v2handler.ListDHCPClasses)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/classes/{id}", v2handler.GetDHCPClass)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"),
					v2contract.DraftMutation).Post("/classes", v2handler.CreateDHCPClass)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"),
					v2contract.DraftMutation).Patch("/classes/{id}", v2handler.PatchDHCPClass)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"),
					v2contract.DraftMutation).Delete("/classes/{id}", v2handler.DeleteDHCPClass)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/leases", v2handler.ListDHCPLeases)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/leases/{id}", v2handler.GetDHCPLease)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write")).Post("/leases/{id}/release-request",
					v2handler.RequestLeaseRelease)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/options", v2handler.ListDHCPOptions)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/options/{id}", v2handler.GetDHCPOption)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"), v2contract.DraftMutation).Patch("/options/{id}", v2handler.PatchDHCPOption)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"), v2contract.DraftCAS).Delete("/options/{id}", v2handler.DeleteDHCPOption)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/pools", v2handler.ListDHCPPools)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/pools/{id}", v2handler.GetDHCPPool)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"),
					v2contract.DraftMutation).Post("/scopes", v2handler.CreateDHCPScope)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"),
					v2contract.DraftMutation).Post("/pools", v2handler.CreateDHCPPool)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/scopes", v2handler.ListDHCPScopes)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/scopes/{id}", v2handler.GetDHCPScope)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"), v2contract.DraftMutation).Patch("/scopes/{id}", v2handler.PatchDHCPScope)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"), v2contract.DraftCAS).Delete("/scopes/{id}", v2handler.DeleteDHCPScope)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"), v2contract.DraftMutation).Patch("/pools/{id}", v2handler.PatchDHCPPool)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"), v2contract.DraftCAS).Delete("/pools/{id}", v2handler.DeleteDHCPPool)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/reservations", v2handler.ListReservations)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "read")).Get("/reservations/{id}", v2handler.GetReservation)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"), v2contract.DraftMutation).Patch("/reservations/{id}", v2handler.PatchDHCPReservation)
				r.With(rbac.RequirePermission(rbacMgr, "dhcp", "write"), v2contract.DraftCAS).Delete("/reservations/{id}", v2handler.DeleteDHCPReservation)
			})
			r.Route("/ipam", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/addresses", v2handler.ListIPAMAddresses)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/addresses/{id}", v2handler.GetIPAMAddress)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"), v2contract.DraftMutation).Patch("/addresses/{id}", v2handler.PatchIPAMAddress)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"), v2contract.DraftCAS).Delete("/addresses/{id}", v2handler.DeleteIPAMAddress)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"), v2contract.DraftMutation).Post("/addresses", v2handler.CreateIPAMAddress)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Post("/import", v2handler.ImportIPAM)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Post("/import-preview", v2handler.PreviewIPAM)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Post("/subnets", v2handler.CreateIPAMSubnet)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/assets", v2handler.ListIPAMAssets)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/assets/{id}", v2handler.GetIPAMAsset)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/assets", v2handler.CreateIPAMAsset)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Patch("/assets/{id}", v2handler.PatchIPAMAsset)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write")).Delete("/assets/{id}", v2handler.DeleteIPAMAsset)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/vlans", v2handler.ListIPAMVlans)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/vlans/{id}", v2handler.GetIPAMVlan)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Post("/vlans", v2handler.CreateIPAMVlan)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Patch("/vlans/{id}", v2handler.PatchIPAMVlan)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Delete("/vlans/{id}", v2handler.DeleteIPAMVlan)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/sites", v2handler.ListIPAMSites)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/sites/{id}", v2handler.GetIPAMSite)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Post("/sites", v2handler.CreateIPAMSite)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Patch("/sites/{id}", v2handler.PatchIPAMSite)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Delete("/sites/{id}", v2handler.DeleteIPAMSite)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/spaces", v2handler.ListIPAMSpaces)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/spaces/{id}", v2handler.GetIPAMSpace)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Post("/spaces", v2handler.CreateIPAMSpace)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Patch("/spaces/{id}", v2handler.PatchIPAMSpace)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Delete("/spaces/{id}", v2handler.DeleteIPAMSpace)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/subnets", v2handler.ListSubnets)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/subnets/{id}", v2handler.GetSubnet)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"),
					v2contract.DraftMutation).Post("/subnets/{id}/ddi-draft", v2handler.CreateIPAMSubnetDDIDraft)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"), v2contract.DraftMutation).Patch("/subnets/{id}", v2handler.PatchIPAMSubnet)
				r.With(rbac.RequirePermission(rbacMgr, "ipam", "write"), v2contract.DraftCAS).Delete("/subnets/{id}", v2handler.DeleteIPAMSubnet)
			})
			var controlLicense func(http.Handler) http.Handler
			if cfg.License.Enabled() {
				controlLicense = middleware.LicenseGate(licenseDecision(cfg))
			}
			controlRoute := func(permission func(http.Handler) http.Handler) chi.Router {
				chain := r.With(permission, v2handler.RecentMFA(db.DB, 5*time.Minute))
				chain = chain.With(middleware.ConfigAuthor(cfg.Cluster.IsConfigAuthor(), cfg.Cluster.NodeName))
				if controlLicense != nil {
					chain = chain.With(controlLicense)
				}
				return chain
			}
			controlRoute(rbac.RequirePermission(rbacMgr, "ipam", "write")).Post("/ipam/discovery", v2handler.ControlOperation("ipam/discovery", "spaceId cidr", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/cluster/pair-prepare", v2handler.ControlOperation("cluster/pair-prepare", "peerAddress fingerprint", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/cluster/pair-execute", v2handler.ControlOperation("cluster/pair-execute", "challengeId proof", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/cluster/takeover-prepare", v2handler.ControlOperation("cluster/takeover-prepare", "expectedEpoch reason", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/cluster/takeover-execute", v2handler.ControlOperation("cluster/takeover-execute", "challengeId diagnosisHash expectedEpoch fenceEvidenceId confirmation", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/cluster/recovery-prepare", v2handler.ControlOperation("cluster/recovery-prepare", "expectedEpoch reason", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/cluster/recovery-execute", v2handler.ControlOperation("cluster/recovery-execute", "challengeId diagnosisHash expectedEpoch fenceEvidenceId confirmation", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "backup", "write")).Post("/system/restore-prepare", v2handler.ControlOperation("system/restore-prepare", "backupId manifestHash", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "backup", "write")).Post("/system/restore-execute", v2handler.ControlOperation("system/restore-execute", "challengeId manifestHash confirmation", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/license/install", v2handler.ControlOperation("license/install", "signedLicense", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/system/upgrade-prepare", v2handler.ControlOperation("system/upgrade-prepare", "packageId sha256", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/system/upgrade-execute", v2handler.ControlOperation("system/upgrade-execute", "challengeId sha256 confirmation", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/system/notification-test", v2handler.ControlOperation("system/notification-test", "routeId", cfg.ClusterCoord.Enabled, clusterCoordinator))
			controlRoute(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/cluster/fence-evidence", v2handler.ControlOperation("cluster/fence-evidence", "expectedEpoch nodeId kind artifactRef", cfg.ClusterCoord.Enabled, clusterCoordinator))
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/license/status", v2handler.GetLicenseStatus)
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/overview", v2handler.GetOverview)
			r.Route("/security", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "user", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Post("/users", v2handler.CreateSecurityUser)
				r.With(rbac.RequirePermission(rbacMgr, "user", "read")).Get("/users", v2handler.ListSecurityUsers)
				r.With(rbac.RequirePermission(rbacMgr, "user", "read")).Get("/users/{id}", v2handler.GetSecurityUser)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Patch("/users/{id}", v2handler.PatchSecurityUser)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Delete("/users/{id}", v2handler.DeleteSecurityUser)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Post("/users/{id}/provision", v2handler.ProvisionSecurityUser)
				r.With(rbac.RequirePermission(rbacMgr, "role", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Post("/roles", v2handler.CreateSecurityRole)
				r.With(rbac.RequirePermission(rbacMgr, "role", "read")).Get("/roles", v2handler.ListSecurityRoles)
				r.With(rbac.RequirePermission(rbacMgr, "role", "read")).Get("/roles/{id}", v2handler.GetSecurityRole)
				r.With(rbac.RequirePermission(rbacMgr, "role", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Patch("/roles/{id}", v2handler.PatchSecurityRole)
				r.With(rbac.RequirePermission(rbacMgr, "role", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Delete("/roles/{id}", v2handler.DeleteSecurityRole)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Post("/tokens", v2handler.CreateSecurityToken)
				r.With(rbac.RequirePermission(rbacMgr, "user", "write"),
					v2handler.RecentMFA(db.DB, 5*time.Minute)).Delete("/tokens/{id}", v2handler.DeleteSecurityToken)
				r.With(rbac.RequirePermission(rbacMgr, "user", "read")).Get("/tokens", v2handler.ListTokens)
			})
			r.Route("/cluster", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/diagnostics", v2handler.DiagnoseCluster)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/nodes", v2handler.GetClusterNodes)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/nodes/{id}", v2handler.GetClusterNode)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/status", v2handler.GetClusterStatus)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/replication-status", v2handler.GetClusterReplication)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/risk-ranges", v2handler.GetClusterRiskRanges)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/fence-evidence/{id}", v2handler.GetClusterFenceEvidence)
			})
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/audit/events", v2handler.ListAuditEvents)
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/audit/events/{id}", v2handler.GetAuditEvent)
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/jobs", v2handler.ListJobs)
			r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/jobs/{id}", v2handler.GetJob)
			r.Route("/system", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/presentation", v2handler.GetPresentation)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/time-zones", v2handler.GetTimeZoneCatalog)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/artifacts", v2handler.CreateArtifact)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/artifacts/{id}", v2handler.GetArtifact)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/artifacts/{id}/content", v2handler.GetArtifactContent)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/diagnostics", v2handler.DiagnoseSystem)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write"),
					v2contract.DraftMutation).Patch("/presentation", v2handler.PatchPresentation)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/notification-routes", v2handler.ListNotificationRoutes)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/notification-routes/{id}", v2handler.GetNotificationRoute)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/notification-routes", v2handler.CreateNotificationRoute)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Patch("/notification-routes/{id}", v2handler.PatchNotificationRoute)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Delete("/notification-routes/{id}", v2handler.DeleteNotificationRoute)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/backups", v2handler.ListBackups)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "write")).Post("/backups", v2handler.CreateBackup)
				r.With(rbac.RequirePermission(rbacMgr, "backup", "read")).Get("/backups/{id}", v2handler.GetBackup)
			})
			r.Route("/config", func(r chi.Router) {
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/validate", v2handler.ValidateDraft)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/rollback", v2handler.RollbackConfig)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/publish", v2handler.PublishDraft)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Post("/drafts", v2handler.CreateDraft)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/drafts", v2handler.ListDrafts)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "read"), rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/drafts/{id}/impact", v2handler.GetConfigDraftImpact)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/drafts/{id}", v2handler.GetDraft)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "write")).Delete("/drafts/{id}", v2handler.DeleteDraft)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read"), rbac.RequirePermission(rbacMgr, "dhcp", "read"), rbac.RequirePermission(rbacMgr, "ipam", "read")).Get("/revisions/{id}/impact", v2handler.GetConfigRevisionImpact)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/revisions", v2handler.ListRevisions)
				r.With(rbac.RequirePermission(rbacMgr, "settings", "read")).Get("/revisions/{id}", v2handler.GetRevision)
			})
		})
	})

	// Static frontend assets (catch-all). Registered after the API routes
	// so any /api/*, /health, /metrics, etc. requests are dispatched by
	// their dedicated handlers. The static handler falls back to
	// index.html for SPA routes (e.g. /login, /dashboard) and serves
	// files from ./web/dist (or the equivalent install path) directly.
	staticHandler := newStaticHandler()
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		// Unknown API routes must return a JSON 404 — falling through to the
		// SPA would answer "200 OK text/html" and silently break API clients.
		if strings.HasPrefix(req.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"message":"接口不存在"}`))
			return
		}
		staticHandler.ServeHTTP(w, req)
	})

	return r
}

// securityHeaders sets baseline HTTP security headers on every response.
//
// HSTS is emitted only when this process terminates TLS itself (server.tls.enabled);
// behind a TLS-terminating reverse proxy the proxy owns HSTS and sending it
// from the app would advertise HTTPS for plaintext responses.
func securityHeaders(tlsEnabled bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			// Prevent browsers from MIME-sniffing API/SPA responses.
			h.Set("X-Content-Type-Options", "nosniff")
			// Never render the management UI inside a frame; mitigates
			// clickjacking against the admin console.
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			// Isolate the admin console from other origins' side channels.
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			h.Set("Cross-Origin-Resource-Policy", "same-origin")
			if tlsEnabled {
				// Two years, preload-eligible; subdomains included because a
				// compromised sibling host must not be able to cookie-scope in.
				h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
			}
			next.ServeHTTP(w, r)
		})
	}
}

// licenseDecision reads the installed licence and returns the enforcement
// decision for this process.
//
// A missing licence file is "unlicensed", not an error: a fresh installation has
// not been given a key yet, and refusing to start would make the product
// uninstallable. A licence that fails verification is reported as invalid, which
// blocks writes without pretending the file is absent.
func licenseDecision(cfg *config.Config) license.Decision {
	verifier, err := license.NewVerifier(cfg.License.PublicKeyBytes())
	if err != nil {
		// Validate already refused a malformed key at startup; reaching here
		// means the configuration changed under us. Fail closed on writes.
		return license.Enforce(license.StatusInvalid)
	}
	path := cfg.License.File
	if path == "" {
		path = config.DefaultLicenseFile
	}
	document, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return license.Enforce(license.StatusUnlicensed)
		}
		return license.Enforce(license.StatusInvalid)
	}
	claims, err := verifier.Verify(document)
	if err != nil {
		return license.Enforce(license.StatusInvalid)
	}
	return license.Enforce(verifier.Evaluate(claims))
}
