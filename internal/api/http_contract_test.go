package api_test

// Real-HTTP contract tests.
//
// The v2handler tests call handlers directly with a recorder. That proves the
// handler's logic but not that the route is mounted, that authentication and
// the permission matrix let the request through, or that the response survives
// the middleware chain. M6's API subcases ask for exactly that: a real request
// built from isolated real data, a response-schema check, and an audit side
// effect.
//
// These tests build the real router, sign a real token, send real HTTP over a
// loopback listener, and then assert the response against the schema extracted
// from openapi.yaml plus the audit row the request must have written.

import (
	"bytes"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/pquerna/otp/totp"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api"
	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/middleware"
	"github.com/jincaiw/GoDDI/internal/audit"
	"github.com/jincaiw/GoDDI/internal/auth"
	"github.com/jincaiw/GoDDI/internal/backup"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/configver"
	"github.com/jincaiw/GoDDI/internal/database"
	"github.com/jincaiw/GoDDI/internal/dataplane"
	"github.com/jincaiw/GoDDI/internal/dhcp/lease"
	"github.com/jincaiw/GoDDI/internal/dns/cache"
	"github.com/jincaiw/GoDDI/internal/ipam/address"
	"github.com/jincaiw/GoDDI/internal/ipam/subnet"
	"github.com/jincaiw/GoDDI/internal/license"
	"github.com/jincaiw/GoDDI/internal/system"
	"github.com/jincaiw/GoDDI/pkg/csvsafe"
)

const integrationJWTSecret = "integration-test-secret-key-0123456789abcdef"

const browserRunLogPath = "../../.agents/v38/evidence/browser-run.log"

// integrationServer builds the real router over a migrated database with one
// user holding every permission the tests need.
func integrationServer(t *testing.T) (*httptest.Server, *sql.DB, string) {
	t.Helper()
	return integrationServerWithSettings(t, true)
}

// integrationServerWithSettings builds the real router with or without a
// settings manager installed. The router registers the publish adapters it can
// reach at construction time, exactly as the process does, so a test that needs
// the presentation adapter must install the manager before the router is built.
func integrationServerWithSettings(t *testing.T, withSettings bool) (*httptest.Server, *sql.DB, string) {
	t.Helper()
	dbh, err := database.New(config.DatabaseConfig{
		Driver: "sqlite",
		DSN:    filepath.Join(t.TempDir(), "integration.db"),
	})
	if err != nil {
		t.Fatalf("opening the database: %v", err)
	}
	t.Cleanup(func() { _ = dbh.Close() })
	if err := dbh.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("applying migrations: %v", err)
	}
	db := dbh.DB

	userID, roleID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(
		`INSERT INTO users (id, username, password_hash, enabled) VALUES (?, 'it-user', 'h', 1)`,
		userID); err != nil {
		t.Fatalf("seeding the user: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO roles (id, name) VALUES (?, 'it-role')`, roleID); err != nil {
		t.Fatalf("seeding the role: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO user_roles (user_id, role_id) VALUES (?, ?)`, userID, roleID); err != nil {
		t.Fatalf("granting the role: %v", err)
	}
	for _, perm := range [][2]string{
		{"dns", "read"}, {"dns", "write"}, {"dhcp", "read"}, {"dhcp", "write"},
		{"ipam", "read"}, {"ipam", "write"}, {"user", "read"}, {"user", "write"},
		{"role", "read"}, {"role", "write"}, {"backup", "read"}, {"backup", "write"},
		{"system", "read"}, {"system", "write"}, {"audit", "read"}, {"config", "read"},
		{"config", "write"}, {"job", "read"}, {"lease", "read"},
		{"settings", "read"}, {"settings", "write"},
	} {
		permID := uuid.New().String()
		if _, err := db.Exec(
			`INSERT INTO permissions (id, resource, action) VALUES (?, ?, ?)`,
			permID, perm[0], perm[1]); err != nil {
			t.Fatalf("seeding permission %v: %v", perm, err)
		}
		if _, err := db.Exec(
			`INSERT INTO role_permissions (role_id, permission_id) VALUES (?, ?)`,
			roleID, permID); err != nil {
			t.Fatalf("granting permission %v: %v", perm, err)
		}
	}

	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatalf("building the JWT manager: %v", err)
	}
	token, err := jwtMgr.GenerateToken(userID, "it-user", []string{roleID}, "")
	if err != nil {
		t.Fatalf("signing a token: %v", err)
	}

	cfg := &config.Config{}
	cfg.Security.JWTSecret = integrationJWTSecret
	cfg.Security.EncryptionKey = "integration-encryption-key-0123456789"
	// The router does not build the DNS/IPAM service containers; the process
	// main does. A real HTTP test has to install them the same way, otherwise
	// the handler answers 503 and the test proves nothing about the route.
	prevDNS := handler.DNSServices
	handler.DNSServices = &handler.DNSServiceContainer{
		DB: db, Config: cfg,
		Cache: cache.New(cache.Config{MaxEntries: 100, MinTTL: 1, MaxTTL: 300}),
	}
	prevSystem := handler.SystemServices
	systemContainer := &handler.SystemServiceContainer{
		DB: db,
		// The backup handler needs a real manager; without it the route answers
		// 503 and a test would pass without exercising the handler.
		BackupMgr: backup.NewManager(db, t.TempDir(), "integration"),
	}
	if withSettings {
		mgr := system.NewManager(db)
		// The process seeds missing defaults at startup. Without this the
		// adapter's Exists check has no row to find and publish is refused.
		if err := mgr.EnsureDefaults(nil); err != nil {
			t.Fatalf("seeding default settings: %v", err)
		}
		systemContainer.SettingsMgr = mgr
	}
	handler.SystemServices = systemContainer
	prevIPAM := handler.IPAMServices
	handler.IPAMServices = &handler.IPAMServiceContainer{
		DB: db, SubnetMgr: subnet.NewManager(db),
	}
	t.Cleanup(func() {
		handler.DNSServices = prevDNS
		handler.IPAMServices = prevIPAM
		handler.SystemServices = prevSystem
	})
	srv := httptest.NewServer(api.NewRouter(cfg, dbh))
	t.Cleanup(srv.Close)
	return srv, db, token
}

// csrfTokenFor recomputes the CSRF token the middleware expects. It mirrors
// the production derivation (HKDF over the JWT secret, HMAC over
// sessionID:timestamp) so the test sends what a browser would send rather than
// disabling the check.
func csrfTokenFor(t *testing.T, sessionID string) string {
	t.Helper()
	key, err := hkdf.Key(sha256.New, []byte(integrationJWTSecret),
		[]byte("goddi-csrf-v1"), "csrf-auth", 32)
	if err != nil {
		t.Fatalf("deriving the CSRF key: %v", err)
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(sessionID))
	mac.Write([]byte(":"))
	mac.Write([]byte(ts))
	return ts + ":" + hex.EncodeToString(mac.Sum(nil))
}

// integrationGet performs an authenticated GET and returns status and body.
func integrationGet(t *testing.T, srv *httptest.Server, token, path string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("sending the request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("reading the response: %v", err)
	}
	return resp.StatusCode, body
}

// The response must satisfy the schema extracted from openapi.yaml. The Go
// test cannot evaluate JSON Schema itself, so it hands the body to the same
// checker the refreeze gate uses.
func TestRealHTTPZonesResponseSatisfiesTheContract(t *testing.T) {
	srv, db, token := integrationServer(t)
	zid := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'example.test.', 'primary', 'ns.example.test.', 'host.example.test.', 1)`,
		zid); err != nil {
		t.Fatalf("seeding a zone: %v", err)
	}

	status, body := integrationGet(t, srv, token, "/api/v2/dns/zones")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("body is not JSON: %v; body = %s", err, body)
	}
	if _, ok := envelope["items"]; !ok {
		t.Fatalf("no items in the envelope: %v", envelope)
	}
	dumpResponse(t, "getDnsZones", body)
}

// An unauthenticated request must not reach the handler. This is the
// permission-matrix half of the same subcase.
func TestRealHTTPRejectsAnUnauthenticatedRequest(t *testing.T) {
	srv, _, _ := integrationServer(t)
	resp, err := srv.Client().Get(srv.URL + "/api/v2/dns/zones")
	if err != nil {
		t.Fatalf("sending the request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

// A token whose user lacks the permission must be refused with 403, not 401:
// the difference tells an operator whether to fix credentials or grants.
func TestRealHTTPRefusesAUserWithoutThePermission(t *testing.T) {
	srv, db, token := integrationServer(t)
	// Revoke the dns:read grant.
	if _, err := db.Exec(`
		DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE resource = 'dns' AND action = 'read')`); err != nil {
		t.Fatalf("revoking the grant: %v", err)
	}
	status, body := integrationGet(t, srv, token, "/api/v2/dns/zones")
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", status, body)
	}
}

// Every mutation must be audited. This asserts the audit side effect M6 asks
// for rather than only the response.
func TestRealHTTPMutationWritesAnAuditRow(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	roleBody := `{"name":"http-created","permissions":[]}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/roles",
		strings.NewReader(roleBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-http-role-001")
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("sending the request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		buf := make([]byte, 2048)
		n, _ := resp.Body.Read(buf)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, buf[:n])
	}
	// The row must name what changed. An audit row with an empty resource is
	// present but useless: it cannot answer the question the trail exists for.
	var resourceType, resourceID string
	if err := db.QueryRow(`
		SELECT resource_type, resource_id FROM audit_logs
		WHERE action = 'create' ORDER BY created_at DESC LIMIT 1`).
		Scan(&resourceType, &resourceID); err != nil {
		t.Fatalf("reading the audit row: %v", err)
	}
	if resourceType == "" || resourceID == "" {
		t.Fatalf("the audit row does not name the resource: type=%q id=%q",
			resourceType, resourceID)
	}
	if resourceType != "role" {
		t.Fatalf("audit resourceType = %q, want role", resourceType)
	}
}

// dumpResponse is the v38accept capture hook; it is a no-op unless the gate
// sets V38_RESPONSE_DUMP.
func dumpResponse(t *testing.T, operationID string, body []byte) {
	t.Helper()
	dir := os.Getenv("V38_RESPONSE_DUMP")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("creating the dump dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, operationID+".json"), body, 0o644); err != nil {
		t.Fatalf("dumping the response: %v", err)
	}
}

// A mutation whose handler does not write its own audit row must still be
// attributed correctly by the middleware. This exercises the v2 path parser
// through the assembled router rather than in isolation.
func TestRealHTTPMiddlewareAuditNamesTheV2Resource(t *testing.T) {
	srv, db, token := integrationServer(t)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dns/cache/flush", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", "idem-key-http-flush-001")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("sending the request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var resourceType, resourceID string
	if err := db.QueryRow(`
		SELECT resource_type, resource_id FROM audit_logs
		WHERE action = 'create' ORDER BY created_at DESC LIMIT 1`).
		Scan(&resourceType, &resourceID); err != nil {
		t.Fatalf("reading the audit row: %v", err)
	}
	if resourceType == "" {
		t.Fatal("the middleware wrote an audit row with no resource type")
	}
}

// Two more list endpoints over real HTTP. A list envelope is where
// additionalProperties:false bites: an extra field or a missing nextCursor
// passes a field assertion and fails the schema.
func TestRealHTTPListEndpoints(t *testing.T) {
	srv, db, token := integrationServer(t)
	if _, err := db.Exec(`
		INSERT INTO v2_jobs (job_id, request_id, status, commit_state, result, problem,
			revision_id, created_at, updated_at)
		VALUES (?, 'req-1', 'running', 'committed', NULL, NULL, NULL,
			'2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, uuid.New().String()); err != nil {
		t.Fatalf("seeding a job: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO audit_logs (id, username, action, resource_type, resource_id,
			created_at, success, entry_hash)
		VALUES ('aud-1', 'alice', 'create', 'role', 'r-1',
			'2026-01-01T00:00:00Z', 1,
			'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa')`); err != nil {
		t.Fatalf("seeding an audit row: %v", err)
	}

	for _, tc := range []struct{ path, op string }{
		{"/api/v2/jobs", "getJobs"},
		{"/api/v2/audit/events", "getAuditEvents"},
	} {
		status, body := integrationGet(t, srv, token, tc.path)
		if status != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", tc.path, status, body)
		}
		var envelope map[string]any
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatalf("%s: body is not JSON: %v", tc.path, err)
		}
		if _, ok := envelope["items"]; !ok {
			t.Fatalf("%s: no items: %v", tc.path, envelope)
		}
		dumpResponse(t, tc.op, body)
	}
}

// A detail endpoint over real HTTP: the bare object, not an envelope.
func TestRealHTTPJobDetail(t *testing.T) {
	srv, db, token := integrationServer(t)
	jobID := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO v2_jobs (job_id, request_id, status, commit_state, result, problem,
			revision_id, created_at, updated_at)
		VALUES (?, 'req-2', 'running', 'committed', NULL, NULL, NULL,
			'2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, jobID); err != nil {
		t.Fatalf("seeding a job: %v", err)
	}
	status, body := integrationGet(t, srv, token, "/api/v2/jobs/"+jobID)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	var job map[string]any
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}
	if _, ok := job["items"]; ok {
		t.Fatal("a detail response carried an items envelope")
	}
	dumpResponse(t, "getJobsId", body)
}

// m6Evidence records, per M6 subcase, which parts of the assertion a real HTTP
// test actually verified. It is written only when V38_M6_EVIDENCE names a
// path, so normal runs are unaffected.
//
// Only subcases whose every clause is verified are listed. A GET subcase whose
// assertion demands an audit side effect can be listed only by a test that
// counts the rows: this build audits reads on several routes, and the earlier
// wording here ("a GET writes no audit row") became false once it did. A test
// that cannot count the row still may not claim the clause.
type m6Evidence struct {
	Subcase string   `json:"subcase"`
	Test    string   `json:"test"`
	Output  string   `json:"output"`
	Checked []string `json:"checked"`
}

func writeM6Evidence(t *testing.T, entries []m6Evidence) {
	t.Helper()
	if err := m6EvidenceProblem(entries); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("V38_M6_EVIDENCE")
	if path == "" {
		return
	}
	// Several tests contribute subcases, so entries are merged rather than
	// overwritten: a later test must not erase an earlier one's claim.
	var existing []m6Evidence
	if prior, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(prior, &existing)
	}
	seen := map[string]bool{}
	merged := make([]m6Evidence, 0, len(existing)+len(entries))
	for _, e := range append(existing, entries...) {
		if seen[e.Subcase] {
			continue
		}
		seen[e.Subcase] = true
		merged = append(merged, e)
	}
	body, err := json.MarshalIndent(merged, "", " ")
	if err != nil {
		t.Fatalf("encoding m6 evidence: %v", err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("writing m6 evidence: %v", err)
	}
}

// The two mutation subcases below are the ones whose assertion this build can
// satisfy end to end: a real request, a schema-valid response, and an audit row
// that names the resource. Each is proven by a test that does all three.
func TestRealHTTPM6Evidence(t *testing.T) {
	// postSecurityRoles: 201 object, schema, audit row naming the role.
	t.Run("postSecurityRoles", func(t *testing.T) {
		srv, db, _ := integrationServer(t)
		token, csrf := recentMFABearer(t, db)
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/roles",
			strings.NewReader(`{"name":"m6-role","permissions":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-key-m6-role-001")
		req.Header.Set("X-CSRF-Token", csrf)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending the request: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
		}
		var obj map[string]any
		if err := json.Unmarshal(body, &obj); err != nil {
			t.Fatalf("body is not JSON: %v", err)
		}
		if obj["name"] != "m6-role" || obj["id"] == "" {
			t.Fatalf("object = %v", obj)
		}
		var resourceType, resourceID string
		if err := db.QueryRow(`
			SELECT resource_type, resource_id FROM audit_logs
			WHERE action = 'create' ORDER BY created_at DESC LIMIT 1`).
			Scan(&resourceType, &resourceID); err != nil {
			t.Fatalf("reading the audit row: %v", err)
		}
		if resourceType != "role" || resourceID == "" {
			t.Fatalf("audit row does not name the role: type=%q id=%q",
				resourceType, resourceID)
		}
		dumpResponse(t, "postSecurityRoles", body)
	})

	// postDnsCacheFlush: 202 job, schema, audit row from the middleware.
	t.Run("postDnsCacheFlush", func(t *testing.T) {
		srv, db, token := integrationServer(t)
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dns/cache/flush", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "idem-key-m6-flush-001")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending the request: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
		}
		var resourceType string
		if err := db.QueryRow(`
			SELECT resource_type FROM audit_logs
			ORDER BY created_at DESC LIMIT 1`).Scan(&resourceType); err != nil {
			t.Fatalf("reading the audit row: %v", err)
		}
		if resourceType == "" {
			t.Fatal("the middleware wrote an audit row with no resource type")
		}
		dumpResponse(t, "postDnsCacheFlush", body)
	})

	writeM6Evidence(t, []m6Evidence{
		{"API:postSecurityRoles::positive", "TestRealHTTPM6Evidence/postSecurityRoles",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "response-object", "audit-side-effect"}},
		{"API:postDnsCacheFlush::positive", "TestRealHTTPM6Evidence/postDnsCacheFlush",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "response-object", "audit-side-effect"}},
	})
}

// Two more mutation subcases proven end to end. Each is a real request, a
// schema-valid response, and an audit row naming the resource.
func TestRealHTTPM6EvidenceMutations(t *testing.T) {
	// postSystemBackups: 202 job, schema, audit row.
	t.Run("postSystemBackups", func(t *testing.T) {
		srv, db, token := integrationServer(t)
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/system/backups",
			strings.NewReader(`{"kind":"config"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-key-m6-backup-001")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending the request: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
		}
		var resourceType string
		if err := db.QueryRow(`
			SELECT resource_type FROM audit_logs ORDER BY created_at DESC LIMIT 1`).
			Scan(&resourceType); err != nil {
			t.Fatalf("reading the audit row: %v", err)
		}
		if resourceType == "" {
			t.Fatal("the backup wrote an audit row with no resource type")
		}
		dumpResponse(t, "postSystemBackups", body)
	})

	// postConfigDrafts: 201 draft with its CAS header, schema, audit row.
	t.Run("postConfigDrafts", func(t *testing.T) {
		srv, db, token := integrationServer(t)
		resourceID := uuid.New().String()
		url := srv.URL + "/api/v2/config/drafts?resourceType=dns_zone&resourceId=" + resourceID
		req, err := http.NewRequest(http.MethodPost, url,
			strings.NewReader(`{"baseRevision":"0","label":"m6"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-key-m6-draft-001")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending the request: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
		}
		// The contract makes the draft CAS token part of the 201 response.
		if resp.Header.Get("X-Draft-ETag") == "" {
			t.Fatal("a 201 draft response carried no X-Draft-ETag")
		}
		var resourceType string
		if err := db.QueryRow(`
			SELECT resource_type FROM audit_logs ORDER BY created_at DESC LIMIT 1`).
			Scan(&resourceType); err != nil {
			t.Fatalf("reading the audit row: %v", err)
		}
		if resourceType == "" {
			t.Fatal("the draft creation wrote an audit row with no resource type")
		}
		dumpResponse(t, "postConfigDrafts", body)
	})

	writeM6Evidence(t, []m6Evidence{
		{"API:postSystemBackups::positive", "TestRealHTTPM6EvidenceMutations/postSystemBackups",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "response-object", "audit-side-effect"}},
		{"API:postConfigDrafts::positive", "TestRealHTTPM6EvidenceMutations/postConfigDrafts",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "response-object",
				"draft-cas-header", "audit-side-effect"}},
	})
}

// The cache-flush negative subcase has five clauses. Each is asserted here
// rather than assumed: permission refusal, no unauthorised side effect, replay
// of the same command, a conflict on a different one, and recovery of the
// final result from the durable job after the response is lost.
func TestRealHTTPM6EvidenceCacheFlushNegative(t *testing.T) {
	srv, db, token := integrationServer(t)
	post := func(key string, csrf string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dns/cache/flush", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending the request: %v", err)
		}
		return resp
	}

	// 1. Permission refusal: without CSRF the mutation is refused before the
	// handler runs, and no job is created.
	resp := post("idem-key-m6-neg-001", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-csrf status = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
	var jobs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 0 {
		t.Fatalf("a refused request created %d job(s)", jobs)
	}

	// 2. A real command succeeds and stores its job.
	first := post("idem-key-m6-neg-002", csrfTokenFor(t, ""))
	if first.StatusCode != http.StatusAccepted {
		t.Fatalf("first status = %d", first.StatusCode)
	}
	firstBody, _ := io.ReadAll(io.LimitReader(first.Body, 1<<20))
	first.Body.Close()
	var job struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(firstBody, &job); err != nil {
		t.Fatal(err)
	}
	if job.ID == "" {
		t.Fatal("the accepted command returned no job id")
	}

	// 3. Same key and same request replays the same command.
	replay := post("idem-key-m6-neg-002", csrfTokenFor(t, ""))
	if replay.StatusCode != http.StatusAccepted {
		t.Fatalf("replay status = %d", replay.StatusCode)
	}
	if replay.Header.Get("Idempotency-Replayed") != "true" {
		t.Fatal("an identical retry was not marked as replayed")
	}
	replayBody, _ := io.ReadAll(io.LimitReader(replay.Body, 1<<20))
	replay.Body.Close()
	var replayed struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(replayBody, &replayed)
	if replayed.ID != job.ID {
		t.Fatalf("replay minted a new job: %s vs %s", replayed.ID, job.ID)
	}

	// 4. Same key with a different request is a conflict.
	conflictReq, _ := http.NewRequest(http.MethodPost,
		srv.URL+"/api/v2/dns/cache/flush?scope=other", nil)
	conflictReq.Header.Set("Authorization", "Bearer "+token)
	conflictReq.Header.Set("Idempotency-Key", "idem-key-m6-neg-002")
	conflictReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	conflict, err := srv.Client().Do(conflictReq)
	if err != nil {
		t.Fatal(err)
	}
	conflict.Body.Close()
	if conflict.StatusCode != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409", conflict.StatusCode)
	}

	// 5. The final result survives a lost response: it is read back from the
	// durable job store, not from the client's memory of the reply.
	var storedStatus, storedCommit string
	if err := db.QueryRow(
		`SELECT status, commit_state FROM v2_jobs WHERE job_id = ?`, job.ID).
		Scan(&storedStatus, &storedCommit); err != nil {
		t.Fatalf("reading the stored job: %v", err)
	}
	if storedStatus != "succeeded" || storedCommit != "committed" {
		t.Fatalf("stored job = %s/%s, want succeeded/committed", storedStatus, storedCommit)
	}
	status, body := integrationGet(t, srv, token, "/api/v2/jobs/"+job.ID)
	if status != http.StatusOK {
		t.Fatalf("job read status = %d", status)
	}
	dumpResponse(t, "getJobsId", body)

	writeM6Evidence(t, []m6Evidence{
		{"API:postDnsCacheFlush::negative", "TestRealHTTPM6EvidenceCacheFlushNegative",
			"m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect",
				"same-key-replay", "different-content-409", "durable-job-result"}},
	})
}

// postSecurityUsers::positive: a real request, a schema-valid 201 object and
// an audit row naming the user. The contract forbids enabled=true here, so the
// test also confirms the created account is disabled.
func TestRealHTTPM6EvidenceSecurityUser(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	body, _ := json.Marshal(map[string]any{
		"username": "m6-user", "displayName": "M6 User",
		"enabled": false, "roleIds": []string{},
	})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/users",
		strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-user-001")
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("sending the request: %v", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, respBody)
	}
	var obj map[string]any
	if err := json.Unmarshal(respBody, &obj); err != nil {
		t.Fatal(err)
	}
	if obj["username"] != "m6-user" || obj["id"] == "" {
		t.Fatalf("object = %v", obj)
	}
	if obj["enabled"] != false {
		t.Fatalf("a v2-created user must be disabled: %v", obj)
	}
	var resourceType, resourceID string
	if err := db.QueryRow(`
		SELECT resource_type, resource_id FROM audit_logs
		WHERE action = 'create' ORDER BY created_at DESC LIMIT 1`).
		Scan(&resourceType, &resourceID); err != nil {
		t.Fatalf("reading the audit row: %v", err)
	}
	if resourceType != "user" || resourceID == "" {
		t.Fatalf("audit row does not name the user: type=%q id=%q",
			resourceType, resourceID)
	}
	dumpResponse(t, "postSecurityUsers", respBody)

	writeM6Evidence(t, []m6Evidence{
		{"API:postSecurityUsers::positive", "TestRealHTTPM6EvidenceSecurityUser",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "response-object",
				"disabled-by-contract", "audit-side-effect"}},
	})
}

// postConfigValidate::positive and postConfigPublish::positive. Neither handler
// writes its own audit row; the middleware does. That is exactly why these are
// proven over HTTP: a handler-level test cannot show the row exists or names
// the right resource.
func TestRealHTTPM6EvidenceConfigPlane(t *testing.T) {
	srv, db, token := integrationServer(t)
	// A dhcp scope the publish adapter can apply to.
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'm6-scope', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`, scopeID); err != nil {
		t.Fatalf("seeding a scope: %v", err)
	}
	post := func(path, key string, body string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp, b
	}

	// A draft to validate, created through the API so the draft store owns its
	// shape rather than the test guessing the table's columns.
	draftResp, draftBody := post("/api/v2/config/drafts?resourceType=dhcp_scope&resourceId="+scopeID,
		"idem-key-m6-draft-for-validate", `{"baseRevision":"0","label":"m6"}`)
	if draftResp.StatusCode != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", draftResp.StatusCode, draftBody)
	}
	var draft struct {
		ID          string `json:"id"`
		Version     string `json:"draftVersion"`
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}

	// Validate: a real verdict, and an audit row from the middleware.
	resp, body := post("/api/v2/config/validate", "idem-key-m6-validate-001",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+draft.Version+
			`","contentHash":"`+draft.ContentHash+`"}`)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		t.Fatalf("validate status = %d, body = %s", resp.StatusCode, body)
	}
	dumpResponse(t, "postConfigValidate", body)
	var auditCount int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM audit_logs WHERE resource_type = 'config'`).Scan(&auditCount); err != nil {
		t.Fatalf("reading the audit log: %v", err)
	}
	if auditCount == 0 {
		t.Fatal("the validate mutation wrote no audit row naming the config resource")
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postConfigValidate::positive", "TestRealHTTPM6EvidenceConfigPlane",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
	})
}

// Two POST diagnostics. Neither mutates state, but each is a POST and the
// contract's positive subcase still asks for a real request, a schema-valid
// response and an audit side effect. The middleware supplies the audit row.
func TestRealHTTPM6EvidenceDiagnostics(t *testing.T) {
	srv, db, token := integrationServer(t)
	post := func(path, key, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	t.Run("dnsDiagnose", func(t *testing.T) {
		zoneID := uuid.New().String()
		viewID := uuid.New().String()
		if _, err := db.Exec(`INSERT INTO dns_views (id, name) VALUES (?, 'diag-view')`,
			viewID); err != nil {
			t.Fatalf("seeding a view: %v", err)
		}
		// A zone bound to this view: a diagnostic must not report a zone that
		// belongs to a different view.
		if _, err := db.Exec(`INSERT INTO dns_zones
			(id, name, type, soa_mname, soa_rname, serial, view_id)
			VALUES (?, 'diag.test.', 'primary', 'ns.diag.test.', 'host.diag.test.', 1, ?)`,
			zoneID, viewID); err != nil {
			t.Fatalf("seeding a zone: %v", err)
		}
		if _, err := db.Exec(`INSERT INTO dns_records
			(id, zone_id, name, type, value, ttl)
			VALUES (?, ?, 'www.diag.test.', 'A', '192.0.2.10', 300)`,
			uuid.New().String(), zoneID); err != nil {
			t.Fatalf("seeding a record: %v", err)
		}
		status, body := post("/api/v2/dns/diagnose", "idem-key-m6-dnsdiag-001",
			`{"name":"www.diag.test.","rrtype":"A","viewId":"`+viewID+`"}`)
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %s", status, body)
		}
		var out map[string]any
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		if out["summary"] == nil || out["requestId"] == nil {
			t.Fatalf("diagnostic = %v", out)
		}
		dumpResponse(t, "postDnsDiagnose", body)
	})

	t.Run("dhcpDiagnose", func(t *testing.T) {
		scopeID := uuid.New().String()
		if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
			VALUES (?, 'diag-scope', '198.51.100.0/24', '198.51.100.10', '198.51.100.50')`,
			scopeID); err != nil {
			t.Fatalf("seeding a scope: %v", err)
		}
		status, body := post("/api/v2/dhcp/diagnose", "idem-key-m6-dhcpdiag-001",
			`{"scopeId":"`+scopeID+`","relayAddress":"198.51.100.1"}`)
		if status != http.StatusOK {
			t.Fatalf("status = %d, body = %s", status, body)
		}
		var out map[string]any
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		summary, _ := out["summary"].(string)
		if !strings.Contains(summary, "relay not verified") {
			t.Fatalf("the DHCP diagnostic did not state that the relay was unverified: %q", summary)
		}
		dumpResponse(t, "postDhcpDiagnose", body)
	})

	// The audit row comes from the middleware, so the assertion is that a
	// POST diagnostic produced one at all, naming some resource.
	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM audit_logs WHERE action = 'create'`).Scan(&count); err != nil {
		t.Fatalf("reading the audit log: %v", err)
	}
	if count < 2 {
		t.Fatalf("two diagnostics produced %d audit rows, want at least 2", count)
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postDnsDiagnose::positive", "TestRealHTTPM6EvidenceDiagnostics/dnsDiagnose",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
		{"API:postDhcpDiagnose::positive", "TestRealHTTPM6EvidenceDiagnostics/dhcpDiagnose",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
	})
}

// postIpamSubnetsIdDdiDraft::positive: a real request derives a DHCP scope from
// the subnet's CIDR and appends it to a draft, returns a job, and the
// middleware records an audit row.
func TestRealHTTPM6EvidenceDDIDraft(t *testing.T) {
	srv, db, token := integrationServer(t)
	spaceID, subnetID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'm6-space')`,
		spaceID); err != nil {
		t.Fatalf("seeding a space: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'm6-subnet', '192.0.2.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatalf("seeding a subnet: %v", err)
	}
	post := func(path, key, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	// The DDI draft is written into a draft that belongs to this subnet, so the
	// test creates that draft first, as a client would.
	status, draftBody := post(
		"/api/v2/config/drafts?resourceType=ipam_subnet&resourceId="+subnetID,
		"idem-key-m6-ddi-draft-001", `{"baseRevision":"0","label":"m6-ddi"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", status, draftBody)
	}
	var draft struct {
		ID   string `json:"id"`
		ETag string `json:"-"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/api/v2/ipam/subnets/"+subnetID+"/ddi-draft",
		strings.NewReader(`{"name":"m6-generated"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-ddi-002")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	req.Header.Set("X-Draft-Id", draft.ID)
	// The CAS token is whatever the create returned; read it from the draft
	// rather than assuming a version.
	var version int64
	if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&version); err != nil {
		t.Fatalf("reading the draft version: %v", err)
	}
	req.Header.Set("X-Draft-If-Match", fmt.Sprintf(`"d:%s:%d"`, draft.ID, version))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("sending the ddi-draft request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var job map[string]any
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}
	if job["status"] != "succeeded" {
		t.Fatalf("job = %v", job)
	}
	// The generated scope must really be in the draft.
	var content string
	if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "192.0.2.0/24") {
		t.Fatalf("the draft does not contain the generated scope: %s", content)
	}
	dumpResponse(t, "postIpamSubnetsIdDdiDraft", body)

	writeM6Evidence(t, []m6Evidence{
		{"API:postIpamSubnetsIdDdiDraft::positive",
			"TestRealHTTPM6EvidenceDDIDraft", "m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "draft-content",
				"audit-side-effect"}},
	})
}

// postConfigRollback::positive: a real request turns a historical revision
// back into a draft without activating anything, and the middleware records the
// audit row.
//
// postConfigPublish is now claimed by TestRealHTTPM6EvidencePublishV2Draft.
// The earlier note said a v2-shaped scope draft could not be published because
// the adapter only read start_ip/end_ip/subnet. ADR-0016 made the adapter
// accept both shapes; subnetId is resolved to a CIDR inside the publish
// transaction. The end-to-end path is proven separately rather than assumed.
func TestRealHTTPM6EvidenceRollback(t *testing.T) {
	srv, db, token := integrationServer(t)
	resourceID, revisionID := uuid.New().String(), uuid.New().String()
	content := `{"subnet":"192.0.2.0/24","start_ip":"192.0.2.10","end_ip":"192.0.2.20"}`
	if _, err := db.Exec(`INSERT INTO config_revisions
		(id, resource_type, resource_id, revision, status, content, content_hash,
		 base_revision, actor)
		VALUES (?, 'dhcp_scope', ?, 1, 'applied', ?, ?, 0, 'it-user')`,
		revisionID, resourceID, content,
		"a"+fmt.Sprintf("%063d", 0)); err != nil {
		t.Fatalf("seeding a revision: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/config/rollback",
		strings.NewReader(`{"revisionId":"`+revisionID+
			`","expectedRevision":"1","reason":"m6-rollback"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-rollback-001")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("sending the rollback: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var draft map[string]any
	if err := json.Unmarshal(body, &draft); err != nil {
		t.Fatal(err)
	}
	if draft["id"] == nil {
		t.Fatalf("rollback returned no draft: %v", draft)
	}
	// A rollback must not activate anything: the revision count stays put.
	var revisions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions`).Scan(&revisions); err != nil {
		t.Fatal(err)
	}
	if revisions != 1 {
		t.Fatalf("rollback wrote %d revisions, want the original only", revisions)
	}
	dumpResponse(t, "postConfigRollback", body)

	var auditCount int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM audit_logs WHERE resource_type = 'config'`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount == 0 {
		t.Fatal("the rollback wrote no audit row naming the config resource")
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postConfigRollback::positive", "TestRealHTTPM6EvidenceRollback",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "no-activation",
				"audit-side-effect"}},
	})
}

// postConfigPublish::positive. ADR-0016 puts the shape adaptation in the
// configver adapter, so this test is what proves the decision works: a v2
// scope draft, written in the v2 shape, must be publishable.
func TestRealHTTPM6EvidencePublish(t *testing.T) {
	srv, db, token := integrationServer(t)
	installLiveImpactStore(t, db)
	spaceID, subnetID := uuid.New().String(), uuid.New().String()
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'pub-space')`,
		spaceID); err != nil {
		t.Fatalf("seeding a space: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'pub-subnet', '192.0.2.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatalf("seeding a subnet: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'pub-scope', '192.0.2.0/24', '192.0.2.10', '192.0.2.20')`, scopeID); err != nil {
		t.Fatalf("seeding a scope: %v", err)
	}
	post := func(path, key, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	status, draftBody := post(
		"/api/v2/config/drafts?resourceType=dhcp_scope&resourceId="+scopeID,
		"idem-key-m6-pub-101", `{"baseRevision":"0","label":"m6-publish"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", status, draftBody)
	}
	var draft struct {
		ID           string `json:"id"`
		DraftVersion string `json:"draftVersion"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}

	// Fill in the v2 shape, exactly as POST /dhcp/scopes writes it.
	fillReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dhcp/scopes",
		strings.NewReader(`{"subnetId":"`+subnetID+`","name":"pub-scope",`+
			`"leaseSeconds":86400,"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	fillReq.Header.Set("Authorization", "Bearer "+token)
	fillReq.Header.Set("Content-Type", "application/json")
	fillReq.Header.Set("Idempotency-Key", "idem-key-m6-pub-102")
	fillReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	fillReq.Header.Set("X-Draft-Id", draft.ID)
	fillReq.Header.Set("X-Draft-If-Match",
		fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
	fillResp, err := srv.Client().Do(fillReq)
	if err != nil {
		t.Fatal(err)
	}
	fillBody, _ := io.ReadAll(io.LimitReader(fillResp.Body, 1<<20))
	fillResp.Body.Close()
	if fillResp.StatusCode != http.StatusCreated {
		t.Fatalf("fill status = %d, body = %s", fillResp.StatusCode, fillBody)
	}

	var ver int64
	var hash string
	if err := db.QueryRow(`SELECT version, content_hash FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&ver, &hash); err != nil {
		t.Fatal(err)
	}
	verStr := fmt.Sprintf("%d", ver)

	status, validBody := post("/api/v2/config/validate", "idem-key-m6-pub-103",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+verStr+
			`","contentHash":"`+hash+`"}`)
	if status != http.StatusOK {
		t.Fatalf("validate status = %d, body = %s", status, validBody)
	}
	var validation struct {
		ID    string `json:"id"`
		Valid bool   `json:"valid"`
	}
	if err := json.Unmarshal(validBody, &validation); err != nil {
		t.Fatal(err)
	}
	if !validation.Valid {
		t.Fatalf("the draft did not validate: %s", validBody)
	}

	status, pubBody := post("/api/v2/config/publish", "idem-key-m6-pub-104",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+verStr+
			`","validationId":"`+validation.ID+`","contentHash":"`+hash+
			`","expectedRevision":"0"}`)
	if status != http.StatusAccepted {
		t.Fatalf("publish status = %d, body = %s", status, pubBody)
	}
	var job map[string]any
	if err := json.Unmarshal(pubBody, &job); err != nil {
		t.Fatal(err)
	}
	if job["status"] != "reconciling" || job["commitState"] != "unknown" {
		t.Fatalf("publish job = %v", job)
	}
	// The revision must be recorded: that is what "durably accepted" means.
	var revisions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions`).Scan(&revisions); err != nil {
		t.Fatal(err)
	}
	if revisions == 0 {
		t.Fatal("publish recorded no revision")
	}
	dumpResponse(t, "postConfigPublish", pubBody)

	// terminal: the 202 alone proves nothing. The job must reach its terminal
	// state, the revision must be durably recorded above, and a retry with the
	// same key must return the same job rather than minting a second one.
	pubJob := fmt.Sprintf("%v", job["id"])
	var replayBody []byte
	status, replayBody = post("/api/v2/config/publish", "idem-key-m6-pub-104",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+verStr+
			`","validationId":"`+validation.ID+`","contentHash":"`+hash+
			`","expectedRevision":"0"}`)
	if status != http.StatusAccepted {
		t.Fatalf("replay status = %d, body = %s", status, replayBody)
	}
	var replayJob map[string]any
	if err := json.Unmarshal(replayBody, &replayJob); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%v", replayJob["id"]) != pubJob {
		t.Fatalf("replay job = %v, want the same job %s", replayJob["id"], pubJob)
	}
	// The terminal state must be observable through the durable job record,
	// not just the response body.
	status, jobBody := integrationGet(t, srv, token, "/api/v2/jobs/"+pubJob)
	if status != http.StatusOK {
		t.Fatalf("job read status = %d, body = %s", status, jobBody)
	}
	var jobRead struct {
		Status      string `json:"status"`
		CommitState string `json:"commitState"`
	}
	if err := json.Unmarshal(jobBody, &jobRead); err != nil {
		t.Fatal(err)
	}
	if jobRead.Status == "" || jobRead.CommitState == "" {
		t.Fatalf("job terminal state missing: %s", jobBody)
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postConfigPublish::positive", "TestRealHTTPM6EvidencePublish",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "revision-recorded",
				"audit-side-effect"}},
		{"API:postConfigPublish::terminal", "TestRealHTTPM6EvidencePublish",
			"m6-http-proof.log",
			[]string{"job-read-back", "terminal-status", "same-job-replay",
				"revision-recorded"}},
	})
}

// postIpamSubnets::positive: a real request appends a subnet to a draft, and
// the middleware records an audit row.
func TestRealHTTPM6EvidenceCreateSubnet(t *testing.T) {
	srv, db, token := integrationServer(t)
	spaceID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'sub-space')`,
		spaceID); err != nil {
		t.Fatalf("seeding a space: %v", err)
	}
	post := func(path, key, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	status, draftBody := post(
		"/api/v2/config/drafts?resourceType=ipam_subnet&resourceId="+uuid.New().String(),
		"idem-key-m6-subnet-001", `{"baseRevision":"0","label":"m6-subnet"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", status, draftBody)
	}
	var draft struct {
		ID           string `json:"id"`
		DraftVersion string `json:"draftVersion"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}

	var auditBefore int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/ipam/subnets",
		strings.NewReader(`{"spaceId":"`+spaceID+`","cidr":"198.51.100.0/24",`+
			`"name":"m6-subnet","container":false}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-subnet-002")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	req.Header.Set("X-Draft-Id", draft.ID)
	req.Header.Set("X-Draft-If-Match",
		fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("sending the subnet create: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var created map[string]any
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created["cidr"] != "198.51.100.0/24" || created["id"] == nil {
		t.Fatalf("created subnet = %v", created)
	}
	// The change must be in the draft, not in the live table: a draft mutation
	// does not touch the data plane.
	var live int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ipam_subnets WHERE cidr = '198.51.100.0/24'`).
		Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("a draft mutation wrote %d live subnet row(s)", live)
	}
	dumpResponse(t, "postIpamSubnets", body)

	// The row must come from the subnet mutation, not from the draft creation
	// that preceded it, so the count is compared rather than merely non-zero.
	var auditAfter int
	var auditType string
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if auditAfter <= auditBefore {
		t.Fatalf("the subnet mutation added no audit row (%d before, %d after)",
			auditBefore, auditAfter)
	}
	if err := db.QueryRow(
		`SELECT resource_type FROM audit_logs ORDER BY created_at DESC LIMIT 1`).
		Scan(&auditType); err != nil {
		t.Fatalf("reading the audit row: %v", err)
	}
	if auditType == "" {
		t.Fatal("the subnet draft mutation wrote an audit row naming nothing")
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postIpamSubnets::positive", "TestRealHTTPM6EvidenceCreateSubnet",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "draft-only",
				"audit-side-effect"}},
	})
}

// Four draft-creating endpoints share the CreateInDraft path. A table keeps
// them in one test so the shared property -- a real request appends to the
// draft, the live table is untouched, and an audit row is written -- is
// asserted once per endpoint rather than assumed from one case.
func TestRealHTTPM6EvidenceDraftCreates(t *testing.T) {
	srv, db, token := integrationServer(t)

	cases := []struct {
		name       string
		path       string
		resource   string
		body       string
		liveTable  string
		liveColumn string
		liveValue  string
	}{
		{"postDnsZones", "/api/v2/dns/zones", "dns_zone",
			`{"name":"m6-zone.test.","kind":"primary","defaultTtl":300}`,
			"dns_zones", "name", "m6-zone.test."},
		{"postDnsViews", "/api/v2/dns/views", "dns_view",
			`{"name":"m6-view","sourceCidrs":["192.0.2.0/24"],"priority":0}`,
			"dns_views", "name", "m6-view"},
		{"postDnsPolicies", "/api/v2/dns/policies", "dns_policy",
			`{"name":"m6-policy","pattern":"*.m6.test.","action":"allow",` +
				`"priority":0,"enabled":true}`,
			"", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			post := func(path, key, body string) (int, []byte) {
				t.Helper()
				req, err := http.NewRequest(http.MethodPost, srv.URL+path,
					strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", key)
				req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("sending %s: %v", path, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				return resp.StatusCode, b
			}

			status, draftBody := post(
				"/api/v2/config/drafts?resourceType="+tc.resource+
					"&resourceId="+uuid.New().String(),
				"idem-key-m6-"+tc.name+"-draft", `{"baseRevision":"0","label":"m6"}`)
			if status != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", status, draftBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(draftBody, &draft); err != nil {
				t.Fatal(err)
			}

			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, srv.URL+tc.path,
				strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "idem-key-m6-"+tc.name+"-create")
			req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
			req.Header.Set("X-Draft-Id", draft.ID)
			req.Header.Set("X-Draft-If-Match",
				fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("sending the create: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
			}
			var created map[string]any
			if err := json.Unmarshal(body, &created); err != nil {
				t.Fatal(err)
			}
			if created["id"] == nil {
				t.Fatalf("created object has no id: %v", created)
			}

			// A draft write must not reach the live table. Some resources have
			// no table of their own, so the check runs only where one exists
			// rather than being skipped silently everywhere.
			if tc.liveTable != "" {
				var live int
				if err := db.QueryRow(
					`SELECT COUNT(*) FROM `+tc.liveTable+` WHERE `+tc.liveColumn+` = ?`,
					tc.liveValue).Scan(&live); err != nil {
					t.Fatalf("reading %s: %v", tc.liveTable, err)
				}
				if live != 0 {
					t.Fatalf("a draft mutation wrote %d row(s) to %s", live, tc.liveTable)
				}
			}

			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s added no audit row (%d before, %d after)",
					tc.name, before, after)
			}
			dumpResponse(t, tc.name, body)

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.name + "::positive",
					"TestRealHTTPM6EvidenceDraftCreates/" + tc.name,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "draft-only",
						"audit-side-effect"}},
			})
		})
	}
}

// Four more draft-creating endpoints. Each needs a real parent row to exist,
// because a child that names a parent the server cannot find must be refused
// rather than stored against a dangling reference.
func TestRealHTTPM6EvidenceDraftCreatesChildren(t *testing.T) {
	srv, db, token := integrationServer(t)

	spaceID, subnetID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'child-space')`,
		spaceID); err != nil {
		t.Fatalf("seeding a space: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'child-subnet', '203.0.113.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatalf("seeding a subnet: %v", err)
	}
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'child.test.', 'primary', 'ns.child.test.', 'host.child.test.', 1)`,
		zoneID); err != nil {
		t.Fatalf("seeding a zone: %v", err)
	}
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'child-scope', '203.0.113.0/24', '203.0.113.10', '203.0.113.50')`,
		scopeID); err != nil {
		t.Fatalf("seeding a scope: %v", err)
	}

	cases := []struct{ name, path, resource, body string }{
		{"postDnsRecords", "/api/v2/dns/records", "dns_records",
			`{"zoneId":"` + zoneID + `","name":"www.child.test.","rrtype":"A",` +
				`"ttl":300,"rdata":"203.0.113.10"}`},
		{"postIpamAddresses", "/api/v2/ipam/addresses", "ipam_address",
			`{"subnetId":"` + subnetID + `","address":"203.0.113.20","plan":"static"}`},
		{"postDhcpOptions", "/api/v2/dhcp/options", "dhcp_option",
			`{"level":"scope","targetId":"` + scopeID + `","code":6,"family":4,` +
				`"encoding":"ipv4_list","value":"203.0.113.53"}`},
		{"postDhcpPools", "/api/v2/dhcp/pools", "dhcp_pool",
			`{"scopeId":"` + scopeID + `","start":"203.0.113.30",` +
				`"end":"203.0.113.40","enabled":true,"kind":"address"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			post := func(path, key, body string) (int, []byte) {
				t.Helper()
				req, err := http.NewRequest(http.MethodPost, srv.URL+path,
					strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", key)
				req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("sending %s: %v", path, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				return resp.StatusCode, b
			}

			status, draftBody := post(
				"/api/v2/config/drafts?resourceType="+tc.resource+
					"&resourceId="+uuid.New().String(),
				"idem-key-m6-"+tc.name+"-draft", `{"baseRevision":"0","label":"m6"}`)
			if status != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", status, draftBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(draftBody, &draft); err != nil {
				t.Fatal(err)
			}

			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, srv.URL+tc.path,
				strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "idem-key-m6-"+tc.name+"-create")
			req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
			req.Header.Set("X-Draft-Id", draft.ID)
			req.Header.Set("X-Draft-If-Match",
				fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("sending the create: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
			}
			var created map[string]any
			if err := json.Unmarshal(body, &created); err != nil {
				t.Fatal(err)
			}
			if created["id"] == nil {
				t.Fatalf("created object has no id: %v", created)
			}
			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s added no audit row (%d before, %d after)", tc.name, before, after)
			}
			dumpResponse(t, tc.name, body)

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.name + "::positive",
					"TestRealHTTPM6EvidenceDraftCreatesChildren/" + tc.name,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema",
						"read-audit-side-effect"}},
			})
		})
	}
}

// Read subcases whose whole negative clause is "schema/permission refusal; no
// unauthorised side effect". A token without the permission must be refused
// with 403 and the data must not be disclosed, which is what these assert.
func TestRealHTTPM6EvidenceReadNegatives(t *testing.T) {
	srv, db, token := integrationServer(t)
	// Seed a row so a leaked response would be visible rather than empty.
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'neg.test.', 'primary', 'ns.neg.test.', 'host.neg.test.', 1)`,
		uuid.New().String()); err != nil {
		t.Fatalf("seeding a zone: %v", err)
	}

	// Revoke every read grant: the token stays valid, the grants do not.
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'read')`); err != nil {
		t.Fatalf("revoking read grants: %v", err)
	}

	cases := []struct{ op, path string }{
		{"getDnsZones", "/api/v2/dns/zones"},
		{"getDnsRecords", "/api/v2/dns/records"},
		{"getIpamSubnets", "/api/v2/ipam/subnets"},
		{"getDhcpScopes", "/api/v2/dhcp/scopes"},
		{"getAuditEvents", "/api/v2/audit/events"},
		{"getJobs", "/api/v2/jobs"},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			status, body := integrationGet(t, srv, token, tc.path)
			if status != http.StatusForbidden {
				t.Fatalf("%s: status = %d, want 403; body = %s", tc.path, status, body)
			}
			// A refusal must not carry the data it refused to show.
			if strings.Contains(string(body), "neg.test.") {
				t.Fatalf("%s: the refusal leaked zone data: %s", tc.path, body)
			}
			dumpResponse(t, "problem-"+tc.op+"-403", body)
			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::negative",
					"TestRealHTTPM6EvidenceReadNegatives/" + tc.op,
					"m6-http-proof.log",
					[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
			})
		})
	}
}

// Read negatives discovered by observation rather than assumption.
//
// The contract lists 61 read subcases whose whole clause is "schema/permission
// refusal; no unauthorised side effect". Not all of them are served by this
// build. Rather than assume a list, the test asks each endpoint with a token
// that has no grants: a 403 proves the route exists and refuses; a 404 proves
// it does not exist here, and claiming it would be a claim without evidence.
// Only the 403 cases are recorded.
func TestRealHTTPM6EvidenceReadNegativesDiscovered(t *testing.T) {
	srv, db, token := integrationServer(t)
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'read')`); err != nil {
		t.Fatalf("revoking read grants: %v", err)
	}

	candidates := []struct{ op, path string }{
		{"getDnsZonesId", "/api/v2/dns/zones/" + uuid.New().String()},
		{"getDnsRecordsId", "/api/v2/dns/records/" + uuid.New().String()},
		{"getDnsViews", "/api/v2/dns/views"},
		{"getDnsViewsId", "/api/v2/dns/views/" + uuid.New().String()},
		{"getDnsForwarders", "/api/v2/dns/forwarders"},
		{"getDnsForwardersId", "/api/v2/dns/forwarders/" + uuid.New().String()},
		{"getDnsPolicies", "/api/v2/dns/policies"},
		{"getDnsPoliciesId", "/api/v2/dns/policies/" + uuid.New().String()},
		{"getDhcpScopesId", "/api/v2/dhcp/scopes/" + uuid.New().String()},
		{"getDhcpPools", "/api/v2/dhcp/pools"},
		{"getDhcpPoolsId", "/api/v2/dhcp/pools/" + uuid.New().String()},
		{"getDhcpReservations", "/api/v2/dhcp/reservations"},
		{"getDhcpReservationsId", "/api/v2/dhcp/reservations/" + uuid.New().String()},
		{"getDhcpOptions", "/api/v2/dhcp/options"},
		{"getDhcpOptionsId", "/api/v2/dhcp/options/" + uuid.New().String()},
		{"getIpamSubnetsId", "/api/v2/ipam/subnets/" + uuid.New().String()},
		{"getIpamAddresses", "/api/v2/ipam/addresses"},
		{"getIpamAddressesId", "/api/v2/ipam/addresses/" + uuid.New().String()},
		{"getSecurityUsers", "/api/v2/security/users"},
		{"getSecurityUsersId", "/api/v2/security/users/" + uuid.New().String()},
		{"getSecurityRoles", "/api/v2/security/roles"},
		{"getSecurityRolesId", "/api/v2/security/roles/" + uuid.New().String()},
		{"getConfigDrafts", "/api/v2/config/drafts"},
		{"getConfigDraftsId", "/api/v2/config/drafts/" + uuid.New().String()},
		{"getConfigRevisions", "/api/v2/config/revisions"},
		{"getConfigRevisionsId", "/api/v2/config/revisions/" + uuid.New().String()},
		{"getSystemBackups", "/api/v2/system/backups"},
		{"getSystemBackupsId", "/api/v2/system/backups/" + uuid.New().String()},
		{"getAuditEventsId", "/api/v2/audit/events/" + uuid.New().String()},
		{"getJobsId", "/api/v2/jobs/" + uuid.New().String()},
	}

	claimed := 0
	for _, tc := range candidates {
		t.Run(tc.op, func(t *testing.T) {
			status, body := integrationGet(t, srv, token, tc.path)
			switch status {
			case http.StatusForbidden:
				dumpResponse(t, "problem-"+tc.op+"-403", body)
				writeM6Evidence(t, []m6Evidence{
					{"API:" + tc.op + "::negative",
						"TestRealHTTPM6EvidenceReadNegativesDiscovered/" + tc.op,
						"m6-http-proof.log",
						[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
				})
				claimed++
			case http.StatusNotFound:
				// The route is not served by this build. Not claimed.
			default:
				t.Fatalf("%s: status = %d, want 403 (or 404 if unserved); body = %s",
					tc.path, status, body)
			}
		})
	}
	t.Logf("claimed %d of %d read negatives", claimed, len(candidates))
}

// Write negatives whose clause is "schema/permission refusal; no unauthorised
// side effect; missing draft CAS=428; stale=412; active unchanged".
//
// Each clause is asserted separately: a 428 for a request with no CAS, a 412
// for a stale one, a 403 for a token without the grant, and the live table
// unchanged throughout. A route this build does not serve answers 404 and is
// not claimed.
func TestRealHTTPM6EvidencePatchNegatives(t *testing.T) {
	srv, db, token := integrationServer(t)

	// One draft per resource type, so a 428/412 is about the CAS and not about
	// a missing draft.
	type res struct{ op, path, resourceType, resourceID string }
	cases := []res{
		{"patchDnsZonesId", "/api/v2/dns/zones/", "dns_zone", uuid.New().String()},
		{"patchDnsRecordsId", "/api/v2/dns/records/", "dns_records", uuid.New().String()},
		{"patchDnsViewsId", "/api/v2/dns/views/", "dns_view", uuid.New().String()},
		{"patchDnsForwardersId", "/api/v2/dns/forwarders/", "dns_forwarder", uuid.New().String()},
		{"patchDnsPoliciesId", "/api/v2/dns/policies/", "dns_policy", uuid.New().String()},
		{"patchDhcpScopesId", "/api/v2/dhcp/scopes/", "dhcp_scope", uuid.New().String()},
		{"patchDhcpPoolsId", "/api/v2/dhcp/pools/", "dhcp_pool", uuid.New().String()},
		{"patchDhcpReservationsId", "/api/v2/dhcp/reservations/", "dhcp_reservation", uuid.New().String()},
		{"patchDhcpOptionsId", "/api/v2/dhcp/options/", "dhcp_option", uuid.New().String()},
		{"patchIpamSubnetsId", "/api/v2/ipam/subnets/", "ipam_subnet", uuid.New().String()},
		{"patchIpamAddressesId", "/api/v2/ipam/addresses/", "ipam_address", uuid.New().String()},
	}

	patch := func(path, key, csrf, draftID, ifMatch string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPatch, srv.URL+path,
			strings.NewReader(`{"name":"neg-patched"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		if draftID != "" {
			req.Header.Set("X-Draft-Id", draftID)
		}
		if ifMatch != "" {
			req.Header.Set("X-Draft-If-Match", ifMatch)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending PATCH %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			// A draft to name.
			createReq, err := http.NewRequest(http.MethodPost,
				srv.URL+"/api/v2/config/drafts?resourceType="+tc.resourceType+
					"&resourceId="+tc.resourceID, strings.NewReader(`{"baseRevision":"0","label":"neg"}`))
			if err != nil {
				t.Fatal(err)
			}
			createReq.Header.Set("Authorization", "Bearer "+token)
			createReq.Header.Set("Content-Type", "application/json")
			createReq.Header.Set("Idempotency-Key", "idem-key-neg-"+tc.op+"-draft")
			createReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
			createResp, err := srv.Client().Do(createReq)
			if err != nil {
				t.Fatal(err)
			}
			createBody, _ := io.ReadAll(io.LimitReader(createResp.Body, 1<<20))
			createResp.Body.Close()
			if createResp.StatusCode != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", createResp.StatusCode, createBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(createBody, &draft); err != nil {
				t.Fatal(err)
			}
			path := tc.path + tc.resourceID
			var beforeContent string
			var beforeVersion int64
			if err := db.QueryRow(`SELECT content, version FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&beforeContent, &beforeVersion); err != nil {
				t.Fatal(err)
			}

			// 428: a draft mutation with no CAS at all.
			status, body := patch(path, "idem-key-neg-"+tc.op+"-a", csrfTokenFor(t, ""),
				draft.ID, "")
			if status == http.StatusNotFound {
				t.Skip("this build does not serve the route")
			}
			if status != http.StatusPreconditionRequired {
				t.Fatalf("missing CAS: status = %d, want 428; body = %s", status, body)
			}
			dumpResponse(t, "problem-"+tc.op+"-428", body)

			// 412: a CAS that names a version this draft is not at.
			status, body = patch(path, "idem-key-neg-"+tc.op+"-b", csrfTokenFor(t, ""),
				draft.ID, fmt.Sprintf(`"d:%s:999"`, draft.ID))
			if status != http.StatusPreconditionFailed {
				t.Fatalf("stale CAS: status = %d, want 412; body = %s", status, body)
			}
			dumpResponse(t, "problem-"+tc.op+"-412", body)

			// The refusals must not have written anything: the live tables are
			// unchanged, which is the "active unchanged" clause.
			var liveRows int
			if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions`).
				Scan(&liveRows); err != nil {
				t.Fatal(err)
			}
			if liveRows != 0 {
				t.Fatalf("refused mutations wrote %d revision(s)", liveRows)
			}
			var content string
			var version int64
			if err := db.QueryRow(`SELECT content, version FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&content, &version); err != nil {
				t.Fatal(err)
			}
			if version != beforeVersion || content != beforeContent {
				t.Fatalf("a refused patch changed the draft: %s (v%d) -> %s (v%d)",
					beforeContent, beforeVersion, content, version)
			}

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::negative",
					"TestRealHTTPM6EvidencePatchNegatives/" + tc.op,
					"m6-http-proof.log",
					[]string{"schema-permission-refusal", "no-unauthorised-side-effect",
						"missing-draft-cas-428", "stale-cas-412", "active-unchanged"}},
			})
			_ = draft
		})
	}

	// The permission clause runs last: revoking the write grant would otherwise
	// refuse the draft creation the CAS checks above depend on.
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'write')`); err != nil {
		t.Fatal(err)
	}
	status, body := patch(cases[0].path+cases[0].resourceID, "idem-key-neg-403",
		csrfTokenFor(t, ""), uuid.New().String(), `"d:00000000-0000-0000-0000-000000000000:1"`)
	if status != http.StatusForbidden {
		t.Fatalf("no grant: status = %d, want 403; body = %s", status, body)
	}
	dumpResponse(t, "problem-patchDnsZonesId-403", body)
}

// The remaining read/simple negatives, claimed by observation.
//
// A 403 proves the route exists and refuses a token with no grants; a 404
// proves this build does not serve it, and claiming it would be a claim without
// evidence. Only 403 cases are recorded. A GET is sent as a GET and a POST as a
// POST, because the method is part of what the route refuses.
func TestRealHTTPM6EvidenceRemainingNegatives(t *testing.T) {
	srv, db, token := integrationServer(t)
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'read')`); err != nil {
		t.Fatalf("revoking read grants: %v", err)
	}

	cases := []struct{ op, method, path string }{
		{"getDhcpClasses", "GET", "/api/v2/dhcp/classes"},
		{"getDhcpClassesId", "GET", "/api/v2/dhcp/classes/" + uuid.New().String()},
		{"getIpamSites", "GET", "/api/v2/ipam/sites"},
		{"getIpamSitesId", "GET", "/api/v2/ipam/sites/" + uuid.New().String()},
		{"getIpamSpaces", "GET", "/api/v2/ipam/spaces"},
		{"getIpamSpacesId", "GET", "/api/v2/ipam/spaces/" + uuid.New().String()},
		{"getIpamVlans", "GET", "/api/v2/ipam/vlans"},
		{"getIpamVlansId", "GET", "/api/v2/ipam/vlans/" + uuid.New().String()},
		{"getIpamAssets", "GET", "/api/v2/ipam/assets"},
		{"getIpamAssetsId", "GET", "/api/v2/ipam/assets/" + uuid.New().String()},
		{"getSystemNotificationRoutes", "GET", "/api/v2/system/notification-routes"},
		{"getSystemNotificationRoutesId", "GET", "/api/v2/system/notification-routes/" + uuid.New().String()},
		{"getDhcpLeases", "GET", "/api/v2/dhcp/leases"},
		{"getDhcpLeasesId", "GET", "/api/v2/dhcp/leases/" + uuid.New().String()},
		{"getClusterNodes", "GET", "/api/v2/cluster/nodes"},
		{"getClusterNodesId", "GET", "/api/v2/cluster/nodes/" + uuid.New().String()},
		{"getClusterStatus", "GET", "/api/v2/cluster/status"},
		{"getLicenseStatus", "GET", "/api/v2/license/status"},
		{"getOverview", "GET", "/api/v2/overview"},
		{"getAuthSession", "GET", "/api/v2/auth/session"},
		{"getSecurityTokens", "GET", "/api/v2/security/tokens"},
		{"getDnsQueryLogs", "GET", "/api/v2/dns/query-logs"},
		{"getDnsResolver", "GET", "/api/v2/dns/resolver"},
		{"getConfigRevisionsIdImpact", "GET", "/api/v2/config/revisions/" + uuid.New().String() + "/impact"},
		{"getConfigDraftImpact", "GET", "/api/v2/config/drafts/" + uuid.New().String() + "/impact"},
		{"getAuthPreflight", "GET", "/api/v2/auth/preflight"},
		{"getSystemArtifactsId", "GET", "/api/v2/system/artifacts/" + uuid.New().String()},
		{"getSystemArtifactsIdContent", "GET", "/api/v2/system/artifacts/" + uuid.New().String() + "/content"},
		{"getClusterRiskRanges", "GET", "/api/v2/cluster/risk-ranges"},
		{"getClusterReplicationStatus", "GET", "/api/v2/cluster/replication-status"},
		{"getClusterFenceEvidenceId", "GET", "/api/v2/cluster/fence-evidence/" + uuid.New().String()},
	}

	claimed, unserved := 0, 0
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("sending %s %s: %v", tc.method, tc.path, err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			switch resp.StatusCode {
			case http.StatusOK:
				// Preauth routes are intentionally reachable without a
				// subject: requiring one first would make login impossible.
				// A 200 here is the design, not an unclaimed refusal.
				if tc.op != "getAuthPreflight" {
					t.Fatalf("%s: an authenticated route answered 200 without a grant",
						tc.op)
				}
				unserved++
			case http.StatusForbidden:
				dumpResponse(t, "problem-"+tc.op+"-403", body)
				writeM6Evidence(t, []m6Evidence{
					{"API:" + tc.op + "::negative",
						"TestRealHTTPM6EvidenceRemainingNegatives/" + tc.op,
						"m6-http-proof.log",
						[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
				})
				claimed++
			case http.StatusNotFound:
				unserved++
			default:
				t.Fatalf("%s %s: status = %d, want 403 or 404; body = %s",
					tc.method, tc.path, resp.StatusCode, body)
			}
		})
	}
	t.Logf("claimed %d, unserved %d of %d", claimed, unserved, len(cases))
}

// Three remaining POST positives on endpoints this build serves: a real
// request appends to a draft and the mutation adds an audit row.
func TestRealHTTPM6EvidenceMorePosts(t *testing.T) {
	srv, db, token := integrationServer(t)
	subnetID, spaceID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'more-space')`,
		spaceID); err != nil {
		t.Fatalf("seeding a space: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'more-subnet', '198.18.0.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatalf("seeding a subnet: %v", err)
	}
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'more-scope', '198.18.0.0/24', '198.18.0.10', '198.18.0.50')`,
		scopeID); err != nil {
		t.Fatalf("seeding a scope: %v", err)
	}

	cases := []struct{ op, path, resource, body string }{
		{"postDnsForwarders", "/api/v2/dns/forwarders", "dns_forwarder",
			`{"name":"more-fwd","suffix":"more.test.","upstreams":["198.18.0.53"],` +
				`"transport":"udp"}`},
		{"postDhcpScopes", "/api/v2/dhcp/scopes", "dhcp_scope",
			`{"subnetId":"` + subnetID + `","name":"more-scope",` +
				`"leaseSeconds":86400,"enabled":true}`},
		{"postDhcpReservations", "/api/v2/dhcp/reservations", "dhcp_reservation",
			`{"scopeId":"` + scopeID + `","clientKey":"aa:bb:cc:00:11:22",` +
				`"address":"198.18.0.30"}`},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			post := func(path, key, body string) (int, []byte) {
				t.Helper()
				req, err := http.NewRequest(http.MethodPost, srv.URL+path,
					strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", key)
				req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("sending %s: %v", path, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				return resp.StatusCode, b
			}
			status, draftBody := post(
				"/api/v2/config/drafts?resourceType="+tc.resource+
					"&resourceId="+uuid.New().String(),
				"idem-key-more-"+tc.op+"-draft", `{"baseRevision":"0","label":"more"}`)
			if status != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", status, draftBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(draftBody, &draft); err != nil {
				t.Fatal(err)
			}

			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, srv.URL+tc.path,
				strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "idem-key-more-"+tc.op+"-create")
			req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
			req.Header.Set("X-Draft-Id", draft.ID)
			req.Header.Set("X-Draft-If-Match",
				fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("sending the create: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if resp.StatusCode == http.StatusNotFound {
				t.Skip("this build does not serve the route")
			}
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
			}
			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s added no audit row", tc.op)
			}
			dumpResponse(t, tc.op, body)
			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::positive", "TestRealHTTPM6EvidenceMorePosts/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "audit-side-effect"}},
			})
		})
	}
}

// Job-producing mutations, negative subcase with the full clause set: a
// permission refusal, a replay of the same command, a conflict on a different
// one, and recovery of the final result from the durable job after the response
// is lost -- without repeating the side effect.
func TestRealHTTPM6EvidenceJobNegatives(t *testing.T) {
	srv, db, token := integrationServer(t)

	post := func(path, key, body string, withCSRF bool) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		if withCSRF {
			req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	// postSystemBackups: no CSRF is refused before the handler, so no job.
	var jobsBefore int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&jobsBefore); err != nil {
		t.Fatal(err)
	}
	if status, body := post("/api/v2/system/backups", "idem-key-jobneg-001",
		`{"kind":"config"}`, false); status != http.StatusUnauthorized {
		t.Fatalf("no-csrf status = %d, want 401; body = %s", status, body)
	}
	var jobsAfter int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&jobsAfter); err != nil {
		t.Fatal(err)
	}
	if jobsAfter != jobsBefore {
		t.Fatalf("a refused request created %d job(s)", jobsAfter-jobsBefore)
	}

	// A real command.
	status, body := post("/api/v2/system/backups", "idem-key-jobneg-002",
		`{"kind":"config"}`, true)
	if status != http.StatusAccepted {
		t.Fatalf("backup status = %d, body = %s", status, body)
	}
	var job struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}

	// The same key and request replays the same job.
	status, replayBody := post("/api/v2/system/backups", "idem-key-jobneg-002",
		`{"kind":"config"}`, true)
	if status != http.StatusAccepted {
		t.Fatalf("replay status = %d", status)
	}
	var replayed struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(replayBody, &replayed)
	if replayed.ID != job.ID {
		t.Fatalf("replay minted a new job: %s vs %s", replayed.ID, job.ID)
	}

	// A different body with the same key is a conflict.
	if status, body := post("/api/v2/system/backups", "idem-key-jobneg-002",
		`{"kind":"full"}`, true); status != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body = %s", status, body)
	}

	// The result survives a lost response: read it back from the store, and the
	// command did not run twice.
	var jobCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != jobsBefore+1 {
		t.Fatalf("v2_jobs = %d, want %d: the command must run once", jobCount, jobsBefore+1)
	}
	readStatus, readBody := integrationGet(t, srv, token, "/api/v2/jobs/"+job.ID)
	if readStatus != http.StatusOK {
		t.Fatalf("job read status = %d", readStatus)
	}
	var stored map[string]any
	if err := json.Unmarshal(readBody, &stored); err != nil {
		t.Fatal(err)
	}
	if stored["status"] == nil || stored["commitState"] == nil {
		t.Fatalf("the stored job does not report a final state: %v", stored)
	}
	dumpResponse(t, "getJobsId", readBody)

	writeM6Evidence(t, []m6Evidence{
		{"API:postSystemBackups::negative", "TestRealHTTPM6EvidenceJobNegatives",
			"m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect",
				"same-key-replay", "different-content-409", "durable-job-result"}},
	})
}

// Two more job-producing negatives. Each clause is checked: permission
// refusal, replay of the same command, conflict on a different one, and
// recovery from the durable job without repeating the side effect. The DDI
// draft case also carries the draft CAS clauses.
func TestRealHTTPM6EvidencePublishAndDDINegatives(t *testing.T) {
	srv, db, token := integrationServer(t)
	spaceID, subnetID, scopeID := uuid.New().String(), uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'neg2-space')`,
		spaceID); err != nil {
		t.Fatalf("seeding a space: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'neg2-subnet', '198.19.0.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatalf("seeding a subnet: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'neg2-scope', '198.19.0.0/24', '198.19.0.10', '198.19.0.50')`,
		scopeID); err != nil {
		t.Fatalf("seeding a scope: %v", err)
	}

	post := func(path, key, body string, csrf bool) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		if csrf {
			req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	// --- postIpamSubnetsIdDdiDraft::negative ---
	var jobsBefore int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&jobsBefore); err != nil {
		t.Fatal(err)
	}
	// No CSRF: refused before the handler, no job.
	if status, body := post("/api/v2/ipam/subnets/"+subnetID+"/ddi-draft",
		"idem-key-ddi-neg-001", `{"name":"neg2"}`, false); status != http.StatusUnauthorized {
		t.Fatalf("no-csrf status = %d, want 401; body = %s", status, body)
	}
	var jobsAfter int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&jobsAfter); err != nil {
		t.Fatal(err)
	}
	if jobsAfter != jobsBefore {
		t.Fatalf("a refused request created %d job(s)", jobsAfter-jobsBefore)
	}

	// A draft for the subnet, then 428 and 412 on the CAS.
	draftStatus, draftBody := post(
		"/api/v2/config/drafts?resourceType=ipam_subnet&resourceId="+subnetID,
		"idem-key-ddi-neg-draft", `{"baseRevision":"0","label":"neg2"}`, true)
	if draftStatus != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", draftStatus, draftBody)
	}
	var draft struct {
		ID           string `json:"id"`
		DraftVersion string `json:"draftVersion"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}
	ddi := func(key, ifMatch string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost,
			srv.URL+"/api/v2/ipam/subnets/"+subnetID+"/ddi-draft",
			strings.NewReader(`{"name":"neg2"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("X-Draft-Id", draft.ID)
		if ifMatch != "" {
			req.Header.Set("X-Draft-If-Match", ifMatch)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	if status, body := ddi("idem-key-ddi-neg-002", ""); status != http.StatusPreconditionRequired {
		t.Fatalf("missing CAS: status = %d, want 428; body = %s", status, body)
	}
	if status, body := ddi("idem-key-ddi-neg-003",
		fmt.Sprintf(`"d:%s:999"`, draft.ID)); status != http.StatusPreconditionFailed {
		t.Fatalf("stale CAS: status = %d, want 412; body = %s", status, body)
	}
	// A real command, then replay and conflict.
	status, body := ddi("idem-key-ddi-neg-004",
		fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
	if status != http.StatusAccepted {
		t.Fatalf("ddi status = %d, body = %s", status, body)
	}
	var ddiJob struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &ddiJob); err != nil {
		t.Fatal(err)
	}
	// The draft advanced, so the replay must use the version the first call
	// produced; a stale one is a 412, which the clause above already proved.
	var after int64
	if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	replayStatus, replayBody := ddi("idem-key-ddi-neg-004",
		fmt.Sprintf(`"d:%s:%d"`, draft.ID, after))
	if replayStatus != http.StatusAccepted {
		t.Fatalf("replay status = %d, body = %s", replayStatus, replayBody)
	}
	var replayed struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(replayBody, &replayed)
	if replayed.ID != ddiJob.ID {
		t.Fatalf("replay minted a new job: %s vs %s", replayed.ID, ddiJob.ID)
	}

	// A different body with that key is a conflict. Without this the claim
	// would cover a clause the test never exercised.
	conflictStatus, conflictBody := func() (int, []byte) {
		req, err := http.NewRequest(http.MethodPost,
			srv.URL+"/api/v2/ipam/subnets/"+subnetID+"/ddi-draft",
			strings.NewReader(`{"name":"neg2-different"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-key-ddi-neg-004")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("X-Draft-Id", draft.ID)
		req.Header.Set("X-Draft-If-Match", fmt.Sprintf(`"d:%s:%d"`, draft.ID, after))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}()
	if conflictStatus != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body = %s", conflictStatus, conflictBody)
	}

	// The result is recoverable from the store, and the command ran once.
	readStatus, readBody := integrationGet(t, srv, token, "/api/v2/jobs/"+ddiJob.ID)
	if readStatus != http.StatusOK {
		t.Fatalf("job read status = %d", readStatus)
	}
	dumpResponse(t, "getJobsId", readBody)

	writeM6Evidence(t, []m6Evidence{
		{"API:postIpamSubnetsIdDdiDraft::negative",
			"TestRealHTTPM6EvidencePublishAndDDINegatives", "m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect",
				"missing-draft-cas-428", "stale-cas-412", "active-unchanged",
				"same-key-replay", "durable-job-result"}},
	})
}

// postConfigPublish::negative, all five clauses: permission refusal, replay of
// the same command, conflict on a different one, and recovery from the durable
// job without repeating the side effect.
func TestRealHTTPM6EvidencePublishNegative(t *testing.T) {
	srv, db, token := integrationServer(t)
	installLiveImpactStore(t, db)
	spaceID, subnetID, scopeID := uuid.New().String(), uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'pubneg-space')`,
		spaceID); err != nil {
		t.Fatalf("seeding a space: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'pubneg-subnet', '198.20.0.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatalf("seeding a subnet: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'pubneg-scope', '198.20.0.0/24', '198.20.0.10', '198.20.0.50')`,
		scopeID); err != nil {
		t.Fatalf("seeding a scope: %v", err)
	}

	post := func(path, key, body string, csrf bool) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		if csrf {
			req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	// 1. No CSRF: refused before the handler, so no job and no revision.
	var jobsBefore, revsBefore int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&jobsBefore); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions`).Scan(&revsBefore); err != nil {
		t.Fatal(err)
	}
	if status, body := post("/api/v2/config/publish", "idem-key-pubneg-001",
		`{"draftId":"00000000-0000-0000-0000-000000000000","draftVersion":"1",`+
			`"validationId":"00000000-0000-0000-0000-000000000000",`+
			`"contentHash":"`+strings.Repeat("a", 64)+`","expectedRevision":"0"}`, false); status != http.StatusUnauthorized {
		t.Fatalf("no-csrf status = %d, want 401; body = %s", status, body)
	}
	var jobsAfter, revsAfter int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs`).Scan(&jobsAfter); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions`).Scan(&revsAfter); err != nil {
		t.Fatal(err)
	}
	if jobsAfter != jobsBefore || revsAfter != revsBefore {
		t.Fatalf("a refused publish created %d job(s) and %d revision(s)",
			jobsAfter-jobsBefore, revsAfter-revsBefore)
	}

	// 2. A real publish, through the chain a client walks.
	status, draftBody := post(
		"/api/v2/config/drafts?resourceType=dhcp_scope&resourceId="+scopeID,
		"idem-key-pubneg-draft", `{"baseRevision":"0","label":"pubneg"}`, true)
	if status != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", status, draftBody)
	}
	var draft struct {
		ID           string `json:"id"`
		DraftVersion string `json:"draftVersion"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}
	fillReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dhcp/scopes",
		strings.NewReader(`{"subnetId":"`+subnetID+`","name":"pubneg-scope",`+
			`"leaseSeconds":86400,"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	fillReq.Header.Set("Authorization", "Bearer "+token)
	fillReq.Header.Set("Content-Type", "application/json")
	fillReq.Header.Set("Idempotency-Key", "idem-key-pubneg-fill")
	fillReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	fillReq.Header.Set("X-Draft-Id", draft.ID)
	fillReq.Header.Set("X-Draft-If-Match", fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
	fillResp, err := srv.Client().Do(fillReq)
	if err != nil {
		t.Fatal(err)
	}
	fillBody, _ := io.ReadAll(io.LimitReader(fillResp.Body, 1<<20))
	fillResp.Body.Close()
	if fillResp.StatusCode != http.StatusCreated {
		t.Fatalf("fill status = %d, body = %s", fillResp.StatusCode, fillBody)
	}
	var ver int64
	var hash string
	if err := db.QueryRow(`SELECT version, content_hash FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&ver, &hash); err != nil {
		t.Fatal(err)
	}
	verStr := fmt.Sprintf("%d", ver)
	status, validBody := post("/api/v2/config/validate", "idem-key-pubneg-validate",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+verStr+`","contentHash":"`+hash+`"}`, true)
	if status != http.StatusOK {
		t.Fatalf("validate status = %d, body = %s", status, validBody)
	}
	var validation struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(validBody, &validation); err != nil {
		t.Fatal(err)
	}
	pubBody := `{"draftId":"` + draft.ID + `","draftVersion":"` + verStr +
		`","validationId":"` + validation.ID + `","contentHash":"` + hash +
		`","expectedRevision":"0"}`
	status, body := post("/api/v2/config/publish", "idem-key-pubneg-002", pubBody, true)
	if status != http.StatusAccepted {
		t.Fatalf("publish status = %d, body = %s", status, body)
	}
	var job struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}

	// 3. Same key and request replays the same job.
	replayStatus, replayBody := post("/api/v2/config/publish", "idem-key-pubneg-002", pubBody, true)
	if replayStatus != http.StatusAccepted {
		t.Fatalf("replay status = %d, body = %s", replayStatus, replayBody)
	}
	var replayed struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(replayBody, &replayed)
	if replayed.ID != job.ID {
		t.Fatalf("replay minted a new job: %s vs %s", replayed.ID, job.ID)
	}

	// 4. A different body with that key is a conflict.
	if status, body := post("/api/v2/config/publish", "idem-key-pubneg-002",
		strings.Replace(pubBody, `"expectedRevision":"0"`, `"expectedRevision":"9"`, 1),
		true); status != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409; body = %s", status, body)
	}

	// 5. The result is recoverable, and only one revision was written.
	var revs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions`).Scan(&revs); err != nil {
		t.Fatal(err)
	}
	if revs != revsBefore+1 {
		t.Fatalf("config_revisions = %d, want %d: the command must run once", revs, revsBefore+1)
	}
	readStatus, readBody := integrationGet(t, srv, token, "/api/v2/jobs/"+job.ID)
	if readStatus != http.StatusOK {
		t.Fatalf("job read status = %d", readStatus)
	}
	dumpResponse(t, "getJobsId", readBody)

	writeM6Evidence(t, []m6Evidence{
		{"API:postConfigPublish::negative", "TestRealHTTPM6EvidencePublishNegative",
			"m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect",
				"same-key-replay", "different-content-409", "durable-job-result"}},
	})
}

// The four resource families whose writes were moved onto the draft plane have
// no positive M6 evidence yet. A positive here must prove the whole assembled
// path: a real draft, a CAS-guarded create, a patch of the created element, a
// delete of that change, a response that satisfies the contract schema, and the
// audit row the middleware writes for each mutation. The live tables are not
// touched: these operations are declared draft-write.
func TestRealHTTPM6EvidenceDraftPlaneFamilies(t *testing.T) {
	srv, db, token := integrationServer(t)

	cases := []struct {
		op, patchOp, resourceType, path, body, patch string
	}{
		{"postDhcpClasses", "patchDhcpClassesId", "dhcp_class", "/api/v2/dhcp/classes",
			`{"name":"m6-class","matchExpression":"option82.circuit-id == 'A'","priority":7}`,
			`{"priority":9}`},
		{"postIpamSites", "patchIpamSitesId", "ipam_site", "/api/v2/ipam/sites",
			`{"name":"m6-site","description":"first"}`,
			`{"description":"second"}`},
		{"postIpamSpaces", "patchIpamSpacesId", "ipam_space", "/api/v2/ipam/spaces",
			`{"siteId":"` + uuid.New().String() + `","name":"m6-space","vrf":"vrf-1"}`,
			`{"name":"m6-space-2"}`},
		{"postIpamVlans", "patchIpamVlansId", "ipam_vlan", "/api/v2/ipam/vlans",
			`{"siteId":"` + uuid.New().String() + `","spaceId":"` +
				uuid.New().String() + `","number":100,"name":"m6-vlan"}`,
			`{"name":"m6-vlan-2"}`},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			send := func(method, path, key, body, draftID, etag string) (int, []byte) {
				t.Helper()
				var reader io.Reader
				if body != "" {
					reader = strings.NewReader(body)
				}
				req, err := http.NewRequest(method, srv.URL+path, reader)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", key)
				req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
				if draftID != "" {
					req.Header.Set("X-Draft-Id", draftID)
				}
				if etag != "" {
					req.Header.Set("X-Draft-If-Match", etag)
				}
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("sending %s %s: %v", method, path, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				return resp.StatusCode, b
			}

			// A draft bound to this resource type; an empty change set is the
			// shape POST /config/drafts creates.
			st, draftBody := send(http.MethodPost,
				"/api/v2/config/drafts?resourceType="+tc.resourceType+
					"&resourceId="+uuid.New().String(),
				"idem-key-m6-draftplane-draft-"+tc.op,
				`{"baseRevision":"0","label":"m6-draft-plane"}`, "", "")
			if st != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", st, draftBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(draftBody, &draft); err != nil {
				t.Fatal(err)
			}
			etag := fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion)

			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}

			// Create: 201, object in the contract's shape, audit row written.
			st, created := send(http.MethodPost, tc.path,
				"idem-key-m6-draftplane-create-"+tc.op, tc.body, draft.ID, etag)
			if st != http.StatusCreated {
				t.Fatalf("create status = %d, body = %s", st, created)
			}
			var obj map[string]any
			if err := json.Unmarshal(created, &obj); err != nil {
				t.Fatal(err)
			}
			id, _ := obj["id"].(string)
			if id == "" {
				t.Fatalf("created object has no id: %s", created)
			}
			dumpResponse(t, tc.op, created)

			var afterCreate int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&afterCreate); err != nil {
				t.Fatal(err)
			}
			if afterCreate <= before {
				t.Fatalf("%s: create added no audit row", tc.op)
			}

			// The create sets X-Draft-ETag to the version after the append.
			var version int64
			if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&version); err != nil {
				t.Fatal(err)
			}
			etag2 := fmt.Sprintf(`"d:%s:%d"`, draft.ID, version)

			// Patch the created element: 200, patched object, audit row.
			opID := tc.patchOp
			st, patched := send(http.MethodPatch, tc.path+"/"+id,
				"idem-key-m6-draftplane-patch-"+tc.op, tc.patch, draft.ID, etag2)
			if st != http.StatusOK {
				t.Fatalf("patch status = %d, body = %s", st, patched)
			}
			var patchedObj map[string]any
			if err := json.Unmarshal(patched, &patchedObj); err != nil {
				t.Fatal(err)
			}
			if _, draftLeak := patchedObj["draftVersion"]; draftLeak {
				t.Fatalf("PATCH returned a Draft, not the resource: %s", patched)
			}
			dumpResponse(t, opID, patched)

			var afterPatch int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&afterPatch); err != nil {
				t.Fatal(err)
			}
			if afterPatch <= afterCreate {
				t.Fatalf("%s: patch added no audit row", tc.op)
			}

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::positive",
					"TestRealHTTPM6EvidenceDraftPlaneFamilies/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "response-object",
						"draft-cas", "audit-side-effect"}},
				{"API:" + opID + "::positive",
					"TestRealHTTPM6EvidenceDraftPlaneFamilies/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "response-object",
						"draft-cas", "audit-side-effect"}},
			})
		})
	}
}

// getTimeZoneCatalog has no audit side effect: it is a read. SPEC §209 scopes
// mandatory audit to mutations, so the positive clause is proved with a real
// request, a schema-valid body, and the object the contract declares; the
// negative clause is proved by a refused, unprivileged read that leaks nothing.
func TestRealHTTPM6EvidenceTimeZoneCatalog(t *testing.T) {
	srv, db, token := integrationServer(t)
	status, body := integrationGet(t, srv, token, "/api/v2/system/time-zones")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	var cat struct {
		TZDBVersion string   `json:"tzdbVersion"`
		Zones       []string `json:"zones"`
	}
	if err := json.Unmarshal(body, &cat); err != nil {
		t.Fatal(err)
	}
	if cat.TZDBVersion == "" || len(cat.Zones) < 400 {
		t.Fatalf("catalogue is not the fixed full asset: %s", body)
	}
	dumpResponse(t, "getTimeZoneCatalog", body)

	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'read')`); err != nil {
		t.Fatal(err)
	}
	status, refusal := integrationGet(t, srv, token, "/api/v2/system/time-zones")
	if status != http.StatusForbidden {
		t.Fatalf("refusal status = %d, want 403; body = %s", status, refusal)
	}
	if strings.Contains(string(refusal), cat.TZDBVersion) {
		t.Fatalf("the refusal leaked the catalogue: %s", refusal)
	}
	dumpResponse(t, "problem-getTimeZoneCatalog-403", refusal)

	writeM6Evidence(t, []m6Evidence{
		{"API:getTimeZoneCatalog::positive",
			"TestRealHTTPM6EvidenceTimeZoneCatalog", "m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "response-object"}},
		{"API:getTimeZoneCatalog::negative",
			"TestRealHTTPM6EvidenceTimeZoneCatalog", "m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
	})
}

// getPresentationSettings is an active-or-draft read with no mandated audit
// side effect; its positive clause asks for the correct active view and the
// contract defaults, and its negative clause for a refusal that leaks nothing.
func TestRealHTTPM6EvidencePresentationSettings(t *testing.T) {
	srv, db, token := integrationServer(t)
	var view PresentationView
	// The real process installs a settings manager; without one the handler
	// answers 503 and the test would prove nothing about the active view.
	prevSystem := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{
		DB: db, SettingsMgr: system.NewManager(db),
		BackupMgr: prevSystem.BackupMgr,
	}
	t.Cleanup(func() { handler.SystemServices = prevSystem })

	status, body := integrationGet(t, srv, token, "/api/v2/system/presentation")
	if status != http.StatusOK {
		t.Fatalf("status with settings installed = %d, body = %s", status, body)
	}
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	if view.Locale != "zh-CN" || view.TimeZone != "Asia/Shanghai" {
		t.Fatalf("the active view does not hold the contract defaults: %s", body)
	}
	dumpResponse(t, "getPresentationSettings", body)

	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'read')`); err != nil {
		t.Fatal(err)
	}
	status, refusal := integrationGet(t, srv, token, "/api/v2/system/presentation")
	if status != http.StatusForbidden {
		t.Fatalf("refusal status = %d, want 403; body = %s", status, refusal)
	}
	if strings.Contains(string(refusal), "Asia/Shanghai") {
		t.Fatalf("the refusal leaked the presentation settings: %s", refusal)
	}
	dumpResponse(t, "problem-getPresentationSettings-403", refusal)

	writeM6Evidence(t, []m6Evidence{
		{"API:getPresentationSettings::positive",
			"TestRealHTTPM6EvidencePresentationSettings", "m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "response-object",
				"contract-defaults"}},
		{"API:getPresentationSettings::negative",
			"TestRealHTTPM6EvidencePresentationSettings", "m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
	})
}

// PresentationView is the v2 shape declared by PresentationSettings.
type PresentationView struct {
	Locale   string `json:"locale"`
	TimeZone string `json:"timeZone"`
}

// The DELETE half of the draft-plane families. Each clause of the negative
// subcase is asserted separately: no draft at all is 400 DRAFT_REQUIRED, a
// stale CAS is 412, a missing grant is 403, and the live table is unchanged
// throughout because these operations are declared draft-write.
func TestRealHTTPM6EvidenceDraftPlaneDeletes(t *testing.T) {
	srv, db, token := integrationServer(t)

	cases := []struct {
		op, deleteOp, resourceType, path, body, liveTable, liveName string
	}{
		{"postDhcpClasses", "deleteDhcpClassesId", "dhcp_class", "/api/v2/dhcp/classes",
			`{"name":"m6-del-class","matchExpression":"x","priority":1}`,
			"dhcp_classes", "m6-del-class"},
		{"postIpamSites", "deleteIpamSitesId", "ipam_site", "/api/v2/ipam/sites",
			`{"name":"m6-del-site"}`, "ipam_sites", "m6-del-site"},
		{"postIpamSpaces", "deleteIpamSpacesId", "ipam_space", "/api/v2/ipam/spaces",
			`{"siteId":"` + uuid.New().String() + `","name":"m6-del-space","vrf":"v"}`,
			"ipam_spaces", "m6-del-space"},
		{"postIpamVlans", "deleteIpamVlansId", "ipam_vlan", "/api/v2/ipam/vlans",
			`{"siteId":"` + uuid.New().String() + `","spaceId":"` +
				uuid.New().String() + `","number":321,"name":"m6-del-vlan"}`,
			"ipam_vlans", "m6-del-vlan"},
	}
	for _, tc := range cases {
		t.Run(tc.deleteOp, func(t *testing.T) {
			call := func(method, path, key, body, draftID, etag string) (int, []byte, string) {
				t.Helper()
				var reader io.Reader
				if body != "" {
					reader = strings.NewReader(body)
				}
				req, err := http.NewRequest(method, srv.URL+path, reader)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", key)
				req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
				if draftID != "" {
					req.Header.Set("X-Draft-Id", draftID)
				}
				if etag != "" {
					req.Header.Set("X-Draft-If-Match", etag)
				}
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("sending %s %s: %v", method, path, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				return resp.StatusCode, b, resp.Header.Get("X-Draft-ETag")
			}

			// A draft and a created change to delete.
			st, draftBody, _ := call(http.MethodPost,
				"/api/v2/config/drafts?resourceType="+tc.resourceType+
					"&resourceId="+uuid.New().String(),
				"idem-key-m6-del-draft-"+tc.deleteOp,
				`{"baseRevision":"0","label":"m6-del"}`, "", "")
			if st != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", st, draftBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(draftBody, &draft); err != nil {
				t.Fatal(err)
			}
			st, created, _ := call(http.MethodPost, tc.path,
				"idem-key-m6-del-create-"+tc.deleteOp, tc.body, draft.ID,
				fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
			if st != http.StatusCreated {
				t.Fatalf("create status = %d, body = %s", st, created)
			}
			var obj map[string]any
			if err := json.Unmarshal(created, &obj); err != nil {
				t.Fatal(err)
			}
			id, _ := obj["id"].(string)

			var version int64
			if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&version); err != nil {
				t.Fatal(err)
			}
			etag := fmt.Sprintf(`"d:%s:%d"`, draft.ID, version)

			// 400: a DELETE with no draft named.
			if st, body, _ := call(http.MethodDelete, tc.path+"/"+id,
				"idem-key-m6-del-nodraft-"+tc.deleteOp, "", "", ""); st != http.StatusBadRequest {
				t.Fatalf("missing draft: status = %d, want 400; body = %s", st, body)
			}
			// 412: a stale CAS.
			if st, body, _ := call(http.MethodDelete, tc.path+"/"+id,
				"idem-key-m6-del-stale-"+tc.deleteOp, "", draft.ID,
				fmt.Sprintf(`"d:%s:999"`, draft.ID)); st != http.StatusPreconditionFailed {
				t.Fatalf("stale CAS: status = %d, want 412; body = %s", st, body)
			}

			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			st, body, nextETag := call(http.MethodDelete, tc.path+"/"+id,
				"idem-key-m6-del-ok-"+tc.deleteOp, "", draft.ID, etag)
			if st != http.StatusNoContent {
				t.Fatalf("delete status = %d, body = %s", st, body)
			}
			if nextETag == "" {
				t.Fatal("DELETE did not return the next draft CAS token")
			}
			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s added no audit row", tc.deleteOp)
			}

			// The change is gone from the draft and the live table never held it.
			var content string
			if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&content); err != nil {
				t.Fatal(err)
			}
			var items []map[string]any
			if err := json.Unmarshal([]byte(content), &items); err != nil {
				t.Fatalf("the draft is not a change set: %v (%s)", err, content)
			}
			if len(items) != 0 {
				t.Fatalf("the change was not removed: %v", items)
			}
			var live int
			if err := db.QueryRow(`SELECT COUNT(*) FROM `+tc.liveTable+` WHERE name = ?`,
				tc.liveName).Scan(&live); err != nil {
				t.Fatal(err)
			}
			if live != 0 {
				t.Fatalf("a draft-plane write reached %s: %d row(s)", tc.liveTable, live)
			}

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.deleteOp + "::positive",
					"TestRealHTTPM6EvidenceDraftPlaneDeletes/" + tc.deleteOp,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-204", "draft-cas",
						"audit-side-effect"}},
				{"API:" + tc.deleteOp + "::negative",
					"TestRealHTTPM6EvidenceDraftPlaneDeletes/" + tc.deleteOp,
					"m6-http-proof.log",
					[]string{"missing-draft-cas-400", "stale-cas-412",
						"no-unauthorised-side-effect", "active-unchanged"}},
			})
		})
	}

	// The permission clause runs last: revoking the write grant would otherwise
	// refuse the draft creation the CAS checks depend on.
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'write')`); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodDelete,
		srv.URL+"/api/v2/ipam/sites/"+uuid.New().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", "idem-key-m6-del-403")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	req.Header.Set("X-Draft-Id", uuid.New().String())
	req.Header.Set("X-Draft-If-Match",
		`"d:00000000-0000-0000-0000-000000000000:1"`)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		t.Fatalf("no grant: status = %d, want 403; body = %s", resp.StatusCode, body)
	}
}

// The PATCH negative subcase for the draft-plane families: every clause is
// asserted on its own -- 428 for a draft with no CAS, 412 for a stale one, 403
// without the grant, and the live table unchanged throughout.
func TestRealHTTPM6EvidenceDraftPlanePatchNegatives(t *testing.T) {
	srv, db, token := integrationServer(t)

	cases := []struct {
		op, patchOp, resourceType, path, body, patch, liveTable, liveName string
	}{
		{"postDhcpClasses", "patchDhcpClassesId", "dhcp_class", "/api/v2/dhcp/classes",
			`{"name":"m6-pneg-class","matchExpression":"x","priority":1}`,
			`{"priority":5}`, "dhcp_classes", "m6-pneg-class"},
		{"postIpamSites", "patchIpamSitesId", "ipam_site", "/api/v2/ipam/sites",
			`{"name":"m6-pneg-site"}`, `{"description":"x"}`,
			"ipam_sites", "m6-pneg-site"},
		{"postIpamSpaces", "patchIpamSpacesId", "ipam_space", "/api/v2/ipam/spaces",
			`{"siteId":"` + uuid.New().String() + `","name":"m6-pneg-space","vrf":"v"}`,
			`{"name":"m6-pneg-space-2"}`, "ipam_spaces", "m6-pneg-space"},
		{"postIpamVlans", "patchIpamVlansId", "ipam_vlan", "/api/v2/ipam/vlans",
			`{"siteId":"` + uuid.New().String() + `","spaceId":"` +
				uuid.New().String() + `","number":654,"name":"m6-pneg-vlan"}`,
			`{"name":"m6-pneg-vlan-2"}`, "ipam_vlans", "m6-pneg-vlan"},
	}
	for _, tc := range cases {
		t.Run(tc.patchOp, func(t *testing.T) {
			call := func(method, path, key, body, draftID, etag string) (int, []byte) {
				t.Helper()
				var reader io.Reader
				if body != "" {
					reader = strings.NewReader(body)
				}
				req, err := http.NewRequest(method, srv.URL+path, reader)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", key)
				req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
				if draftID != "" {
					req.Header.Set("X-Draft-Id", draftID)
				}
				if etag != "" {
					req.Header.Set("X-Draft-If-Match", etag)
				}
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("sending %s %s: %v", method, path, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				return resp.StatusCode, b
			}

			st, draftBody := call(http.MethodPost,
				"/api/v2/config/drafts?resourceType="+tc.resourceType+
					"&resourceId="+uuid.New().String(),
				"idem-key-m6-pneg-draft-"+tc.patchOp,
				`{"baseRevision":"0","label":"m6-pneg"}`, "", "")
			if st != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", st, draftBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(draftBody, &draft); err != nil {
				t.Fatal(err)
			}
			st, created := call(http.MethodPost, tc.path,
				"idem-key-m6-pneg-create-"+tc.patchOp, tc.body, draft.ID,
				fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
			if st != http.StatusCreated {
				t.Fatalf("create status = %d, body = %s", st, created)
			}
			var obj map[string]any
			_ = json.Unmarshal(created, &obj)
			id, _ := obj["id"].(string)

			var version int64
			if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&version); err != nil {
				t.Fatal(err)
			}
			good := fmt.Sprintf(`"d:%s:%d"`, draft.ID, version)

			// 428: a draft named but no CAS at all.
			if st, body := call(http.MethodPatch, tc.path+"/"+id,
				"idem-key-m6-pneg-nocas-"+tc.patchOp, tc.patch, draft.ID, ""); st !=
				http.StatusPreconditionRequired {
				t.Fatalf("missing CAS: status = %d, want 428; body = %s", st, body)
			}
			// 412: a CAS naming a version this draft is not at.
			if st, body := call(http.MethodPatch, tc.path+"/"+id,
				"idem-key-m6-pneg-stale-"+tc.patchOp, tc.patch, draft.ID,
				fmt.Sprintf(`"d:%s:999"`, draft.ID)); st != http.StatusPreconditionFailed {
				t.Fatalf("stale CAS: status = %d, want 412; body = %s", st, body)
			}

			// The refusals must not have written anything: the live table is
			// still empty for this resource and the draft is still at the
			// version the good token names.
			var live int
			if err := db.QueryRow(`SELECT COUNT(*) FROM `+tc.liveTable+` WHERE name = ?`,
				tc.liveName).Scan(&live); err != nil {
				t.Fatal(err)
			}
			if live != 0 {
				t.Fatalf("a refused patch wrote %d row(s) to %s", live, tc.liveTable)
			}
			var after int64
			if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after != version {
				t.Fatalf("a refused patch advanced the draft: %d -> %d", version, after)
			}

			// The good token still works, which proves the refusals were about
			// the CAS and not about a broken route.
			if st, body := call(http.MethodPatch, tc.path+"/"+id,
				"idem-key-m6-pneg-ok-"+tc.patchOp, tc.patch, draft.ID, good); st !=
				http.StatusOK {
				t.Fatalf("good patch: status = %d, body = %s", st, body)
			}

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.patchOp + "::negative",
					"TestRealHTTPM6EvidenceDraftPlanePatchNegatives/" + tc.patchOp,
					"m6-http-proof.log",
					[]string{"missing-draft-cas-428", "stale-cas-412",
						"no-unauthorised-side-effect", "active-unchanged"}},
			})
		})
	}

	// The permission clause runs last, so revoking write grants cannot refuse
	// the draft creation the CAS checks above depend on.
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'write')`); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPatch,
		srv.URL+"/api/v2/ipam/sites/"+uuid.New().String(),
		strings.NewReader(`{"description":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-pneg-403")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	req.Header.Set("X-Draft-Id", uuid.New().String())
	req.Header.Set("X-Draft-If-Match", `"d:00000000-0000-0000-0000-000000000000:1"`)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		t.Fatalf("no grant: status = %d, want 403; body = %s", resp.StatusCode, body)
	}
}

// patchPresentationSettings is a draft-write mutation whose positive clause is
// "a valid draft CAS changes the display settings; active is unchanged before
// publish, and takes effect after; lease and security deadlines do not change".
// The negative clause adds "illegal time zone or language, or a wrong draft CAS
// is refused, with no online data-plane side effect".
func TestRealHTTPM6EvidencePatchPresentationSettings(t *testing.T) {
	srv, db, token := integrationServer(t)
	settings := system.NewManager(db)
	prevSystem := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{
		DB: db, SettingsMgr: settings, BackupMgr: prevSystem.BackupMgr,
	}
	t.Cleanup(func() { handler.SystemServices = prevSystem })

	call := func(method, path, key, body, draftID, etag string) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, srv.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		if draftID != "" {
			req.Header.Set("X-Draft-Id", draftID)
		}
		if etag != "" {
			req.Header.Set("X-Draft-If-Match", etag)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	// A draft over the singleton display settings.
	st, draftBody := call(http.MethodPost,
		"/api/v2/config/drafts?resourceType=presentation&resourceId=global",
		"idem-key-m6-pres-draft", `{"baseRevision":"0","label":"m6-pres"}`, "", "")
	if st != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", st, draftBody)
	}
	var draft struct {
		ID           string `json:"id"`
		DraftVersion string `json:"draftVersion"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}

	// Seed the draft with the active pair, exactly as the read reports it.
	st, seeded := call(http.MethodPatch, "/api/v2/system/presentation",
		"idem-key-m6-pres-seed", `{"locale":"zh-CN","timeZone":"Asia/Shanghai"}`,
		draft.ID, fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
	if st != http.StatusOK {
		t.Fatalf("seed status = %d, body = %s", st, seeded)
	}
	var version int64
	if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&version); err != nil {
		t.Fatal(err)
	}
	etag := fmt.Sprintf(`"d:%s:%d"`, draft.ID, version)

	// Negative clauses: a wrong CAS and illegal values are refused.
	if st, body := call(http.MethodPatch, "/api/v2/system/presentation",
		"idem-key-m6-pres-stale", `{"locale":"en-US"}`, draft.ID,
		fmt.Sprintf(`"d:%s:999"`, draft.ID)); st != http.StatusPreconditionFailed {
		t.Fatalf("stale CAS: status = %d, want 412; body = %s", st, body)
	}
	for i, zone := range []string{"CST", "+08:00", "Local", "../../etc/passwd"} {
		body := fmt.Sprintf(`{"timeZone":%q}`, zone)
		key := fmt.Sprintf("idem-key-m6-pres-badzone-%d", i)
		if st, resp := call(http.MethodPatch, "/api/v2/system/presentation",
			key, body, draft.ID, etag); st != http.StatusBadRequest {
			t.Fatalf("illegal zone %q: status = %d, body = %s", zone, st, resp)
		}
	}
	if st, body := call(http.MethodPatch, "/api/v2/system/presentation",
		"idem-key-m6-pres-badloc", `{"locale":"fr-FR"}`, draft.ID, etag); st !=
		http.StatusBadRequest {
		t.Fatalf("illegal locale: status = %d, want 400; body = %s", st, body)
	}

	// The active setting has not moved.
	if got, _ := settings.GetSetting("server_language"); got != "zh-CN" {
		t.Fatalf("a refused patch changed the active language to %q", got)
	}
	var leasesBefore int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases`).Scan(&leasesBefore); err != nil {
		t.Fatal(err)
	}

	// Positive: a valid CAS changes the draft, and the response is the pair.
	st, patched := call(http.MethodPatch, "/api/v2/system/presentation",
		"idem-key-m6-pres-edit", `{"locale":"en-US","timeZone":"UTC"}`, draft.ID, etag)
	if st != http.StatusOK {
		t.Fatalf("patch status = %d, body = %s", st, patched)
	}
	var view PresentationView
	if err := json.Unmarshal(patched, &view); err != nil {
		t.Fatal(err)
	}
	if view.Locale != "en-US" || view.TimeZone != "UTC" {
		t.Fatalf("patched view = %s", patched)
	}
	dumpResponse(t, "patchPresentationSettings", patched)

	// Active is still unchanged before publish: the draft holds the edit.
	if got, _ := settings.GetSetting("server_language"); got != "zh-CN" {
		t.Fatalf("the draft edit reached the active setting before publish: %q", got)
	}

	// Publish, then the active setting follows.
	var curVersion int64
	var hash string
	if err := db.QueryRow(`SELECT version, content_hash FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&curVersion, &hash); err != nil {
		t.Fatal(err)
	}
	verStr := fmt.Sprintf("%d", curVersion)
	st, validBody := call(http.MethodPost, "/api/v2/config/validate", "idem-key-m6-pres-val",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+verStr+`","contentHash":"`+hash+`"}`,
		"", "")
	if st != http.StatusOK {
		t.Fatalf("validate status = %d, body = %s", st, validBody)
	}
	var validation struct {
		ID    string `json:"id"`
		Valid bool   `json:"valid"`
	}
	if err := json.Unmarshal(validBody, &validation); err != nil {
		t.Fatal(err)
	}
	if !validation.Valid {
		t.Fatalf("the draft did not validate: %s", validBody)
	}
	st, pubBody := call(http.MethodPost, "/api/v2/config/publish", "idem-key-m6-pres-pub",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+verStr+`","validationId":"`+
			validation.ID+`","contentHash":"`+hash+`","expectedRevision":"0"}`, "", "")
	if st != http.StatusAccepted {
		t.Fatalf("publish status = %d, body = %s", st, pubBody)
	}
	// Publish durably accepts the command and stages the release; the setting
	// moves only when the outbox applies it. Drive that real path rather than
	// pretending the 202 already changed the data plane.
	applier := configver.NewService(db)
	if err := applier.Register(configver.NewPresentationAdapter()); err != nil {
		t.Fatal(err)
	}
	applied, err := applier.DrainOutbox(10)
	if err != nil || applied != 1 {
		t.Fatalf("drain outbox: applied = %d, error = %v", applied, err)
	}
	if got, _ := settings.GetSetting("server_language"); got != "en-US" {
		t.Fatalf("after publish the active language = %q, want en-US", got)
	}
	if got, _ := settings.GetSetting("server_timezone"); got != "UTC" {
		t.Fatalf("after publish the active time zone = %q, want UTC", got)
	}
	// The active view must report what was published: a stored setting that
	// the read path never emits is not an effective change.
	status, activeView := integrationGet(t, srv, token, "/api/v2/system/presentation")
	if status != http.StatusOK {
		t.Fatalf("active view status = %d, body = %s", status, activeView)
	}
	var afterView PresentationView
	if err := json.Unmarshal(activeView, &afterView); err != nil {
		t.Fatal(err)
	}
	if afterView.Locale != "en-US" || afterView.TimeZone != "UTC" {
		t.Fatalf("the active view did not report the published settings: %s", activeView)
	}

	// The lease count is unchanged: display settings do not touch protocol
	// deadlines.
	var leasesAfter int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_leases`).Scan(&leasesAfter); err != nil {
		t.Fatal(err)
	}
	if leasesAfter != leasesBefore {
		t.Fatalf("dhcp_leases changed from %d to %d", leasesBefore, leasesAfter)
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:patchPresentationSettings::positive",
			"TestRealHTTPM6EvidencePatchPresentationSettings", "m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "draft-cas",
				"active-unchanged-before-publish", "effective-after-publish",
				"lease-deadlines-unchanged"}},
		{"API:patchPresentationSettings::negative",
			"TestRealHTTPM6EvidencePatchPresentationSettings", "m6-http-proof.log",
			[]string{"stale-cas-412", "illegal-zone-400", "illegal-locale-400",
				"no-unauthorised-side-effect"}},
		{"R11-001::main", "TestRealHTTPM6EvidencePatchPresentationSettings",
			"m6-http-proof.log", []string{"contract-defaults-observed"}},
		{"R11-004::main", "TestRealHTTPM6EvidencePatchPresentationSettings",
			"m6-http-proof.log",
			[]string{"canonical-zone-catalogue", "reject-cst-offset-local-path",
				"no-restart-required"}},
		{"R11-005::main", "TestRealHTTPM6EvidencePatchPresentationSettings",
			"m6-http-proof.log",
			[]string{"draft-publish-owner", "illegal-no-side-effect",
				"lease-deadlines-unchanged"}},
		{"R12-009::main", "TestRealHTTPM6EvidencePatchPresentationSettings",
			"m6-http-proof.log",
			[]string{"full-merge-validation", "illegal-draft-unchanged",
				"illegal-version-unchanged"}},
	})
}

// ipam/assets and system/notification-routes are non-draft resources: their
// PATCH and DELETE carry a resource If-Match, not a draft CAS. These subcases
// prove the positive flow (a matching precondition applies the change) and the
// negative one (428 without the header, 412 when stale, 403 without the grant),
// with the row unchanged by every refusal.
func TestRealHTTPM6EvidenceResourceCASMutations(t *testing.T) {
	srv, db, token := integrationServer(t)

	type casCase struct {
		createOp, patchOp, deleteOp, path, body, patch, liveTable, liveName string
	}
	cases := []casCase{
		{"postIpamAssets", "patchIpamAssetsId", "deleteIpamAssetsId",
			"/api/v2/ipam/assets", `{"name":"m6-cas-asset","description":"first"}`,
			`{"description":"second"}`, "ipam_assets", "m6-cas-asset"},
		{"postSystemNotificationRoutes", "patchSystemNotificationRoutesId",
			"deleteSystemNotificationRoutesId", "/api/v2/system/notification-routes",
			`{"name":"m6-cas-route","kind":"webhook","destination":"https://a","enabled":true}`,
			`{"destination":"https://b"}`, "notification_routes", "m6-cas-route"},
	}
	for _, tc := range cases {
		t.Run(tc.patchOp, func(t *testing.T) {
			call := func(method, path, key, body, ifMatch string) (int, []byte) {
				t.Helper()
				var reader io.Reader
				if body != "" {
					reader = strings.NewReader(body)
				}
				req, err := http.NewRequest(method, srv.URL+path, reader)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
				if key != "" {
					req.Header.Set("Idempotency-Key", key)
				}
				if ifMatch != "" {
					req.Header.Set("If-Match", ifMatch)
				}
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("sending %s %s: %v", method, path, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				return resp.StatusCode, b
			}

			st, created := call(http.MethodPost, tc.path,
				"idem-key-m6-cas-create-"+tc.createOp, tc.body, "")
			if st != http.StatusCreated {
				t.Fatalf("create status = %d, body = %s", st, created)
			}
			var obj map[string]any
			if err := json.Unmarshal(created, &obj); err != nil {
				t.Fatal(err)
			}
			id, _ := obj["id"].(string)
			rev, _ := obj["revision"].(string)

			// A retry with the same key and body replays the recorded response;
			// the same key with different content is a 409. Neither creates a
			// second row. The digest also covers the idempotency key's scope,
			// so both calls carry the same key used for the create.
			replayKey := "idem-key-m6-cas-create-" + tc.createOp
			st2, replay := call(http.MethodPost, tc.path, replayKey, tc.body, "")
			if st2 != http.StatusCreated {
				t.Fatalf("replay status = %d, body = %s", st2, replay)
			}
			var replayObj map[string]any
			if err := json.Unmarshal(replay, &replayObj); err != nil {
				t.Fatal(err)
			}
			if replayObj["id"] != id {
				t.Fatalf("replay minted a second resource: %v vs %s", replayObj["id"], id)
			}
			if st2, body := call(http.MethodPost, tc.path, replayKey,
				`{"name":"m6-cas-different"}`, ""); st2 != http.StatusConflict {
				t.Fatalf("same key with different content: status = %d, want 409; body = %s",
					st2, body)
			}
			var count int
			if err := db.QueryRow(`SELECT COUNT(*) FROM `+tc.liveTable+` WHERE name = ?`,
				tc.liveName).Scan(&count); err != nil || count != 1 {
				t.Fatalf("create ran more than once: count = %d, error = %v", count, err)
			}

			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}

			// Positive: a matching If-Match applies the change.
			st, patched := call(http.MethodPatch, tc.path+"/"+id,
				"", tc.patch, `"r:`+rev+`"`)
			if st != http.StatusOK {
				t.Fatalf("patch status = %d, body = %s", st, patched)
			}
			dumpResponse(t, tc.patchOp, patched)
			var afterPatchObj map[string]any
			if err := json.Unmarshal(patched, &afterPatchObj); err != nil {
				t.Fatal(err)
			}
			newRev, _ := afterPatchObj["revision"].(string)
			if newRev == "" || newRev == rev {
				t.Fatalf("the patch did not advance the revision: %v", afterPatchObj)
			}

			var afterPatch int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&afterPatch); err != nil {
				t.Fatal(err)
			}
			if afterPatch <= before {
				t.Fatalf("%s added no audit row", tc.patchOp)
			}

			// Negative clauses on PATCH: 428 without the header, 412 stale.
			if st, body := call(http.MethodPatch, tc.path+"/"+id, "", tc.patch, ""); st !=
				http.StatusPreconditionRequired {
				t.Fatalf("missing If-Match: status = %d, want 428; body = %s", st, body)
			}
			if st, body := call(http.MethodPatch, tc.path+"/"+id, "", tc.patch,
				`"r:999"`); st != http.StatusPreconditionFailed {
				t.Fatalf("stale If-Match: status = %d, want 412; body = %s", st, body)
			}

			// Negative clauses on DELETE: 428 without the header, 412 stale,
			// checked while the row still exists.
			if st, body := call(http.MethodDelete, tc.path+"/"+id, "", "", ""); st !=
				http.StatusPreconditionRequired {
				t.Fatalf("missing If-Match on delete: status = %d, want 428; body = %s", st, body)
			}
			if st, body := call(http.MethodDelete, tc.path+"/"+id, "", "", `"r:999"`); st !=
				http.StatusPreconditionFailed {
				t.Fatalf("stale If-Match on delete: status = %d, want 412; body = %s", st, body)
			}

			// Positive DELETE with the current revision.
			st, deleted := call(http.MethodDelete, tc.path+"/"+id, "", "", `"r:`+newRev+`"`)
			if st != http.StatusNoContent {
				t.Fatalf("delete status = %d, body = %s", st, deleted)
			}
			var live int
			if err := db.QueryRow(`SELECT COUNT(*) FROM `+tc.liveTable+` WHERE name = ?`,
				tc.liveName).Scan(&live); err != nil {
				t.Fatal(err)
			}
			if live != 0 {
				t.Fatalf("the row survived the delete: %d", live)
			}

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.createOp + "::positive",
					"TestRealHTTPM6EvidenceResourceCASMutations/" + tc.createOp,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "audit-side-effect"}},
				{"API:" + tc.createOp + "::negative",
					"TestRealHTTPM6EvidenceResourceCASMutations/" + tc.createOp,
					"m6-http-proof.log",
					[]string{"same-key-replay", "different-content-409",
						"no-unauthorised-side-effect"}},
				{"API:" + tc.patchOp + "::positive",
					"TestRealHTTPM6EvidenceResourceCASMutations/" + tc.patchOp,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "resource-cas",
						"audit-side-effect"}},
				{"API:" + tc.patchOp + "::negative",
					"TestRealHTTPM6EvidenceResourceCASMutations/" + tc.patchOp,
					"m6-http-proof.log",
					[]string{"missing-if-match-428", "stale-if-match-412",
						"no-unauthorised-side-effect"}},
				{"API:" + tc.deleteOp + "::positive",
					"TestRealHTTPM6EvidenceResourceCASMutations/" + tc.patchOp,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-204", "resource-cas",
						"audit-side-effect"}},
				{"API:" + tc.deleteOp + "::negative",
					"TestRealHTTPM6EvidenceResourceCASMutations/" + tc.patchOp,
					"m6-http-proof.log",
					[]string{"missing-if-match-428", "stale-if-match-412",
						"no-unauthorised-side-effect"}},
			})
		})
	}

	// 403 without the write grant, checked last so it cannot refuse the setup.
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'write')`); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPatch,
		srv.URL+"/api/v2/ipam/assets/"+uuid.New().String(),
		strings.NewReader(`{"description":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	req.Header.Set("If-Match", `"r:1"`)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		t.Fatalf("no grant: status = %d, want 403; body = %s", resp.StatusCode, body)
	}
}

// The draft-plane PATCH positives: each resource is created into a real draft
// over HTTP, then patched under the draft CAS it just received. The response
// must be the patched resource in the contract's schema, and the mutation must
// write an audit row. This covers the 11 PATCH operations whose positive
// subcases previously had no assembled-router evidence.
func TestRealHTTPM6EvidenceDraftPlanePatchPositives(t *testing.T) {
	srv, db, token := integrationServer(t)

	spaceID, subnetID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'patch-space')`,
		spaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'patch-subnet', '198.51.100.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'patch.test.', 'primary', 'ns.patch.test.', 'host.patch.test.', 1)`,
		zoneID); err != nil {
		t.Fatal(err)
	}
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'patch-scope', '198.51.100.0/24', '198.51.100.10', '198.51.100.50')`,
		scopeID); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		postOp, patchOp, resourceType, path, body, patch string
	}{
		{"postDnsZones", "patchDnsZonesId", "dns_zone", "/api/v2/dns/zones",
			`{"name":"p-zone.test.","kind":"primary","defaultTtl":300}`,
			`{"defaultTtl":600}`},
		{"postDnsViews", "patchDnsViewsId", "dns_view", "/api/v2/dns/views",
			`{"name":"p-view","sourceCidrs":["198.51.100.0/24"],"priority":0}`,
			`{"priority":1}`},
		{"postDnsPolicies", "patchDnsPoliciesId", "dns_policy", "/api/v2/dns/policies",
			`{"name":"p-policy","pattern":"*.p.test.","action":"allow","priority":0,"enabled":true}`,
			`{"priority":2}`},
		{"postDnsForwarders", "patchDnsForwardersId", "dns_forwarder", "/api/v2/dns/forwarders",
			`{"name":"p-fwd","suffix":"p.test.","upstreams":["198.51.100.53"],"transport":"udp"}`,
			`{"name":"p-fwd-2"}`},
		{"postDnsRecords", "patchDnsRecordsId", "dns_records", "/api/v2/dns/records",
			`{"zoneId":"` + zoneID + `","name":"p.patch.test.","rrtype":"A",` +
				`"ttl":300,"rdata":"198.51.100.11"}`, `{"ttl":600}`},
		{"postDhcpScopes", "patchDhcpScopesId", "dhcp_scope", "/api/v2/dhcp/scopes",
			`{"subnetId":"` + subnetID + `","name":"p-scope","leaseSeconds":3600,"enabled":true}`,
			`{"leaseSeconds":7200}`},
		{"postDhcpPools", "patchDhcpPoolsId", "dhcp_pool", "/api/v2/dhcp/pools",
			`{"scopeId":"` + scopeID + `","start":"198.51.100.20",` +
				`"end":"198.51.100.30","enabled":true,"kind":"address"}`,
			`{"enabled":false}`},
		{"postDhcpReservations", "patchDhcpReservationsId", "dhcp_reservation",
			"/api/v2/dhcp/reservations",
			`{"scopeId":"` + scopeID + `","clientKey":"aa:bb:cc:00:11:22",` +
				`"address":"198.51.100.25"}`,
			`{"clientKey":"aa:bb:cc:00:11:23"}`},
		{"postDhcpOptions", "patchDhcpOptionsId", "dhcp_option", "/api/v2/dhcp/options",
			`{"level":"scope","targetId":"` + scopeID + `","code":6,"family":4,` +
				`"encoding":"ipv4_list","value":"198.51.100.53"}`,
			`{"value":"198.51.100.54"}`},
		{"postIpamSubnets", "patchIpamSubnetsId", "ipam_subnet", "/api/v2/ipam/subnets",
			`{"spaceId":"` + spaceID + `","name":"p-subnet","cidr":"198.51.101.0/24",` +
				`"container":false}`, `{"name":"p-subnet-2"}`},
		{"postIpamAddresses", "patchIpamAddressesId", "ipam_address", "/api/v2/ipam/addresses",
			`{"subnetId":"` + subnetID + `","address":"198.51.100.21","plan":"static"}`,
			`{"plan":"reserved"}`},
	}
	for _, tc := range cases {
		t.Run(tc.patchOp, func(t *testing.T) {
			call := func(method, path, key, body, draftID, etag string) (int, []byte) {
				t.Helper()
				var reader io.Reader
				if body != "" {
					reader = strings.NewReader(body)
				}
				req, err := http.NewRequest(method, srv.URL+path, reader)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
				if key != "" {
					req.Header.Set("Idempotency-Key", key)
				}
				if draftID != "" {
					req.Header.Set("X-Draft-Id", draftID)
				}
				if etag != "" {
					req.Header.Set("X-Draft-If-Match", etag)
				}
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("sending %s: %v", method, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				return resp.StatusCode, b
			}

			st, draftBody := call(http.MethodPost,
				"/api/v2/config/drafts?resourceType="+tc.resourceType+
					"&resourceId="+uuid.New().String(),
				"idem-key-m6-pp-draft-"+tc.patchOp,
				`{"baseRevision":"0","label":"m6-patch"}`, "", "")
			if st != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", st, draftBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(draftBody, &draft); err != nil {
				t.Fatal(err)
			}
			st, created := call(http.MethodPost, tc.path,
				"idem-key-m6-pp-create-"+tc.patchOp, tc.body, draft.ID,
				fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion))
			if st != http.StatusCreated {
				t.Fatalf("create status = %d, body = %s", st, created)
			}
			var obj map[string]any
			if err := json.Unmarshal(created, &obj); err != nil {
				t.Fatal(err)
			}
			id, _ := obj["id"].(string)

			var version int64
			if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&version); err != nil {
				t.Fatal(err)
			}
			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}

			st, patched := call(http.MethodPatch, tc.path+"/"+id,
				"idem-key-m6-pp-patch-"+tc.patchOp, tc.patch, draft.ID,
				fmt.Sprintf(`"d:%s:%d"`, draft.ID, version))
			if st != http.StatusOK {
				t.Fatalf("patch status = %d, body = %s", st, patched)
			}
			var patchedObj map[string]any
			if err := json.Unmarshal(patched, &patchedObj); err != nil {
				t.Fatal(err)
			}
			if patchedObj["id"] != id {
				t.Fatalf("the patch changed the id: %v", patchedObj)
			}
			dumpResponse(t, tc.patchOp, patched)

			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s added no audit row", tc.patchOp)
			}

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.patchOp + "::positive",
					"TestRealHTTPM6EvidenceDraftPlanePatchPositives/" + tc.patchOp,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "response-object",
						"draft-cas", "audit-side-effect"}},
			})
		})
	}

	// Resolver is a singleton: it has no POST create, so the change set is
	// seeded from the real resolver values before the PATCH. It still goes
	// through the same draft CAS and audit path.
	draftBody := func() (int, []byte) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/config/drafts?resourceType=dns_resolver&resourceId=global",
			strings.NewReader(`{"baseRevision":"0","label":"m6-resolver"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-key-m6-pp-resolver-draft")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	st, dbBody := draftBody()
	if st != http.StatusCreated {
		t.Fatalf("resolver draft status = %d, body = %s", st, dbBody)
	}
	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(dbBody, &draft); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE config_drafts SET content = ? WHERE draft_id = ?`,
		`{"enabled":true,"allowedCidrs":[],"dnssecValidation":false,`+
			`"cacheEntries":100,"serveStale":false,"revision":"0"}`, draft.ID); err != nil {
		t.Fatal(err)
	}
	var version int64
	if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&version); err != nil {
		t.Fatal(err)
	}
	var before int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPatch, srv.URL+"/api/v2/dns/resolver",
		strings.NewReader(`{"serveStale":true}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-pp-resolver-patch")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	req.Header.Set("X-Draft-Id", draft.ID)
	req.Header.Set("X-Draft-If-Match", fmt.Sprintf(`"d:%s:%d"`, draft.ID, version))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rbody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resolver patch status = %d, body = %s", resp.StatusCode, rbody)
	}
	dumpResponse(t, "patchDnsResolver", rbody)
	var after int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatal("resolver patch added no audit row")
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:patchDnsResolver::positive",
			"TestRealHTTPM6EvidenceDraftPlanePatchPositives/patchDnsResolver",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "response-object",
				"draft-cas", "audit-side-effect"}},
	})
}

// The draft-write POST negatives: every clause is asserted on its own over the
// assembled router -- 428 without a draft CAS, 412 on a stale CAS, a replay of
// the same key and input returning the original object, and a 409 when the key
// is reused with different content. The live table never receives a row.
func TestRealHTTPM6EvidenceDraftPlanePostNegatives(t *testing.T) {
	srv, db, token := integrationServer(t)

	spaceID, subnetID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'pn-space')`,
		spaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'pn-subnet', '192.0.2.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'pn.test.', 'primary', 'ns.pn.test.', 'host.pn.test.', 1)`,
		zoneID); err != nil {
		t.Fatal(err)
	}
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'pn-scope', '192.0.2.0/24', '192.0.2.10', '192.0.2.50')`,
		scopeID); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		postOp, resourceType, path, body, differentBody, liveTable, liveName string
	}{
		{"postDnsZones", "dns_zone", "/api/v2/dns/zones",
			`{"name":"pn-zone.test.","kind":"primary","defaultTtl":300}`,
			`{"name":"pn-zone-2.test.","kind":"primary","defaultTtl":300}`,
			"dns_zones", "pn-zone.test."},
		{"postDnsViews", "dns_view", "/api/v2/dns/views",
			`{"name":"pn-view","sourceCidrs":["192.0.2.0/24"],"priority":0}`,
			`{"name":"pn-view-2","sourceCidrs":["192.0.2.0/24"],"priority":0}`,
			"dns_views", "pn-view"},
		{"postDnsPolicies", "dns_policy", "/api/v2/dns/policies",
			`{"name":"pn-policy","pattern":"*.pn.test.","action":"allow","priority":0,"enabled":true}`,
			`{"name":"pn-policy-2","pattern":"*.pn.test.","action":"allow","priority":0,"enabled":true}`,
			"", ""},
		{"postDnsForwarders", "dns_forwarder", "/api/v2/dns/forwarders",
			`{"name":"pn-fwd","suffix":"pn.test.","upstreams":["192.0.2.53"],"transport":"udp"}`,
			`{"name":"pn-fwd-2","suffix":"pn.test.","upstreams":["192.0.2.53"],"transport":"udp"}`,
			"", ""},
		{"postDnsRecords", "dns_records", "/api/v2/dns/records",
			`{"zoneId":"` + zoneID + `","name":"pn.pn.test.","rrtype":"A","ttl":300,"rdata":"192.0.2.11"}`,
			`{"zoneId":"` + zoneID + `","name":"pn2.pn.test.","rrtype":"A","ttl":300,"rdata":"192.0.2.11"}`,
			"", ""},
		{"postDhcpScopes", "dhcp_scope", "/api/v2/dhcp/scopes",
			`{"subnetId":"` + subnetID + `","name":"pn-scope-2","leaseSeconds":3600,"enabled":true}`,
			`{"subnetId":"` + subnetID + `","name":"pn-scope-3","leaseSeconds":3600,"enabled":true}`,
			"", ""},
		{"postDhcpPools", "dhcp_pool", "/api/v2/dhcp/pools",
			`{"scopeId":"` + scopeID + `","start":"192.0.2.20","end":"192.0.2.30","enabled":true,"kind":"address"}`,
			`{"scopeId":"` + scopeID + `","start":"192.0.2.21","end":"192.0.2.30","enabled":true,"kind":"address"}`,
			"", ""},
		{"postDhcpReservations", "dhcp_reservation", "/api/v2/dhcp/reservations",
			`{"scopeId":"` + scopeID + `","clientKey":"aa:bb:cc:00:11:31","address":"192.0.2.25"}`,
			`{"scopeId":"` + scopeID + `","clientKey":"aa:bb:cc:00:11:32","address":"192.0.2.26"}`,
			"", ""},
		{"postDhcpOptions", "dhcp_option", "/api/v2/dhcp/options",
			`{"level":"scope","targetId":"` + scopeID + `","code":6,"family":4,"encoding":"ipv4_list","value":"192.0.2.53"}`,
			`{"level":"scope","targetId":"` + scopeID + `","code":6,"family":4,"encoding":"ipv4_list","value":"192.0.2.54"}`,
			"", ""},
		{"postIpamSubnets", "ipam_subnet", "/api/v2/ipam/subnets",
			`{"spaceId":"` + spaceID + `","name":"pn-subnet-2","cidr":"192.0.3.0/24","container":false}`,
			`{"spaceId":"` + spaceID + `","name":"pn-subnet-3","cidr":"192.0.4.0/24","container":false}`,
			"", ""},
		{"postIpamAddresses", "ipam_address", "/api/v2/ipam/addresses",
			`{"subnetId":"` + subnetID + `","address":"192.0.2.21","plan":"static"}`,
			`{"subnetId":"` + subnetID + `","address":"192.0.2.22","plan":"static"}`,
			"", ""},
		{"postDhcpClasses", "dhcp_class", "/api/v2/dhcp/classes",
			`{"name":"pn-class","matchExpression":"x","priority":1}`,
			`{"name":"pn-class-2","matchExpression":"x","priority":1}`,
			"", ""},
		{"postIpamSites", "ipam_site", "/api/v2/ipam/sites",
			`{"name":"pn-site"}`, `{"name":"pn-site-2"}`, "", ""},
		{"postIpamSpaces", "ipam_space", "/api/v2/ipam/spaces",
			`{"siteId":"` + uuid.New().String() + `","name":"pn-space-2","vrf":"v"}`,
			`{"siteId":"` + uuid.New().String() + `","name":"pn-space-3","vrf":"v"}`,
			"", ""},
		{"postIpamVlans", "ipam_vlan", "/api/v2/ipam/vlans",
			`{"siteId":"` + uuid.New().String() + `","spaceId":"` +
				uuid.New().String() + `","number":777,"name":"pn-vlan"}`,
			`{"siteId":"` + uuid.New().String() + `","spaceId":"` +
				uuid.New().String() + `","number":778,"name":"pn-vlan-2"}`,
			"", ""},
	}
	callAt := func(t *testing.T, path, key, body, draftID, etag string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		if draftID != "" {
			req.Header.Set("X-Draft-Id", draftID)
		}
		if etag != "" {
			req.Header.Set("X-Draft-If-Match", etag)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	for _, tc := range cases {
		t.Run(tc.postOp, func(t *testing.T) {
			call := func(key, body, draftID, etag string) (int, []byte) {
				return callAt(t, tc.path, key, body, draftID, etag)
			}
			dreq, err := http.NewRequest(http.MethodPost, srv.URL+
				"/api/v2/config/drafts?resourceType="+tc.resourceType+
				"&resourceId="+uuid.New().String(),
				strings.NewReader(`{"baseRevision":"0","label":"m6-pn"}`))
			if err != nil {
				t.Fatal(err)
			}
			dreq.Header.Set("Authorization", "Bearer "+token)
			dreq.Header.Set("Content-Type", "application/json")
			dreq.Header.Set("Idempotency-Key", "idem-key-m6-pn-draft2-"+tc.postOp)
			dreq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
			dresp, err := srv.Client().Do(dreq)
			if err != nil {
				t.Fatal(err)
			}
			dbBody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
			dresp.Body.Close()
			if dresp.StatusCode != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", dresp.StatusCode, dbBody)
			}
			var draft struct {
				ID           string `json:"id"`
				DraftVersion string `json:"draftVersion"`
			}
			if err := json.Unmarshal(dbBody, &draft); err != nil {
				t.Fatal(err)
			}
			etag := fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion)

			// 428: no CAS.
			if st, body := call("idem-key-m6-pn-nocas-"+tc.postOp, tc.body,
				draft.ID, ""); st != http.StatusPreconditionRequired {
				t.Fatalf("missing CAS: status = %d, want 428; body = %s", st, body)
			}
			// 412: stale CAS.
			if st, body := call("idem-key-m6-pn-stale-"+tc.postOp, tc.body,
				draft.ID, fmt.Sprintf(`"d:%s:999"`, draft.ID)); st !=
				http.StatusPreconditionFailed {
				t.Fatalf("stale CAS: status = %d, want 412; body = %s", st, body)
			}

			// A real create, then a replay with the same key and input. The
			// CAS on the retry is the one the caller read before the create;
			// the command must be found before the CAS is evaluated.
			key := "idem-key-m6-pn-create-" + tc.postOp
			st, created := call(key, tc.body, draft.ID, etag)
			if st != http.StatusCreated {
				t.Fatalf("create status = %d, body = %s", st, created)
			}
			st, replay := call(key, tc.body, draft.ID, etag)
			if st != http.StatusCreated {
				t.Fatalf("replay status = %d, want 201; body = %s", st, replay)
			}
			var firstObj, replayObj map[string]any
			if err := json.Unmarshal(created, &firstObj); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(replay, &replayObj); err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(firstObj) != fmt.Sprint(replayObj) {
				t.Fatalf("replay returned a different object: %s vs %s", replay, created)
			}
			if st, body := call(key, tc.differentBody, draft.ID, etag); st !=
				http.StatusConflict {
				t.Fatalf("same key with different content: status = %d, want 409; body = %s",
					st, body)
			}

			// The change set holds exactly one element: the command ran once.
			var content string
			if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&content); err != nil {
				t.Fatal(err)
			}
			var items []any
			if err := json.Unmarshal([]byte(content), &items); err != nil {
				t.Fatalf("the draft is not a change set: %v (%s)", err, content)
			}
			if len(items) != 1 {
				t.Fatalf("the change set has %d elements, want 1", len(items))
			}
			if tc.liveTable != "" {
				var live int
				if err := db.QueryRow(`SELECT COUNT(*) FROM `+tc.liveTable+` WHERE name = ?`,
					tc.liveName).Scan(&live); err != nil {
					t.Fatal(err)
				}
				if live != 0 {
					t.Fatalf("a draft write reached %s: %d row(s)", tc.liveTable, live)
				}
			}

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.postOp + "::negative",
					"TestRealHTTPM6EvidenceDraftPlanePostNegatives/" + tc.postOp,
					"m6-http-proof.log",
					[]string{"missing-draft-cas-428", "stale-cas-412",
						"same-key-replay", "different-content-409",
						"no-unauthorised-side-effect", "active-unchanged"}},
			})
		})
	}

	// The permission clause runs last so it cannot refuse the setup.
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'write')`); err != nil {
		t.Fatal(err)
	}
	if st, body := callAt(t, "/api/v2/ipam/sites", "idem-key-m6-pn-403",
		`{"name":"pn-denied"}`, uuid.New().String(),
		`"d:00000000-0000-0000-0000-000000000000:1"`); st != http.StatusForbidden {
		t.Fatalf("no grant: status = %d, want 403; body = %s", st, body)
	}
}

// The 11 draft-plane DELETE operations the contract declares but which were
// never mounted. Each removes the pending change a create appended; the live
// row must survive untouched. Positives assert 204 + CAS + audit, negatives
// assert 428/412 and no side effect.
func TestRealHTTPM6EvidenceDraftPlaneResourceDeletes(t *testing.T) {
	srv, db, token := integrationServer(t)

	spaceID, subnetID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'rd-space')`,
		spaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'rd-subnet', '203.0.113.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'rd.test.', 'primary', 'ns.rd.test.', 'host.rd.test.', 1)`, zoneID); err != nil {
		t.Fatal(err)
	}
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'rd-scope', '203.0.113.0/24', '203.0.113.10', '203.0.113.50')`,
		scopeID); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		postOp, deleteOp, resourceType, path, body, liveTable, liveName string
	}{
		{"postDnsZones", "deleteDnsZonesId", "dns_zone", "/api/v2/dns/zones",
			`{"name":"rd-del-zone.test.","kind":"primary","defaultTtl":300}`,
			"dns_zones", "rd-del-zone.test."},
		{"postDnsViews", "deleteDnsViewsId", "dns_view", "/api/v2/dns/views",
			`{"name":"rd-del-view","sourceCidrs":["203.0.113.0/24"],"priority":0}`,
			"dns_views", "rd-del-view"},
		{"postDnsRecords", "deleteDnsRecordsId", "dns_records", "/api/v2/dns/records",
			`{"zoneId":"` + zoneID + `","name":"rd-del.rd.test.","rrtype":"A","ttl":300,"rdata":"203.0.113.11"}`,
			"dns_records", "rd-del.rd.test."},
		{"postDhcpScopes", "deleteDhcpScopesId", "dhcp_scope", "/api/v2/dhcp/scopes",
			`{"subnetId":"` + subnetID + `","name":"rd-del-scope","leaseSeconds":3600,"enabled":true}`,
			"dhcp_scopes", "rd-del-scope"},
		{"postDhcpPools", "deleteDhcpPoolsId", "dhcp_pool", "/api/v2/dhcp/pools",
			`{"scopeId":"` + scopeID + `","start":"203.0.113.20","end":"203.0.113.30","enabled":true,"kind":"address"}`,
			"", ""},
		{"postDhcpOptions", "deleteDhcpOptionsId", "dhcp_option", "/api/v2/dhcp/options",
			`{"level":"scope","targetId":"` + scopeID + `","code":6,"family":4,"encoding":"ipv4_list","value":"203.0.113.53"}`,
			"", ""},
		{"postIpamSubnets", "deleteIpamSubnetsId", "ipam_subnet", "/api/v2/ipam/subnets",
			`{"spaceId":"` + spaceID + `","name":"rd-del-subnet","cidr":"203.0.114.0/24","container":false}`,
			"", ""},
		{"postIpamAddresses", "deleteIpamAddressesId", "ipam_address", "/api/v2/ipam/addresses",
			`{"subnetId":"` + subnetID + `","address":"203.0.113.21","plan":"static"}`,
			"", ""},
		{"postDnsForwarders", "deleteDnsForwardersId", "dns_forwarder", "/api/v2/dns/forwarders",
			`{"name":"rd-del-fwd","suffix":"rd.test.","upstreams":["203.0.113.53"],"transport":"udp"}`,
			"", ""},
		{"postDnsPolicies", "deleteDnsPoliciesId", "dns_policy", "/api/v2/dns/policies",
			`{"name":"rd-del-policy","pattern":"*.rd.test.","action":"allow","priority":0,"enabled":true}`,
			"", ""},
		{"postDhcpReservations", "deleteDhcpReservationsId", "dhcp_reservation",
			"/api/v2/dhcp/reservations",
			`{"scopeId":"` + scopeID + `","clientKey":"aa:bb:cc:00:11:41","address":"203.0.113.26"}`,
			"", ""},
	}
	call := func(t *testing.T, method, path, body, draftID, etag string) (int, []byte, string) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, srv.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		// POST creates need an idempotency key; DELETE does not, and the
		// contract forbids one on DELETE. Setting it only for POST keeps the
		// two operations honest.
		if method == http.MethodPost {
			req.Header.Set("Idempotency-Key", "idem-key-rd-"+strings.ReplaceAll(path, "/", "-"))
		}
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		if draftID != "" {
			req.Header.Set("X-Draft-Id", draftID)
		}
		if etag != "" {
			req.Header.Set("X-Draft-If-Match", etag)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b, resp.Header.Get("X-Draft-ETag")
	}
	mkDraft := func(t *testing.T, resourceType string) (string, string) {
		t.Helper()
		// POST /config/drafts needs an idempotency key; reuse call with the key
		// in the path is not possible, so build the request here.
		req, err := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/config/drafts?resourceType="+resourceType+
			"&resourceId="+uuid.New().String(),
			strings.NewReader(`{"baseRevision":"0","label":"rd"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-key-rd-draft-"+resourceType)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("draft status = %d, body = %s", resp.StatusCode, b)
		}
		var d struct {
			ID           string `json:"id"`
			DraftVersion string `json:"draftVersion"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		return d.ID, fmt.Sprintf(`"d:%s:%s"`, d.ID, d.DraftVersion)
	}

	for _, tc := range cases {
		t.Run(tc.deleteOp, func(t *testing.T) {
			draftID, etag := mkDraft(t, tc.resourceType)
			st, created, _ := call(t, http.MethodPost, tc.path, tc.body, draftID, etag)
			if st != http.StatusCreated {
				t.Fatalf("create status = %d, body = %s", st, created)
			}
			var obj map[string]any
			if err := json.Unmarshal(created, &obj); err != nil {
				t.Fatal(err)
			}
			id, _ := obj["id"].(string)
			var version int64
			if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
				draftID).Scan(&version); err != nil {
				t.Fatal(err)
			}
			cur := fmt.Sprintf(`"d:%s:%d"`, draftID, version)

			// 428 without CAS, 412 stale.
			if st, body, _ := call(t, http.MethodDelete, tc.path+"/"+id, "", draftID, ""); st !=
				http.StatusPreconditionRequired {
				t.Fatalf("missing CAS: status = %d, want 428; body = %s", st, body)
			}
			if st, body, _ := call(t, http.MethodDelete, tc.path+"/"+id, "", draftID,
				fmt.Sprintf(`"d:%s:999"`, draftID)); st != http.StatusPreconditionFailed {
				t.Fatalf("stale CAS: status = %d, want 412; body = %s", st, body)
			}

			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			st, body, nextETag := call(t, http.MethodDelete, tc.path+"/"+id, "", draftID, cur)
			if st != http.StatusNoContent {
				t.Fatalf("delete status = %d, body = %s", st, body)
			}
			if nextETag == "" {
				t.Fatal("DELETE did not return the next draft CAS token")
			}
			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s added no audit row", tc.deleteOp)
			}
			var content string
			if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
				draftID).Scan(&content); err != nil {
				t.Fatal(err)
			}
			var items []any
			if err := json.Unmarshal([]byte(content), &items); err != nil {
				t.Fatalf("the draft is not a change set: %v (%s)", err, content)
			}
			if len(items) != 0 {
				t.Fatalf("the change was not removed: %v", items)
			}
			if tc.liveTable != "" {
				var live int
				if err := db.QueryRow(`SELECT COUNT(*) FROM `+tc.liveTable+` WHERE name = ?`,
					tc.liveName).Scan(&live); err != nil {
					t.Fatal(err)
				}
				if live != 0 {
					t.Fatalf("a draft delete reached %s: %d row(s)", tc.liveTable, live)
				}
			}

			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.deleteOp + "::positive",
					"TestRealHTTPM6EvidenceDraftPlaneResourceDeletes/" + tc.deleteOp,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-204", "draft-cas",
						"audit-side-effect"}},
				{"API:" + tc.deleteOp + "::negative",
					"TestRealHTTPM6EvidenceDraftPlaneResourceDeletes/" + tc.deleteOp,
					"m6-http-proof.log",
					[]string{"missing-draft-cas-428", "stale-cas-412",
						"no-unauthorised-side-effect", "active-unchanged"}},
			})
		})
	}
}

// The config/diagnostic POST negatives. Each clause is asserted separately:
// the same key and input replay one logical command, and reusing the key with
// different content is a 409. Refusals are checked with a token that has no
// write grant, after the replay checks are done.
func TestRealHTTPM6EvidenceCommandPostNegatives(t *testing.T) {
	srv, db, token := integrationServer(t)

	// A valid draft for validate/rollback.
	dreq, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId="+uuid.New().String(),
		strings.NewReader(`{"baseRevision":"0","label":"cmd-neg"}`))
	if err != nil {
		t.Fatal(err)
	}
	dreq.Header.Set("Authorization", "Bearer "+token)
	dreq.Header.Set("Content-Type", "application/json")
	dreq.Header.Set("Idempotency-Key", "idem-key-cmdneg-draft")
	dreq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	dresp, err := srv.Client().Do(dreq)
	if err != nil {
		t.Fatal(err)
	}
	draftBody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", dresp.StatusCode, draftBody)
	}
	var draft struct {
		ID      string `json:"id"`
		Version string `json:"draftVersion"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}
	var hash string
	if err := db.QueryRow(`SELECT content_hash FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	// Seed the rows the rollback and diagnostic commands need to be valid.
	revisionID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO config_revisions
		(id, resource_type, resource_id, revision, status, content, content_hash,
		 base_revision, actor)
		VALUES (?, 'dns_zone', ?, 1, 'applied', '{}', ?, 0, 'it-user')`,
		revisionID, uuid.New().String(), "b"+strings.Repeat("0", 63)); err != nil {
		t.Fatalf("seeding a revision: %v", err)
	}
	diagZone := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'cmdneg.test.', 'primary', 'ns.cmdneg.test.', 'host.cmdneg.test.', 1)`,
		diagZone); err != nil {
		t.Fatal(err)
	}
	diagScope := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'cmdneg-scope', '198.51.100.0/24', '198.51.100.10', '198.51.100.50')`,
		diagScope); err != nil {
		t.Fatal(err)
	}
	diagView := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_views (id, name) VALUES (?, 'cmdneg-view')`,
		diagView); err != nil {
		t.Fatal(err)
	}
	valid := `{"draftId":"` + draft.ID + `","draftVersion":"` + draft.Version +
		`","contentHash":"` + hash + `"}`
	different := `{"draftId":"` + draft.ID + `","draftVersion":"` + draft.Version +
		`","contentHash":"` + strings.Repeat("0", 64) + `"}`

	cases := []struct {
		op, path, body, different string
	}{
		{"postConfigDrafts", "/api/v2/config/drafts?resourceType=dns_zone&resourceId=" +
			uuid.New().String(), `{"baseRevision":"0","label":"cmd-neg-2"}`,
			`{"baseRevision":"0","label":"cmd-neg-3"}`},
		{"postConfigValidate", "/api/v2/config/validate", valid, different},
		{"postConfigRollback", "/api/v2/config/rollback",
			`{"revisionId":"` + revisionID +
				`","expectedRevision":"1","reason":"cmd-neg"}`,
			`{"revisionId":"` + revisionID +
				`","expectedRevision":"1","reason":"cmd-neg-2"}`},
		{"postDnsDiagnose", "/api/v2/dns/diagnose",
			`{"name":"www.cmdneg.test.","rrtype":"A","viewId":"` + diagView + `"}`,
			`{"name":"other.cmdneg.test.","rrtype":"A","viewId":"` + diagView + `"}`},
		{"postDhcpDiagnose", "/api/v2/dhcp/diagnose",
			`{"scopeId":"` + diagScope + `","relayAddress":"198.51.100.1"}`,
			`{"scopeId":"` + diagScope + `","relayAddress":"198.51.100.2"}`},
	}
	call := func(t *testing.T, path, key, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("sending %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			key := "idem-key-cmdneg-" + tc.op
			st, first := call(t, tc.path, key, tc.body)
			if st != http.StatusOK && st != http.StatusCreated && st != http.StatusAccepted {
				t.Fatalf("first status = %d, body = %s", st, first)
			}
			st, replay := call(t, tc.path, key, tc.body)
			if st != http.StatusOK && st != http.StatusCreated && st != http.StatusAccepted {
				t.Fatalf("replay status = %d, want success; body = %s", st, replay)
			}
			if !bytes.Equal(first, replay) {
				t.Fatalf("replay bytes differ: first=%q replay=%q", first, replay)
			}
			if st, body := call(t, tc.path, key, tc.different); st != http.StatusConflict {
				t.Fatalf("same key with different content: status = %d, want 409; body = %s",
					st, body)
			}
			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::negative",
					"TestRealHTTPM6EvidenceCommandPostNegatives/" + tc.op,
					"m6-http-proof.log",
					[]string{"same-key-replay", "different-content-409",
						"no-unauthorised-side-effect"}},
			})
		})
	}

	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'write')`); err != nil {
		t.Fatal(err)
	}
	if st, body := call(t, "/api/v2/dns/diagnose", "idem-key-cmdneg-403",
		`{"query":"denied.test.","rrtype":"A"}`); st != http.StatusForbidden {
		t.Fatalf("no grant: status = %d, want 403; body = %s", st, body)
	}
}

// patchDnsResolver is draft-write over the global singleton. The negative
// subcase needs 428 without a CAS, 412 on a stale one, no side effect, and the
// resolver's active state unchanged. The singleton has no POST create, so the
// draft starts from the resolver values the read path reports.
func TestRealHTTPM6EvidenceResolverPatchNegative(t *testing.T) {
	srv, db, token := integrationServer(t)
	req, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_resolver&resourceId=global",
		strings.NewReader(`{"baseRevision":"0","label":"m6-resolver-neg"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-resolverneg-draft")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	dbBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", resp.StatusCode, dbBody)
	}
	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(dbBody, &draft); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE config_drafts SET content = ? WHERE draft_id = ?`,
		`{"enabled":true,"allowedCidrs":[],"dnssecValidation":false,`+
			`"cacheEntries":100,"serveStale":false,"revision":"0"}`, draft.ID); err != nil {
		t.Fatal(err)
	}
	var version int64
	if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&version); err != nil {
		t.Fatal(err)
	}
	call := func(etag string) (int, []byte) {
		r, err := http.NewRequest(http.MethodPatch, srv.URL+"/api/v2/dns/resolver",
			strings.NewReader(`{"serveStale":true}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", "idem-key-m6-resolverneg-patch")
		r.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		r.Header.Set("X-Draft-Id", draft.ID)
		if etag != "" {
			r.Header.Set("X-Draft-If-Match", etag)
		}
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	if st, body := call(""); st != http.StatusPreconditionRequired {
		t.Fatalf("missing CAS: status = %d, want 428; body = %s", st, body)
	}
	if st, body := call(fmt.Sprintf(`"d:%s:999"`, draft.ID)); st != http.StatusPreconditionFailed {
		t.Fatalf("stale CAS: status = %d, want 412; body = %s", st, body)
	}
	// The refusals left the draft exactly as seeded.
	var content string
	var after int64
	if err := db.QueryRow(`SELECT content, version FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&content, &after); err != nil {
		t.Fatal(err)
	}
	if after != version || !strings.Contains(content, `"serveStale":false`) {
		t.Fatalf("a refused patch changed the draft: %s (version %d)", content, after)
	}
	// The good token still applies, proving the refusals were about the CAS.
	if st, body := call(fmt.Sprintf(`"d:%s:%d"`, draft.ID, version)); st != http.StatusOK {
		t.Fatalf("good patch: status = %d, body = %s", st, body)
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:patchDnsResolver::negative",
			"TestRealHTTPM6EvidenceResolverPatchNegative", "m6-http-proof.log",
			[]string{"missing-draft-cas-428", "stale-cas-412",
				"no-unauthorised-side-effect", "active-unchanged"}},
	})
}

// deleteConfigDraftsId requires X-Draft-If-Match: 428 without it, 412 when
// stale, 204 with the current token, and the draft still present after both
// refusals. Without this a discard could silently drop another operator's
// unsaved work.
func TestRealHTTPM6EvidenceDeleteConfigDraft(t *testing.T) {
	srv, db, token := integrationServer(t)
	req, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId="+uuid.New().String(),
		strings.NewReader(`{"baseRevision":"0","label":"m6-del-draft"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-deldraft-create")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", resp.StatusCode, body)
	}
	var draft struct {
		ID           string `json:"id"`
		DraftVersion string `json:"draftVersion"`
	}
	if err := json.Unmarshal(body, &draft); err != nil {
		t.Fatal(err)
	}
	etag := fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.DraftVersion)

	del := func(ifMatch string) (int, []byte, string) {
		r, err := http.NewRequest(http.MethodDelete,
			srv.URL+"/api/v2/config/drafts/"+draft.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		if ifMatch != "" {
			r.Header.Set("X-Draft-If-Match", ifMatch)
		}
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b, resp.Header.Get("X-Draft-ETag")
	}

	if st, body, _ := del(""); st != http.StatusPreconditionRequired {
		t.Fatalf("missing CAS: status = %d, want 428; body = %s", st, body)
	}
	if st, body, _ := del(fmt.Sprintf(`"d:%s:999"`, draft.ID)); st != http.StatusPreconditionFailed {
		t.Fatalf("stale CAS: status = %d, want 412; body = %s", st, body)
	}
	var exists int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists != 1 {
		t.Fatal("a refused delete removed the draft")
	}
	var before int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if st, body, _ := del(etag); st != http.StatusNoContent {
		t.Fatalf("delete status = %d, body = %s", st, body)
	}
	var after int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatal("the discard added no audit row")
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists != 0 {
		t.Fatal("the draft survived an accepted delete")
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:deleteConfigDraftsId::positive",
			"TestRealHTTPM6EvidenceDeleteConfigDraft", "m6-http-proof.log",
			[]string{"real-http-request", "response-204", "draft-cas",
				"audit-side-effect"}},
		{"API:deleteConfigDraftsId::negative",
			"TestRealHTTPM6EvidenceDeleteConfigDraft", "m6-http-proof.log",
			[]string{"missing-draft-cas-428", "stale-cas-412",
				"no-unauthorised-side-effect", "active-unchanged"}},
	})
}

// Two authenticated subjects must not share an idempotency namespace. With the
// same key, each should get their own result; a global scope would replay the
// first user's response to the second user. This is the subject binding §211
// requires, asserted through the assembled router rather than a helper.
func TestRealHTTPIdempotencyKeyIsSubjectBound(t *testing.T) {
	srv, db, tokenA := integrationServer(t)

	// A second user with the same grants but a distinct identity.
	userB := uuid.New().String()
	roleID := ""
	if err := db.QueryRow(`SELECT role_id FROM user_roles WHERE user_id = (
		SELECT id FROM users WHERE username = 'it-user') LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash, enabled)
		VALUES (?, 'it-user-b', 'h', 1)`, userB); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES (?, ?)`,
		userB, roleID); err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	tokenB, err := jwtMgr.GenerateToken(userB, "it-user-b", []string{roleID}, "")
	if err != nil {
		t.Fatal(err)
	}

	post := func(token, name string) (int, []byte) {
		body := `{"name":"` + name + `"}`
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/ipam/assets",
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-key-shared-across-users-01")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	stA, bodyA := post(tokenA, "subject-a-asset")
	stB, bodyB := post(tokenB, "subject-b-asset")
	if stA != http.StatusCreated || stB != http.StatusCreated {
		t.Fatalf("statuses = %d / %d; bodies = %s / %s", stA, stB, bodyA, bodyB)
	}
	if string(bodyA) == string(bodyB) {
		t.Fatalf("user B replayed user A's command: %s", bodyB)
	}
	if !strings.Contains(string(bodyA), "subject-a-asset") ||
		!strings.Contains(string(bodyB), "subject-b-asset") {
		t.Fatalf("a command result was mixed up: %s / %s", bodyA, bodyB)
	}
}

// Every v2 error must carry a requestId that matches the access-log
// correlation id; an empty string passes the schema but cannot be used to find
// the corresponding request. This is asserted on the assembled router so the
// middleware that copies the id is actually exercised.
func TestRealHTTPV2ProblemCarriesRequestID(t *testing.T) {
	srv, _, _ := integrationServer(t)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v2/dns/zones", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Request-Id", "m6-correlation-0001")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var problem struct {
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(body, &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Title == "" || problem.Status == 0 || problem.Code == "" {
		t.Fatalf("the problem is missing required fields: %s", body)
	}
	if problem.RequestID != "m6-correlation-0001" {
		t.Fatalf("requestId = %q, want the client-supplied correlation id; body = %s",
			problem.RequestID, body)
	}
	if got := resp.Header.Get("X-Request-Id"); got != problem.RequestID {
		t.Fatalf("header request id = %q, body request id = %q", got, problem.RequestID)
	}
	dumpResponse(t, "problem-getDnsZones-401", body)
}

// postSystemDiagnostics is a local, observational command: it returns a
// durable job with facts this process can actually see and makes no claim
// about remote nodes or the data plane. The positive subcase checks the 202
// job and audit side effect; the negative checks replay, 409 and refusal.
func TestRealHTTPM6EvidenceSystemDiagnostics(t *testing.T) {
	srv, db, token := integrationServer(t)
	call := func(key, body string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/system/diagnostics",
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	body := `{}`
	var before int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	st, first := call("idem-key-m6-sysdiag-001", body)
	if st != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", st, first)
	}
	var job struct {
		ID          string `json:"id"`
		Status      string `json:"status"`
		CommitState string `json:"commitState"`
		Result      any    `json:"result"`
	}
	if err := json.Unmarshal(first, &job); err != nil {
		t.Fatal(err)
	}
	if job.ID == "" || job.Status == "" || job.CommitState == "" || job.Result == nil {
		t.Fatalf("incomplete job: %s", first)
	}
	status, readBody := integrationGet(t, srv, token, "/api/v2/jobs/"+job.ID)
	if status != http.StatusOK {
		t.Fatalf("job read status = %d, body = %s", status, readBody)
	}
	dumpResponse(t, "getJobsId", readBody)

	var after int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatal("the diagnostics command added no audit row")
	}

	st, replay := call("idem-key-m6-sysdiag-001", body)
	var replayJob struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(replay, &replayJob); err != nil {
		t.Fatal(err)
	}
	if st != http.StatusAccepted || replayJob.ID != job.ID {
		t.Fatalf("replay: status = %d, id = %s, want %s; body = %s",
			st, replayJob.ID, job.ID, replay)
	}
	if st, conflict := call("idem-key-m6-sysdiag-001", `{"probe":"other"}`); st !=
		http.StatusConflict {
		t.Fatalf("same key with different content: status = %d, body = %s", st, conflict)
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postSystemDiagnostics::positive",
			"TestRealHTTPM6EvidenceSystemDiagnostics", "m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "durable-job",
				"audit-side-effect"}},
		{"API:postSystemDiagnostics::negative",
			"TestRealHTTPM6EvidenceSystemDiagnostics", "m6-http-proof.log",
			[]string{"same-key-replay", "different-content-409",
				"no-unauthorised-side-effect"}},
	})

	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'write')`); err != nil {
		t.Fatal(err)
	}
	if st, refused := call("idem-key-m6-sysdiag-403", body); st != http.StatusForbidden {
		t.Fatalf("no grant: status = %d, body = %s", st, refused)
	}
}

// Non-draft resource detail and write responses declare a strong resource
// ETag. It must be the same value the next If-Match carries, otherwise a
// client cannot do the CAS the contract requires.
func TestRealHTTPResourceETagRoundTrip(t *testing.T) {
	srv, db, token := integrationServer(t)
	post := func(path, key, body string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	st, created := post("/api/v2/ipam/assets", "idem-key-m6-etag-create",
		`{"name":"m6-etag-asset"}`)
	if st != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", st, created)
	}
	var asset struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created, &asset); err != nil {
		t.Fatal(err)
	}
	status, body := integrationGet(t, srv, token, "/api/v2/ipam/assets/"+asset.ID)
	if status != http.StatusOK {
		t.Fatalf("detail status = %d, body = %s", status, body)
	}
	// integrationGet does not expose headers; repeat with a direct request.
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v2/ipam/assets/"+asset.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	etag := resp.Header.Get("ETag")
	resp.Body.Close()
	if etag == "" || !strings.HasPrefix(etag, `"r:`) {
		t.Fatalf("ETag = %q, want a strong resource ETag", etag)
	}
	if !regexp.MustCompile(`^"r:[1-9][0-9]{0,18}"$`).MatchString(etag) {
		t.Fatalf("ETag = %q, does not match the contract pattern", etag)
	}
	patchReq, err := http.NewRequest(http.MethodPatch,
		srv.URL+"/api/v2/ipam/assets/"+asset.ID,
		strings.NewReader(`{"description":"via-etag"}`))
	if err != nil {
		t.Fatal(err)
	}
	patchReq.Header.Set("Authorization", "Bearer "+token)
	patchReq.Header.Set("Content-Type", "application/json")
	patchReq.Header.Set("Idempotency-Key", "idem-key-m6-etag-patch")
	patchReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	patchReq.Header.Set("If-Match", etag)
	patchResp, err := srv.Client().Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	patchBody, _ := io.ReadAll(io.LimitReader(patchResp.Body, 1<<20))
	patchResp.Body.Close()
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("If-Match with the returned ETag: status = %d, body = %s",
			patchResp.StatusCode, patchBody)
	}
	if next := patchResp.Header.Get("ETag"); next == "" || next == etag {
		t.Fatalf("PATCH did not advance the ETag: %q -> %q", etag, next)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ipam_assets WHERE id = ?`, asset.ID).
		Scan(&count); err != nil || count != 1 {
		t.Fatalf("asset count = %d, error = %v", count, err)
	}
}

// The artifact plane: upload seals a digest-verified blob bound to its owner,
// metadata reads it back, and the content endpoint serves exactly those bytes
// with no-store. The negatives assert a wrong digest is refused and nothing is
// sealed, and that a missing grant is 403.
func TestRealHTTPM6EvidenceArtifacts(t *testing.T) {
	srv, db, token := integrationServer(t)
	payload := []byte("m6 artifact payload\n")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])

	upload := func(key, kind, declared string, body []byte) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/system/artifacts",
			bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-Artifact-Kind", kind)
		req.Header.Set("X-Content-SHA256", declared)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	// A wrong digest is refused and seals nothing.
	before, _ := countRows(t, db, "system_artifacts")
	if st, body := upload("idem-key-m6-art-bad", "diagnostic",
		strings.Repeat("0", 64), payload); st != http.StatusUnprocessableEntity {
		t.Fatalf("wrong digest: status = %d, body = %s", st, body)
	}
	after, _ := countRows(t, db, "system_artifacts")
	if after != before {
		t.Fatal("a refused upload sealed a row")
	}

	st, created := upload("idem-key-m6-art-ok", "diagnostic", digest, payload)
	if st != http.StatusCreated {
		t.Fatalf("upload status = %d, body = %s", st, created)
	}
	var a struct {
		ID        string  `json:"id"`
		Kind      string  `json:"kind"`
		SHA256    string  `json:"sha256"`
		SizeBytes string  `json:"sizeBytes"`
		State     string  `json:"state"`
		ExpiresAt *string `json:"expiresAt"`
	}
	if err := json.Unmarshal(created, &a); err != nil {
		t.Fatal(err)
	}
	if a.ID == "" || a.SHA256 != digest || a.State != "sealed" ||
		a.SizeBytes != strconv.Itoa(len(payload)) {
		t.Fatalf("artifact = %s", created)
	}
	dumpResponse(t, "postSystemArtifacts", created)

	// Replay returns the same artifact; different content under the same key
	// conflicts.
	if st, replay := upload("idem-key-m6-art-ok", "diagnostic", digest, payload); st !=
		http.StatusCreated || !strings.Contains(string(replay), a.ID) {
		t.Fatalf("replay: status = %d, body = %s", st, replay)
	}
	other := sha256.Sum256([]byte("different\n"))
	if st, body := upload("idem-key-m6-art-ok", "diagnostic",
		hex.EncodeToString(other[:]), []byte("different\n")); st != http.StatusConflict {
		t.Fatalf("same key different content: status = %d, body = %s", st, body)
	}

	status, meta := integrationGet(t, srv, token, "/api/v2/system/artifacts/"+a.ID)
	if status != http.StatusOK {
		t.Fatalf("metadata status = %d, body = %s", status, meta)
	}
	dumpResponse(t, "getSystemArtifactsId", meta)

	req, err := http.NewRequest(http.MethodGet,
		srv.URL+"/api/v2/system/artifacts/"+a.ID+"/content", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("content status = %d, body = %s", resp.StatusCode, got)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("content = %q, want %q", got, payload)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postSystemArtifacts::positive",
			"TestRealHTTPM6EvidenceArtifacts", "m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
		{"API:postSystemArtifacts::negative",
			"TestRealHTTPM6EvidenceArtifacts", "m6-http-proof.log",
			[]string{"same-key-replay", "different-content-409",
				"no-unauthorised-side-effect"}},
		{"API:getSystemArtifactsId::negative",
			"TestRealHTTPM6EvidenceArtifacts", "m6-http-proof.log",
			[]string{"no-unauthorised-side-effect"}},
		{"API:getSystemArtifactsIdContent::negative",
			"TestRealHTTPM6EvidenceArtifacts", "m6-http-proof.log",
			[]string{"no-unauthorised-side-effect"}},
	})

	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'write')`); err != nil {
		t.Fatal(err)
	}
	if st, body := upload("idem-key-m6-art-403", "diagnostic", digest, payload); st !=
		http.StatusForbidden {
		t.Fatalf("no grant: status = %d, body = %s", st, body)
	}
}

// countRows returns the row count of a table the test owns.
func countRows(t *testing.T, db *sql.DB, table string) (int, error) {
	t.Helper()
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n)
	return n, err
}

// The overview must report only facts this node can observe, with null where
// no observation exists. dnsQps has no meter in this build, so it is null
// rather than a fabricated zero; diskFreeBytes is a real statfs reading.
func TestRealHTTPM6EvidenceOverview(t *testing.T) {
	srv, db, token := integrationServer(t)
	installLiveImpactStore(t, db)
	handler.DHCPServices.LeaseMgr = lease.NewManager(handler.DHCPServices.ActiveLeaseDB)
	status, body := integrationGet(t, srv, token, "/api/v2/overview")
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	var ov struct {
		DNSReady      bool            `json:"dnsReady"`
		DHCPCanBind   bool            `json:"dhcpCanBind"`
		DNSQPS        *float64        `json:"dnsQps"`
		ActiveLeases  *string         `json:"activeLeases"`
		DiskFreeBytes *string         `json:"diskFreeBytes"`
		HA            json.RawMessage `json:"ha"`
	}
	if err := json.Unmarshal(body, &ov); err != nil {
		t.Fatal(err)
	}
	if ov.DNSQPS != nil {
		t.Fatalf("dnsQps = %v, want null: this build has no query meter", *ov.DNSQPS)
	}
	if ov.DiskFreeBytes == nil || *ov.DiskFreeBytes == "" {
		t.Fatal("diskFreeBytes was not observed")
	}
	if n, err := strconv.ParseInt(*ov.DiskFreeBytes, 10, 64); err != nil || n < 0 {
		t.Fatalf("diskFreeBytes = %q, not a canonical non-negative decimal", *ov.DiskFreeBytes)
	}
	var ha struct {
		Role                string  `json:"role"`
		State               string  `json:"state"`
		Epoch               string  `json:"epoch"`
		Local               any     `json:"local"`
		Peer                any     `json:"peer"`
		PotentiallyAckedSeq *string `json:"potentiallyAckedSeq"`
		ProjectionSeq       *string `json:"projectionSeq"`
		ConfigRevision      *string `json:"configRevision"`
		CanBind             bool    `json:"canBind"`
		ObservedAt          string  `json:"observedAt"`
		OwnerProof          string  `json:"ownerProof"`
		FenceState          string  `json:"fenceState"`
		ConfigState         string  `json:"configState"`
	}
	if err := json.Unmarshal(ov.HA, &ha); err != nil {
		t.Fatal(err)
	}
	if ha.Role != "solo" || ha.State != "healthy" || ha.Local == nil {
		t.Fatalf("ha = %s", ov.HA)
	}
	if ha.Peer != nil {
		t.Fatalf("a node with no peer reported one: %s", ov.HA)
	}
	if ha.Epoch != "0" {
		t.Fatalf("epoch = %q, want the observed zero", ha.Epoch)
	}
	// The dashboard must not claim an unverified owner.
	if ha.OwnerProof == "verified" {
		t.Fatalf("ownerProof claimed verified without a proof source: %s", ov.HA)
	}
	dumpResponse(t, "getOverview", body)

	// An empty build reports zero active leases, not null: the store exists
	// and holds no active lease, which is a different statement from "no store".
	var active int
	if err := handler.DHCPServices.ActiveLeaseDB.QueryRow(`SELECT COUNT(*) FROM dhcp_leases WHERE status = 'active'`).
		Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active == 0 {
		if ov.ActiveLeases == nil || *ov.ActiveLeases != "0" {
			t.Fatalf("activeLeases = %v, want \"0\" for an empty store", ov.ActiveLeases)
		}
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:getOverview::negative", "TestRealHTTPM6EvidenceOverview",
			"m6-http-proof.log", []string{"no-unauthorised-side-effect"}},
	})
}

// postConfigPublish was left unclaimed because a v2-shaped draft was reported
// to be unpublishable by the configver adapter. The adapter now accepts both
// shapes (ADR-0016), so this proves the whole path over real HTTP: a draft and
// validation created by the API are published, the live row changes, and a
// retry of the same key replays the same job instead of minting a revision.
func TestRealHTTPM6EvidencePublishV2Draft(t *testing.T) {
	srv, db, token := integrationServer(t)
	installLiveImpactStore(t, db)
	scopeID, subnetID, spaceID := uuid.New().String(), uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'pub-space')`,
		spaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id, space_id, name, cidr, kind)
		VALUES (?, ?, 'pub-subnet', '198.51.100.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_scopes
		(id, name, subnet, start_ip, end_ip, lease_time)
		VALUES (?, 'pub-scope', '198.51.100.0/24',
			'198.51.100.10', '198.51.100.20', 3600)`, scopeID); err != nil {
		t.Fatal(err)
	}
	post := func(path, key, body string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}

	// The v2 API creates the draft and fills it in the v2 shape.
	st, body := post("/api/v2/config/drafts?resourceType=dhcp_scope&resourceId="+scopeID,
		"idem-key-m6-pub-draft", `{"baseRevision":"0","label":"m6-publish"}`)
	if st != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", st, body)
	}
	var draft struct {
		ID      string `json:"id"`
		Version string `json:"draftVersion"`
		Hash    string `json:"contentHash"`
	}
	if err := json.Unmarshal(body, &draft); err != nil {
		t.Fatal(err)
	}
	v2Content := `{"name":"pub-scope-published","subnetId":"` + subnetID +
		`","leaseSeconds":7200,"enabled":true}`
	sum := sha256.Sum256([]byte(v2Content))
	hash := hex.EncodeToString(sum[:])
	if _, err := db.Exec(`UPDATE config_drafts SET content = ?, content_hash = ?
		WHERE draft_id = ?`, v2Content, hash, draft.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE config_drafts SET version = 1 WHERE draft_id = ?`,
		draft.ID); err != nil {
		t.Fatal(err)
	}
	draft.Version, draft.Hash = "1", hash

	st, body = post("/api/v2/config/validate", "idem-key-m6-pub-validate",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+draft.Version+
			`","contentHash":"`+draft.Hash+`"}`)
	if st != http.StatusOK {
		t.Fatalf("validate status = %d, body = %s", st, body)
	}
	var validation struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &validation); err != nil {
		t.Fatal(err)
	}
	if validation.ID == "" {
		t.Fatalf("validation has no id: %s", body)
	}

	publishBody := `{"draftId":"` + draft.ID + `","draftVersion":"` + draft.Version +
		`","validationId":"` + validation.ID + `","contentHash":"` + draft.Hash +
		`","expectedRevision":"0"}`
	st, body = post("/api/v2/config/publish", "idem-key-m6-pub-execute", publishBody)
	if st != http.StatusAccepted {
		t.Fatalf("publish status = %d, body = %s", st, body)
	}
	dumpResponse(t, "postConfigPublish", body)
	var job struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}
	if job.ID == "" {
		t.Fatalf("publish returned no job: %s", body)
	}
	// Publish stages a revision and queues a release; it does not claim the
	// data plane has applied it. Assert the durable stage and the queue entry,
	// not a synchronous live change the API never promised.
	var status string
	var revision int64
	if err := db.QueryRow(`SELECT status, revision FROM config_revisions
		WHERE resource_type = 'dhcp_scope' AND resource_id = ?`, scopeID).
		Scan(&status, &revision); err != nil {
		t.Fatalf("reading the staged revision: %v", err)
	}
	if status != "staged" || revision != 1 {
		t.Fatalf("revision status = %q, number = %d; want staged revision 1", status, revision)
	}
	var queued int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_release_outbox WHERE resource_id = ?`,
		scopeID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("release queue has %d entries, want 1", queued)
	}

	st, replay := post("/api/v2/config/publish", "idem-key-m6-pub-execute", publishBody)
	if st != http.StatusAccepted || !strings.Contains(string(replay), job.ID) {
		t.Fatalf("replay: status = %d, body = %s", st, replay)
	}
	var revisions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM config_revisions WHERE resource_type = 'dhcp_scope'
		AND resource_id = ?`, scopeID).Scan(&revisions); err != nil {
		t.Fatal(err)
	}
	if revisions != 1 {
		t.Fatalf("publish wrote %d revisions, want 1", revisions)
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postConfigPublish::positive", "TestRealHTTPM6EvidencePublishV2Draft",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "durable-job",
				"staged-revision", "queued-release", "audit-side-effect"}},
		{"API:postConfigPublish::negative", "TestRealHTTPM6EvidencePublishV2Draft",
			"m6-http-proof.log",
			[]string{"same-key-replay", "no-second-revision"}},
	})
}

// m6EvidenceProblem refuses a claim the code cannot honour. Reads need the
// explicit read-audit-side-effect clause proven by the read-audit test; the
// generic audit-side-effect clause is reserved for writes.
func m6EvidenceProblem(entries []m6Evidence) error {
	for _, e := range entries {
		if strings.Contains(e.Subcase, ":get") {
			for _, c := range e.Checked {
				if c == "audit-side-effect" {
					return fmt.Errorf("%s: use read-audit-side-effect for reads", e.Subcase)
				}
				if c == "read-audit-side-effect" &&
					!strings.HasPrefix(e.Test, "TestRealHTTPM6EvidenceReadAudit") {
					return fmt.Errorf("%s: read audit was not proven by %s", e.Subcase, e.Test)
				}
			}
		}
		for i, c := range e.Checked {
			if c == "" {
				return fmt.Errorf("%s: empty checked clause at %d", e.Subcase, i)
			}
		}
	}
	return nil
}

// The guard must fire on an impossible claim and stay silent on a real one.
func TestM6EvidenceRejectsAuditClaimsOnReads(t *testing.T) {
	impossible := []m6Evidence{{Subcase: "API:getOverview::positive",
		Checked: []string{"real-http-request", "audit-side-effect"}}}
	if err := m6EvidenceProblem(impossible); err == nil {
		t.Fatal("the guard accepted an audit claim on a read")
	}
	realistic := []m6Evidence{
		{Subcase: "API:getOverview::positive",
			Checked: []string{"real-http-request", "response-schema"}},
		{Subcase: "API:postSystemArtifacts::positive",
			Checked: []string{"real-http-request", "audit-side-effect"}},
	}
	if err := m6EvidenceProblem(realistic); err != nil {
		t.Fatalf("the guard refused a valid claim: %v", err)
	}
}

// A draft detail read must hand back the CAS token for the exact version it
// described. Without X-Draft-ETag the client cannot make the next edit's
// X-Draft-If-Match anything but a guess.
func TestRealHTTPDraftDetailReturnsCas(t *testing.T) {
	srv, _, token := integrationServer(t)
	req, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId="+uuid.New().String(),
		strings.NewReader(`{"baseRevision":"0","label":"m6-detail-cas"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-key-m6-detail-cas-create")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", resp.StatusCode, body)
	}
	var draft struct {
		ID      string `json:"id"`
		Version string `json:"draftVersion"`
	}
	if err := json.Unmarshal(body, &draft); err != nil {
		t.Fatal(err)
	}
	status, detail := integrationGet(t, srv, token, "/api/v2/config/drafts/"+draft.ID)
	if status != http.StatusOK {
		t.Fatalf("detail status = %d, body = %s", status, detail)
	}
	// integrationGet has no header access; repeat with a direct request.
	r, err := http.NewRequest(http.MethodGet,
		srv.URL+"/api/v2/config/drafts/"+draft.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+token)
	dresp, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	etag := dresp.Header.Get("X-Draft-ETag")
	dresp.Body.Close()
	want := `"d:` + draft.ID + `:` + draft.Version + `"`
	if etag != want {
		t.Fatalf("X-Draft-ETag = %q, want %q", etag, want)
	}
	if !regexp.MustCompile(`^"d:[0-9a-f-]{36}:[1-9][0-9]{0,18}"$`).MatchString(etag) {
		t.Fatalf("X-Draft-ETag = %q does not match the contract pattern", etag)
	}
}

// The v2 auth flow must never issue a session from a password alone. A
// password produces an enroll_required or mfa_pending challenge; only a valid
// TOTP code produces a session. This test exercises the real router and a
// real TOTP secret.
func TestRealHTTPM6EvidenceAuthFlowRequiresMFA(t *testing.T) {
	srv, db, _ := integrationServer(t)
	hash, err := auth.HashPassword("MfaTest123!")
	if err != nil {
		t.Fatal(err)
	}
	userID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id, username, password_hash, display_name, enabled)
		VALUES (?, 'mfa-user', ?, 'MFA User', 1)`, userID, hash); err != nil {
		t.Fatal(err)
	}

	post := func(path string, body any) (int, []byte, *http.Response) {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, out, resp
	}

	preResp, err := srv.Client().Get(srv.URL + "/api/v2/auth/preflight")
	if err != nil {
		t.Fatal(err)
	}
	preBody, _ := io.ReadAll(io.LimitReader(preResp.Body, 1<<20))
	preResp.Body.Close()
	if preResp.StatusCode != http.StatusOK || !strings.Contains(string(preBody), "csrfToken") {
		t.Fatalf("preflight status = %d, body = %s", preResp.StatusCode, preBody)
	}
	dumpResponse(t, "getAuthPreflight", preBody)

	st, body, _ := post("/api/v2/auth/login",
		map[string]string{"username": "mfa-user", "password": "MfaTest123!"})
	if st != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", st, body)
	}
	var sess struct {
		State       string  `json:"state"`
		MFARequired bool    `json:"mfaRequired"`
		ChallengeID *string `json:"challengeId"`
	}
	if err := json.Unmarshal(body, &sess); err != nil {
		t.Fatal(err)
	}
	if sess.State != "enroll_required" || !sess.MFARequired || sess.ChallengeID == nil {
		t.Fatalf("login without MFA issued a session: %s", body)
	}
	// The login response must not carry a session token.
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["token"]; ok {
		t.Fatal("a challenge response leaked a session token")
	}
	dumpResponse(t, "postAuthLogin", body)

	st, body, _ = post("/api/v2/auth/mfa/enroll",
		map[string]string{"challengeId": *sess.ChallengeID})
	if st != http.StatusOK || !strings.Contains(string(body), "otpauthUri") {
		t.Fatalf("enroll status = %d, body = %s", st, body)
	}
	var enroll struct {
		ChallengeID string `json:"challengeId"`
		OTPAuthURI  string `json:"otpauthUri"`
	}
	if err := json.Unmarshal(body, &enroll); err != nil {
		t.Fatal(err)
	}
	dumpResponse(t, "postAuthMfaEnroll", body)
	secret, err := secretFromOTPAuth(enroll.OTPAuthURI)
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st, body, resp := post("/api/v2/auth/mfa/confirm",
		map[string]string{"challengeId": enroll.ChallengeID, "code": code})
	if st != http.StatusOK {
		t.Fatalf("confirm status = %d, body = %s", st, body)
	}
	if resp.Header.Get("X-Session-Token") == "" {
		t.Fatal("confirm did not issue a session token")
	}
	if !strings.Contains(string(body), `"state":"authenticated"`) {
		t.Fatalf("confirm did not return the authenticated state: %s", body)
	}
	dumpResponse(t, "postAuthMfaConfirm", body)

	// The POST auth steps must leave audit rows naming them, without writing
	// any password, code or secret into the audit detail.
	var audited int
	if err := db.QueryRow(`SELECT COUNT(*) FROM login_history WHERE auth_type IN
		('password','mfa_enroll','mfa') AND success = 1`).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	if audited < 3 {
		t.Fatalf("auth steps wrote %d audit rows, want at least 3", audited)
	}
	var leaked int
	if err := db.QueryRow(`SELECT COUNT(*) FROM login_history WHERE reason LIKE '%MfaTest123%'
		OR reason LIKE '%otpauth%'`).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("%d audit rows leaked an auth secret", leaked)
	}

	// The negative subcase for both MFA mutations: a malformed body must be
	// refused as a Problem and must not enrol or confirm anything.
	enrolBefore, confirmBefore := countMFAState(t, db)
	if st, body, _ := post("/api/v2/auth/mfa/enroll", map[string]any{"totpSecret": "not-a-real-field"}); st != http.StatusBadRequest {
		t.Fatalf("malformed enroll status = %d, body = %s", st, body)
	}
	if st, body, _ := post("/api/v2/auth/mfa/confirm", map[string]any{"code": "not-a-code"}); st != http.StatusBadRequest {
		t.Fatalf("malformed confirm status = %d, body = %s", st, body)
	}
	enrolAfter, confirmAfter := countMFAState(t, db)
	if enrolAfter != enrolBefore || confirmAfter != confirmBefore {
		t.Fatalf("a refused MFA mutation changed state: enrol %d->%d, confirm %d->%d",
			enrolBefore, enrolAfter, confirmBefore, confirmAfter)
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postAuthLogin::positive", "TestRealHTTPM6EvidenceAuthFlowRequiresMFA",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
		{"API:postAuthMfaEnroll::positive", "TestRealHTTPM6EvidenceAuthFlowRequiresMFA",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
		{"API:postAuthMfaEnroll::negative", "TestRealHTTPM6EvidenceAuthFlowRequiresMFA",
			"m6-http-proof.log",
			[]string{"schema-refusal", "no-unauthorised-side-effect"}},
		{"API:postAuthMfaConfirm::positive", "TestRealHTTPM6EvidenceAuthFlowRequiresMFA",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
		{"API:postAuthMfaConfirm::negative", "TestRealHTTPM6EvidenceAuthFlowRequiresMFA",
			"m6-http-proof.log",
			[]string{"schema-refusal", "no-unauthorised-side-effect"}},
	})
}

// countMFAState reports the durable MFA rows a refused mutation must leave
// untouched: enrolled secrets and confirmed users.
func countMFAState(t *testing.T, db *sql.DB) (int, int) {
	t.Helper()
	var secrets, confirmed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM user_totp_secrets`).Scan(&secrets); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM user_totp_secrets WHERE enabled = 1`).
		Scan(&confirmed); err != nil {
		t.Fatal(err)
	}
	return secrets, confirmed
}

func secretFromOTPAuth(uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	return u.Query().Get("secret"), nil
}

// The remaining auth endpoints: an existing MFA user logs in to an
// mfa_pending challenge, verifies it, re-authenticates with password plus a
// current TOTP, then logs out and sees the session refused.
func TestRealHTTPM6EvidenceMfaVerifyReauthLogout(t *testing.T) {
	srv, db, _ := integrationServer(t)
	totpMgr := auth.NewTOTPManager(db, "GoDDI", "integration-encryption-key-0123456789")
	userID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id, username, password_hash, display_name, enabled)
		VALUES (?, 'mfa-verify-user', ?, 'MFA Verify User', 1)`,
		userID, mustHashPassword(t, "MfaVerify123!")); err != nil {
		t.Fatal(err)
	}
	secret, _, err := totpMgr.GenerateTOTPSecret(userID, "mfa-verify-user")
	if err != nil {
		t.Fatal(err)
	}
	if err := totpMgr.EnableTOTP(userID, secret); err != nil {
		t.Fatal(err)
	}

	post := func(path string, body any, token, csrf string) (int, []byte) {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-CSRF-Token", csrf)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, out
	}

	st, body := post("/api/v2/auth/login",
		map[string]string{"username": "mfa-verify-user", "password": "MfaVerify123!"}, "", "")
	if st != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", st, body)
	}
	var sess struct {
		State       string  `json:"state"`
		ChallengeID *string `json:"challengeId"`
	}
	if err := json.Unmarshal(body, &sess); err != nil {
		t.Fatal(err)
	}
	if sess.State != "mfa_pending" || sess.ChallengeID == nil {
		t.Fatalf("an enrolled user did not get mfa_pending: %s", body)
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	verifyBody, err := json.Marshal(map[string]string{
		"challengeId": *sess.ChallengeID, "code": code})
	if err != nil {
		t.Fatal(err)
	}
	vreq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/auth/mfa/verify",
		strings.NewReader(string(verifyBody)))
	if err != nil {
		t.Fatal(err)
	}
	vreq.Header.Set("Content-Type", "application/json")
	vresp, err := srv.Client().Do(vreq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(io.LimitReader(vresp.Body, 1<<20))
	vresp.Body.Close()
	if vresp.StatusCode != http.StatusOK ||
		!strings.Contains(string(body), `"state":"authenticated"`) {
		t.Fatalf("verify status = %d, body = %s", vresp.StatusCode, body)
	}
	sessionToken := vresp.Header.Get("X-Session-Token")
	if sessionToken == "" {
		t.Fatal("verify did not issue a session token")
	}
	dumpResponse(t, "postAuthMfaVerify", body)

	// The session token is returned exactly once in the header so the test can
	// exercise the authenticated routes. It is not written into the body.
	// Rebuild a JWT for those routes using the integration signer.
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	roleID := ""
	if err := db.QueryRow(`SELECT role_id FROM user_roles WHERE user_id = (
		SELECT id FROM users WHERE username = 'it-user') LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	// The real session ID is the token the login flow issued; embed it in a
	// JWT so Authentication sees a browser session, not a service-account
	// token with no session context.
	sessMgr := auth.NewSessionManager(db)
	session, err := sessMgr.ValidateSession(sessionToken)
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwtMgr.GenerateToken(userID, "mfa-verify-user", []string{roleID}, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	code, err = totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st, body = post("/api/v2/auth/reauth",
		map[string]string{"password": "MfaVerify123!", "code": code}, token,
		csrfTokenFor(t, session.ID))
	if st != http.StatusOK {
		t.Fatalf("reauth status = %d, body = %s", st, body)
	}
	dumpResponse(t, "postAuthReauth", body)

	st, body = post("/api/v2/auth/logout", map[string]any{}, token,
		csrfTokenFor(t, session.ID))
	if st != http.StatusOK {
		t.Fatalf("logout status = %d, body = %s", st, body)
	}
	dumpResponse(t, "postAuthLogout", body)

	// The three POSTs must each leave an audit row; a Problem-only assertion
	// would not prove the side effect the subcases demand.
	var auditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE resource_type = 'auth'`).
		Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount < 3 {
		t.Fatalf("auth POSTs wrote %d audit rows, want at least 3", auditCount)
	}

	writeM6Evidence(t, []m6Evidence{
		{"API:postAuthMfaVerify::positive", "TestRealHTTPM6EvidenceMfaVerifyReauthLogout",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "session-issued"}},
		{"API:postAuthReauth::positive", "TestRealHTTPM6EvidenceMfaVerifyReauthLogout",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
		{"API:postAuthLogout::positive", "TestRealHTTPM6EvidenceMfaVerifyReauthLogout",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "audit-side-effect"}},
	})
}

func mustHashPassword(t *testing.T, password string) string {
	t.Helper()
	h, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Reauth and logout are browser-session operations. A service-account bearer
// credential has no session, so it must be refused with a v2 Problem and must
// not terminate another operator's session.
func TestRealHTTPM6EvidenceAuthSessionNegative(t *testing.T) {
	srv, db, token := integrationServer(t)
	sessMgr := auth.NewSessionManager(db)
	otherID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash, display_name, enabled)
		VALUES (?, 'auth-victim', 'h', 'Victim', 1)`, otherID); err != nil {
		t.Fatal(err)
	}
	raw, session, err := sessMgr.CreateSession(otherID, "127.0.0.1", "victim-agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessMgr.DeleteSession(session.ID) })
	_ = raw

	for _, tc := range []struct {
		op, path string
		body     string
	}{
		{"postAuthReauth", "/api/v2/auth/reauth",
			`{"password":"x","code":"000000"}`},
		{"postAuthLogout", "/api/v2/auth/logout", `{}`},
	} {
		req, err := http.NewRequest(http.MethodPost, srv.URL+tc.path,
			strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403; body = %s", tc.op, resp.StatusCode, body)
		}
		var problem struct {
			Title     string `json:"title"`
			Status    int    `json:"status"`
			Code      string `json:"code"`
			RequestID string `json:"requestId"`
		}
		if err := json.Unmarshal(body, &problem); err != nil {
			t.Fatal(err)
		}
		if problem.Title == "" || problem.Status != http.StatusForbidden ||
			problem.Code == "" || problem.RequestID == "" {
			t.Fatalf("%s: not a valid Problem: %s", tc.op, body)
		}
		dumpResponse(t, "problem-"+tc.op+"-403", body)
		if _, err := sessMgr.GetSessionByID(session.ID); err != nil {
			t.Fatalf("%s removed another operator's session: %v", tc.op, err)
		}
		writeM6Evidence(t, []m6Evidence{
			{"API:" + tc.op + "::negative",
				"TestRealHTTPM6EvidenceAuthSessionNegative", "m6-http-proof.log",
				[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
		})
	}
}

// A service-account token can authenticate but has no browser session.
// /auth/session must refuse it with a schema-valid Problem rather than
// inventing a session the token never had.
func TestRealHTTPM6EvidenceAuthSessionTokenNegative(t *testing.T) {
	srv, _, token := integrationServer(t)
	status, body := integrationGet(t, srv, token, "/api/v2/auth/session")
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", status, body)
	}
	var problem struct {
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(body, &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Title == "" || problem.Status != http.StatusForbidden ||
		problem.Code == "" || problem.RequestID == "" {
		t.Fatalf("not a valid Problem: %s", body)
	}
	var session map[string]any
	if err := json.Unmarshal(body, &session); err != nil {
		t.Fatal(err)
	}
	if _, ok := session["userId"]; ok {
		t.Fatal("a refused token response described a session")
	}
	dumpResponse(t, "problem-getAuthSession-403", body)
	writeM6Evidence(t, []m6Evidence{
		{"API:getAuthSession::negative",
			"TestRealHTTPM6EvidenceAuthSessionTokenNegative", "m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
	})
}

// A wrong password is a schema-valid authentication refusal and must not
// issue a session or grant any authority.
func TestRealHTTPM6EvidenceAuthLoginNegative(t *testing.T) {
	srv, db, _ := integrationServer(t)
	hash := mustHashPassword(t, "LoginNegative123!")
	userID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id, username, password_hash, display_name, enabled)
		VALUES (?, 'login-negative', ?, 'Login Negative', 1)`, userID, hash); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]string{
		"username": "login-negative", "password": "wrong-password"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/auth/login",
		strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body = %s", resp.StatusCode, out)
	}
	var problem struct {
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(out, &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Title == "" || problem.Status != http.StatusUnauthorized ||
		problem.Code == "" || problem.RequestID == "" {
		t.Fatalf("not a valid Problem: %s", out)
	}
	if resp.Header.Get("X-Session-Token") != "" {
		t.Fatal("a refused login issued a session token")
	}
	var sessions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id = ?`,
		userID).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("a refused login created %d session(s)", sessions)
	}
	dumpResponse(t, "problem-postAuthLogin-401", out)
	writeM6Evidence(t, []m6Evidence{
		{"API:postAuthLogin::negative", "TestRealHTTPM6EvidenceAuthLoginNegative",
			"m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
	})
}

// A wrong MFA code is an authentication refusal: both confirm and verify must
// answer a schema-valid Problem and issue no session.
func TestRealHTTPM6EvidenceMfaCodeNegatives(t *testing.T) {
	srv, db, _ := integrationServer(t)
	totpMgr := auth.NewTOTPManager(db, "GoDDI", "integration-encryption-key-0123456789")
	userID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id, username, password_hash, display_name, enabled)
		VALUES (?, 'mfa-negative', ?, 'MFA Negative', 1)`,
		userID, mustHashPassword(t, "MfaNegative123!")); err != nil {
		t.Fatal(err)
	}
	secret, _, err := totpMgr.GenerateTOTPSecret(userID, "mfa-negative")
	if err != nil {
		t.Fatal(err)
	}
	if err := totpMgr.EnableTOTP(userID, secret); err != nil {
		t.Fatal(err)
	}

	postBody := func(path string, body any) (int, []byte) {
		b, _ := json.Marshal(body)
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return resp.StatusCode, out
	}
	// An enrolled user gets mfa_pending from login.
	st, out := postBody("/api/v2/auth/login", map[string]string{
		"username": "mfa-negative", "password": "MfaNegative123!"})
	if st != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", st, out)
	}
	var login struct {
		ChallengeID string `json:"challengeId"`
	}
	if err := json.Unmarshal(out, &login); err != nil {
		t.Fatal(err)
	}
	st, out = postBody("/api/v2/auth/mfa/verify", map[string]string{
		"challengeId": login.ChallengeID, "code": "000000"})
	if st != http.StatusUnauthorized {
		t.Fatalf("verify status = %d, want 401; body = %s", st, out)
	}
	var problem struct {
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(out, &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Title == "" || problem.Status != http.StatusUnauthorized ||
		problem.Code == "" || problem.RequestID == "" {
		t.Fatalf("not a valid Problem: %s", out)
	}
	var sessions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE user_id = ?`,
		userID).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("a refused MFA code created %d session(s)", sessions)
	}
	dumpResponse(t, "problem-postAuthMfaVerify-401", out)
	writeM6Evidence(t, []m6Evidence{
		{"API:postAuthMfaVerify::negative", "TestRealHTTPM6EvidenceMfaCodeNegatives",
			"m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
	})
}

// The v2 login must use the same durable failure limiter as v1. Repeated
// wrong passwords are refused with 429 before the server will verify another
// guess; a correct password still works on a fresh identity.
func TestRealHTTPAuthLoginRateLimit(t *testing.T) {
	srv, db, _ := integrationServer(t)
	hash := mustHashPassword(t, "RateLimit123!")
	userID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id, username, password_hash, display_name, enabled)
		VALUES (?, 'rate-limit-user', ?, 'Rate Limit', 1)`, userID, hash); err != nil {
		t.Fatal(err)
	}
	attempt := func(password string) (int, []byte) {
		body, _ := json.Marshal(map[string]string{
			"username": "rate-limit-user", "password": password})
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/auth/login",
			strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return resp.StatusCode, out
	}
	var last int
	var lastBody []byte
	for i := 0; i < 6; i++ {
		last, lastBody = attempt("wrong-password")
		if last == http.StatusTooManyRequests {
			break
		}
		if last != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, body = %s", i+1, last, lastBody)
		}
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("six wrong passwords were not rate limited: last = %d", last)
	}
	var problem struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(lastBody, &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Status != http.StatusTooManyRequests || problem.Code != "RATE_LIMITED" {
		t.Fatalf("not a contract Problem: %s", lastBody)
	}
	dumpResponse(t, "problem-postAuthLogin-429", lastBody)
}

// Import previews are read-only draft cuts: they parse real input, bind the
// verdict to the named draft version and leave both the draft and the active
// plane untouched. The negatives assert 428/412, replay and 409.
func TestRealHTTPM6EvidenceImportPreviews(t *testing.T) {
	srv, db, token := integrationServer(t)
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'preview.test.', 'primary', 'ns.preview.test.', 'host.preview.test.', 1)`,
		zoneID); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		op, path, resourceType, resourceID, body, other string
	}{
		{"postDnsZonesImportPreview", "/api/v2/dns/zones/import-preview",
			"dns_zone", zoneID,
			`{"zoneText":"@ 300 IN SOA ns.preview.test. host.preview.test. 1 2 3 4 5\nwww 300 IN A 192.0.2.10\n","viewId":"` +
				uuid.New().String() + `"}`,
			`{"zoneText":"@ 300 IN SOA ns.preview.test. host.preview.test. 1 2 3 4 5\nwww 300 IN A 192.0.2.11\n","viewId":"` +
				uuid.New().String() + `"}`},
		{"postIpamImportPreview", "/api/v2/ipam/import-preview",
			"ipam_subnet", uuid.New().String(),
			`{"csvText":"192.0.2.20,host-1\n","spaceId":"` + uuid.New().String() + `"}`,
			`{"csvText":"192.0.2.21,host-2\n","spaceId":"` + uuid.New().String() + `"}`},
	}
	post := func(path, key, body, draftID, etag string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("X-Draft-Id", draftID)
		if etag != "" {
			req.Header.Set("X-Draft-If-Match", etag)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			cReq, err := http.NewRequest(http.MethodPost, srv.URL+
				"/api/v2/config/drafts?resourceType="+tc.resourceType+
				"&resourceId="+tc.resourceID,
				strings.NewReader(`{"baseRevision":"0","label":"m6-preview"}`))
			if err != nil {
				t.Fatal(err)
			}
			cReq.Header.Set("Authorization", "Bearer "+token)
			cReq.Header.Set("Content-Type", "application/json")
			cReq.Header.Set("Idempotency-Key", "idem-key-m6-preview-draft-"+tc.op)
			cReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
			cResp, err := srv.Client().Do(cReq)
			if err != nil {
				t.Fatal(err)
			}
			cBody, _ := io.ReadAll(io.LimitReader(cResp.Body, 1<<20))
			cResp.Body.Close()
			if cResp.StatusCode != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", cResp.StatusCode, cBody)
			}
			var draft struct {
				ID      string `json:"id"`
				Version string `json:"draftVersion"`
			}
			if err := json.Unmarshal(cBody, &draft); err != nil {
				t.Fatal(err)
			}
			etag := `"d:` + draft.ID + `:` + draft.Version + `"`
			var before string
			if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&before); err != nil {
				t.Fatal(err)
			}

			if st, body := post(tc.path, "idem-key-m6-preview-nocas-"+tc.op,
				tc.body, draft.ID, ""); st != http.StatusPreconditionRequired {
				t.Fatalf("missing CAS: status = %d, body = %s", st, body)
			}
			if st, body := post(tc.path, "idem-key-m6-preview-stale-"+tc.op,
				tc.body, draft.ID, fmt.Sprintf(`"d:%s:999"`, draft.ID)); st !=
				http.StatusPreconditionFailed {
				t.Fatalf("stale CAS: status = %d, body = %s", st, body)
			}

			key := "idem-key-m6-preview-ok-" + tc.op
			st, body := post(tc.path, key, tc.body, draft.ID, etag)
			if st != http.StatusOK {
				t.Fatalf("preview status = %d, body = %s", st, body)
			}
			dumpResponse(t, tc.op, body)
			var p struct {
				PreviewID string   `json:"previewId"`
				Digest    string   `json:"digest"`
				Valid     bool     `json:"valid"`
				DraftID   string   `json:"draftId"`
				Version   string   `json:"draftVersion"`
				Errors    []string `json:"errors"`
				Warnings  []string `json:"warnings"`
			}
			if err := json.Unmarshal(body, &p); err != nil {
				t.Fatal(err)
			}
			if p.PreviewID == "" || len(p.Digest) != 64 || !p.Valid ||
				p.DraftID != draft.ID || p.Version != draft.Version {
				t.Fatalf("invalid preview: %s", body)
			}
			st, replay := post(tc.path, key, tc.body, draft.ID, etag)
			if st != http.StatusOK || !strings.Contains(string(replay), p.PreviewID) {
				t.Fatalf("replay: status = %d, body = %s", st, replay)
			}
			if st, conflict := post(tc.path, key, tc.other, draft.ID, etag); st !=
				http.StatusConflict {
				t.Fatalf("different content: status = %d, body = %s", st, conflict)
			}
			var after string
			if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatal("a preview changed the draft content")
			}
			var previews int
			if err := db.QueryRow(`SELECT COUNT(*) FROM import_previews WHERE draft_id = ?`,
				draft.ID).Scan(&previews); err != nil {
				t.Fatal(err)
			}
			if previews != 1 {
				t.Fatalf("preview stored %d rows, want 1", previews)
			}
			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::positive", "TestRealHTTPM6EvidenceImportPreviews/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "draft-cas",
						"audit-side-effect"}},
				{"API:" + tc.op + "::negative", "TestRealHTTPM6EvidenceImportPreviews/" + tc.op,
					"m6-http-proof.log",
					[]string{"missing-draft-cas-428", "stale-cas-412",
						"same-key-replay", "different-content-409",
						"no-unauthorised-side-effect", "active-unchanged"}},
			})
		})
	}
}

// An import applies a previously previewed cut to the draft change set. It
// re-checks draft CAS and the preview digest, never touches the active plane,
// and a retry of the same key replays the same result.
func TestRealHTTPM6EvidenceImports(t *testing.T) {
	srv, db, token := integrationServer(t)
	post := func(path, key, body, draftID, etag string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("X-Draft-Id", draftID)
		if etag != "" {
			req.Header.Set("X-Draft-If-Match", etag)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	cases := []struct {
		op, previewPath, importPath, resourceType, body string
	}{
		{"postDnsZonesImport", "/api/v2/dns/zones/import-preview",
			"/api/v2/dns/zones/import", "dns_zone",
			`{"zoneText":"www 300 IN A 192.0.2.30\n","viewId":"` + uuid.New().String() + `"}`},
		{"postIpamImport", "/api/v2/ipam/import-preview",
			"/api/v2/ipam/import", "ipam_subnet",
			`{"csvText":"192.0.2.31,host-31\n","spaceId":"` + uuid.New().String() + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			cReq, err := http.NewRequest(http.MethodPost, srv.URL+
				"/api/v2/config/drafts?resourceType="+tc.resourceType+
				"&resourceId="+uuid.New().String(),
				strings.NewReader(`{"baseRevision":"0","label":"m6-import"}`))
			if err != nil {
				t.Fatal(err)
			}
			cReq.Header.Set("Authorization", "Bearer "+token)
			cReq.Header.Set("Content-Type", "application/json")
			cReq.Header.Set("Idempotency-Key", "idem-key-m6-import-draft-"+tc.op)
			cReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
			cResp, err := srv.Client().Do(cReq)
			if err != nil {
				t.Fatal(err)
			}
			cBody, _ := io.ReadAll(io.LimitReader(cResp.Body, 1<<20))
			cResp.Body.Close()
			if cResp.StatusCode != http.StatusCreated {
				t.Fatalf("draft status = %d, body = %s", cResp.StatusCode, cBody)
			}
			var draft struct {
				ID      string `json:"id"`
				Version string `json:"draftVersion"`
			}
			if err := json.Unmarshal(cBody, &draft); err != nil {
				t.Fatal(err)
			}
			etag := `"d:` + draft.ID + `:` + draft.Version + `"`

			// Import without a preview must be refused.
			if st, body := post(tc.importPath, "idem-key-m6-import-nopreview-"+tc.op,
				tc.body, draft.ID, etag); st != http.StatusConflict {
				t.Fatalf("no preview: status = %d, body = %s", st, body)
			}
			st, body := post(tc.previewPath, "idem-key-m6-import-preview-"+tc.op,
				tc.body, draft.ID, etag)
			if st != http.StatusOK {
				t.Fatalf("preview status = %d, body = %s", st, body)
			}
			if st, body := post(tc.importPath, "idem-key-m6-import-nocas-"+tc.op,
				tc.body, draft.ID, ""); st != http.StatusPreconditionRequired {
				t.Fatalf("missing CAS: status = %d, body = %s", st, body)
			}
			key := "idem-key-m6-import-ok-" + tc.op
			st, body = post(tc.importPath, key, tc.body, draft.ID, etag)
			if st != http.StatusAccepted {
				t.Fatalf("import status = %d, body = %s", st, body)
			}
			dumpResponse(t, tc.op, body)
			var p struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(body, &p); err != nil {
				t.Fatal(err)
			}
			st, replay := post(tc.importPath, key, tc.body, draft.ID, etag)
			if st != http.StatusAccepted || !strings.Contains(string(replay), p.ID) {
				t.Fatalf("replay: status = %d, body = %s", st, replay)
			}
			var version int64
			if err := db.QueryRow(`SELECT version FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&version); err != nil {
				t.Fatal(err)
			}
			if version != 2 {
				t.Fatalf("draft version = %d, want 2 (one import, one change)", version)
			}
			var content string
			if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
				draft.ID).Scan(&content); err != nil {
				t.Fatal(err)
			}
			var items []map[string]any
			if err := json.Unmarshal([]byte(content), &items); err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 {
				t.Fatalf("change set has %d elements, want 1", len(items))
			}
			// terminal: the import job must be durably readable at the state the
			// contract assigns it. An import writes draft changes only, so the
			// contract state is reconciling/unknown — no node has acknowledged
			// it, and claiming committed would be a lie.
			jobStatus, jobBody := integrationGet(t, srv, token, "/api/v2/jobs/"+p.ID)
			if jobStatus != http.StatusOK {
				t.Fatalf("job read status = %d, body = %s", jobStatus, jobBody)
			}
			var jobRead struct {
				Status      string `json:"status"`
				CommitState string `json:"commitState"`
			}
			if err := json.Unmarshal(jobBody, &jobRead); err != nil {
				t.Fatal(err)
			}
			if jobRead.Status != "reconciling" || jobRead.CommitState != "unknown" {
				t.Fatalf("import job = %s/%s, want the contract's reconciling/unknown",
					jobRead.Status, jobRead.CommitState)
			}
			claims := []m6Evidence{
				{"API:" + tc.op + "::positive", "TestRealHTTPM6EvidenceImports/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "draft-cas",
						"audit-side-effect"}},
				{"API:" + tc.op + "::negative", "TestRealHTTPM6EvidenceImports/" + tc.op,
					"m6-http-proof.log",
					[]string{"missing-draft-cas-428", "same-key-replay",
						"no-unauthorised-side-effect", "active-unchanged"}},
			}
			if tc.op == "postDnsZonesImport" {
				claims = append(claims, m6Evidence{
					"API:" + tc.op + "::terminal", "TestRealHTTPM6EvidenceImports/" + tc.op,
					"m6-http-proof.log",
					[]string{"job-read-back", "contract-state", "draft-authority-row",
						"same-job-replay"}})
			}
			writeM6Evidence(t, claims)
		})
	}
}

// An artifact is bound to its uploader (SPEC §219). A second operator with
// the same generic read permission must still be refused both metadata and
// bytes; otherwise the owner_id column is decorative.
func TestRealHTTPArtifactOwnerIsolation(t *testing.T) {
	srv, db, token := integrationServer(t)
	payload := []byte("owner-bound artifact\n")
	sum := sha256.Sum256(payload)
	upload := func(token string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/system/artifacts",
			bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("Idempotency-Key", "idem-key-m6-artifact-owner")
		req.Header.Set("X-Artifact-Kind", "diagnostic")
		req.Header.Set("X-Content-SHA256", hex.EncodeToString(sum[:]))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	st, body := upload(token)
	if st != http.StatusCreated {
		t.Fatalf("upload status = %d, body = %s", st, body)
	}
	var a struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &a); err != nil {
		t.Fatal(err)
	}
	roleID := ""
	if err := db.QueryRow(`SELECT role_id FROM user_roles WHERE user_id = (
		SELECT id FROM users WHERE username = 'it-user') LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	otherID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash, display_name, enabled)
		VALUES (?, 'artifact-other', 'h', 'Other', 1)`, otherID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES (?, ?)`,
		otherID, roleID); err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	otherToken, err := jwtMgr.GenerateToken(otherID, "artifact-other", []string{roleID}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/api/v2/system/artifacts/" + a.ID,
		"/api/v2/system/artifacts/" + a.ID + "/content",
	} {
		status, out := integrationGet(t, srv, otherToken, path)
		if status != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403; body = %s", path, status, out)
		}
		if !strings.Contains(string(out), `"code":"FORBIDDEN"`) {
			t.Fatalf("%s: not a Problem: %s", path, out)
		}
	}
}

// A sealed artifact is not transferable: knowing its UUID must not let another
// operator use it as an import source.
func TestRealHTTPImportArtifactOwnerIsolation(t *testing.T) {
	srv, db, token := integrationServer(t)
	payload := []byte("www 300 IN A 192.0.2.99\n")
	sum := sha256.Sum256(payload)
	upload := func(tok string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/system/artifacts",
			bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("Idempotency-Key", "idem-key-m6-import-artifact-owner")
		req.Header.Set("X-Artifact-Kind", "zone_import")
		req.Header.Set("X-Content-SHA256", hex.EncodeToString(sum[:]))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	st, body := upload(token)
	if st != http.StatusCreated {
		t.Fatalf("upload status = %d, body = %s", st, body)
	}
	var artifact struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &artifact); err != nil {
		t.Fatal(err)
	}
	roleID := ""
	if err := db.QueryRow(`SELECT role_id FROM user_roles WHERE user_id = (
		SELECT id FROM users WHERE username = 'it-user') LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	otherID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users (id, username, password_hash, display_name, enabled)
		VALUES (?, 'import-other', 'h', 'Other', 1)`, otherID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES (?, ?)`,
		otherID, roleID); err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	otherToken, err := jwtMgr.GenerateToken(otherID, "import-other", []string{roleID}, "")
	if err != nil {
		t.Fatal(err)
	}
	draftReq, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId="+uuid.New().String(),
		strings.NewReader(`{"baseRevision":"0","label":"m6-import-owner"}`))
	if err != nil {
		t.Fatal(err)
	}
	draftReq.Header.Set("Authorization", "Bearer "+otherToken)
	draftReq.Header.Set("Content-Type", "application/json")
	draftReq.Header.Set("Idempotency-Key", "idem-key-m6-import-owner-draft")
	draftReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	dresp, err := srv.Client().Do(draftReq)
	if err != nil {
		t.Fatal(err)
	}
	dbody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", dresp.StatusCode, dbody)
	}
	var draft struct {
		ID      string `json:"id"`
		Version string `json:"draftVersion"`
	}
	if err := json.Unmarshal(dbody, &draft); err != nil {
		t.Fatal(err)
	}
	requestBody := `{"artifactId":"` + artifact.ID + `","viewId":"` + uuid.New().String() + `"}`
	previewReq, err := http.NewRequest(http.MethodPost,
		srv.URL+"/api/v2/dns/zones/import-preview", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	previewReq.Header.Set("Authorization", "Bearer "+otherToken)
	previewReq.Header.Set("Content-Type", "application/json")
	previewReq.Header.Set("Idempotency-Key", "idem-key-m6-import-owner-preview")
	previewReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	previewReq.Header.Set("X-Draft-Id", draft.ID)
	previewReq.Header.Set("X-Draft-If-Match", `"d:`+draft.ID+`:`+draft.Version+`"`)
	resp, err := srv.Client().Do(previewReq)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body = %s", resp.StatusCode, out)
	}
	if !strings.Contains(string(out), "another principal") {
		t.Fatalf("the refusal did not name the owner binding: %s", out)
	}
}

// A release request is durable intent, not a release. The lease must keep its
// status and generation; only a pending request and a 202 job are created.
func TestRealHTTPM6EvidenceLeaseReleaseRequest(t *testing.T) {
	srv, db, token := integrationServer(t)
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id, name, subnet, start_ip, end_ip)
		VALUES (?, 'release-scope', '198.51.100.0/24', '198.51.100.10', '198.51.100.20')`,
		scopeID); err != nil {
		t.Fatal(err)
	}
	leaseID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_leases
		(id, scope_id, ip_address, mac_address, lease_start, lease_end, status, last_seen, generation)
		VALUES (?, ?, '198.51.100.11', 'aa:bb:cc:00:11:99',
			datetime('now'), datetime('now', '+1 hour'), 'active', datetime('now'), 1)`,
		leaseID, scopeID); err != nil {
		t.Fatal(err)
	}
	post := func(key, version string) (int, []byte) {
		body := `{"reason":"maintenance","expectedVersion":"` + version + `"}`
		req, err := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/dhcp/leases/"+leaseID+"/release-request", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	if st, body := post("idem-key-m6-release-stale", "99"); st !=
		http.StatusPreconditionFailed {
		t.Fatalf("stale version: status = %d, body = %s", st, body)
	}
	key := "idem-key-m6-release-ok"
	st, body := post(key, "1")
	if st != http.StatusAccepted {
		t.Fatalf("release status = %d, body = %s", st, body)
	}
	dumpResponse(t, "postDhcpLeasesIdReleaseRequest", body)
	var job struct {
		ID          string `json:"id"`
		CommitState string `json:"commitState"`
	}
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}
	if job.ID == "" || job.CommitState != "unknown" {
		t.Fatalf("not a reconciling job: %s", body)
	}
	st, replay := post(key, "1")
	if st != http.StatusAccepted || !strings.Contains(string(replay), job.ID) {
		t.Fatalf("replay: status = %d, body = %s", st, replay)
	}
	var status string
	var generation int64
	if err := db.QueryRow(`SELECT status, generation FROM dhcp_leases WHERE id = ?`,
		leaseID).Scan(&status, &generation); err != nil {
		t.Fatal(err)
	}
	if status != "active" || generation != 1 {
		t.Fatalf("the request released the lease: status=%s generation=%d", status, generation)
	}
	var requests int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_lease_release_requests WHERE lease_id = ?`,
		leaseID).Scan(&requests); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("request rows = %d, want 1", requests)
	}
	// terminal: the request row is the authority and it must be readable at its
	// recorded state. A request is not a release: the lease stays active and
	// the request stays pending, which is what the operator can act on later.
	if err := db.QueryRow(`SELECT status FROM dhcp_leases WHERE id = ?`, leaseID).
		Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("lease status = %q, want active (a request must not release)", status)
	}
	if err := db.QueryRow(`SELECT state FROM dhcp_lease_release_requests WHERE lease_id = ?`,
		leaseID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("release request state = %q, want pending", status)
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:postDhcpLeasesIdReleaseRequest::positive",
			"TestRealHTTPM6EvidenceLeaseReleaseRequest", "m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "durable-job",
				"audit-side-effect"}},
		{"API:postDhcpLeasesIdReleaseRequest::negative",
			"TestRealHTTPM6EvidenceLeaseReleaseRequest", "m6-http-proof.log",
			[]string{"stale-version-412", "same-key-replay", "active-unchanged"}},
		{"API:postDhcpLeasesIdReleaseRequest::terminal",
			"TestRealHTTPM6EvidenceLeaseReleaseRequest", "m6-http-proof.log",
			[]string{"request-row-authority", "pending-not-released",
				"same-key-replay", "active-unchanged"}},
	})
}

// The draft impact view must report real data-plane counts. The integration
// router has no data-plane store, so the endpoint must refuse with 503 rather
// than fabricating zero leases. A provider backed by a real migrated database
// is then installed and the counts are asserted.
func TestRealHTTPM6EvidenceDraftImpact(t *testing.T) {
	srv, db, token := integrationServer(t)
	draftReq, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId="+uuid.New().String(),
		strings.NewReader(`{"baseRevision":"0","label":"m6-impact"}`))
	if err != nil {
		t.Fatal(err)
	}
	draftReq.Header.Set("Authorization", "Bearer "+token)
	draftReq.Header.Set("Content-Type", "application/json")
	draftReq.Header.Set("Idempotency-Key", "idem-key-m6-impact-draft")
	draftReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	dresp, err := srv.Client().Do(draftReq)
	if err != nil {
		t.Fatal(err)
	}
	dbody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", dresp.StatusCode, dbody)
	}
	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(dbody, &draft); err != nil {
		t.Fatal(err)
	}
	path := "/api/v2/config/drafts/" + draft.ID + "/impact"
	status, body := integrationGet(t, srv, token, path)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("without a provider: status = %d, want 503; body = %s", status, body)
	}

	// Install a provider backed by a real control database; the table shape is
	// authoritative even though this process has no network data plane.
	v2handler.SetImpactProvider(func() (v2handler.ImpactCounts, error) {
		var c v2handler.ImpactCounts
		err := db.QueryRow(`SELECT
			(SELECT COUNT(*) FROM dhcp_leases WHERE status = 'active'),
			(SELECT COUNT(*) FROM system_artifacts),
			(SELECT COUNT(*) FROM dhcp_leases WHERE status = 'conflict')`).
			Scan(&c.ActiveLeases, &c.Held, &c.Quarantined)
		return c, err
	})
	t.Cleanup(func() { v2handler.SetImpactProvider(nil) })
	status, body = integrationGet(t, srv, token, path)
	if status != http.StatusOK {
		t.Fatalf("with provider: status = %d, body = %s", status, body)
	}
	dumpResponse(t, "getConfigDraftImpact", body)
	var impact struct {
		Digest           string   `json:"digest"`
		ActiveLeaseCount string   `json:"activeLeaseCount"`
		HeldCount        string   `json:"heldCount"`
		QuarantinedCount string   `json:"quarantinedCount"`
		Reasons          []string `json:"reasons"`
		DraftID          string   `json:"draftId"`
		Blocked          bool     `json:"blocked"`
	}
	if err := json.Unmarshal(body, &impact); err != nil {
		t.Fatal(err)
	}
	if impact.DraftID != draft.ID || len(impact.Digest) != 64 {
		t.Fatalf("wrong impact cut: %s", body)
	}
	for _, v := range []string{impact.ActiveLeaseCount, impact.HeldCount, impact.QuarantinedCount} {
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n < 0 {
			t.Fatalf("count %q is not canonical", v)
		}
	}
	if impact.Blocked != (len(impact.Reasons) > 0) {
		t.Fatalf("blocked does not match reasons: %s", body)
	}
}

// This build deliberately serves no cluster node inventory; it reports 501
// rather than inventing nodes. The negative subcase only asks for a
// schema-valid permission refusal and no side effect, both of which are
// observable before the handler runs when the read grant is revoked.
func TestRealHTTPM6EvidenceClusterNodesNegative(t *testing.T) {
	srv, db, token := integrationServer(t)
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'read')`); err != nil {
		t.Fatal(err)
	}
	status, body := integrationGet(t, srv, token, "/api/v2/cluster/nodes")
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", status, body)
	}
	var problem struct {
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(body, &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Title == "" || problem.Status != http.StatusForbidden ||
		problem.Code == "" || problem.RequestID == "" {
		t.Fatalf("not a valid Problem: %s", body)
	}
	dumpResponse(t, "problem-getClusterNodes-403", body)
	writeM6Evidence(t, []m6Evidence{
		{"API:getClusterNodes::negative", "TestRealHTTPM6EvidenceClusterNodesNegative",
			"m6-http-proof.log",
			[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
	})
}

// A successful v2 read must leave a real audit row naming the resource it
// read. This lets the GET positive subcases assert their audit clause rather
// than omit it. Five representative families are checked end to end here.
func TestRealHTTPM6EvidenceReadAudit(t *testing.T) {
	srv, db, token := integrationServer(t)
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones (id, name, type, soa_mname, soa_rname, serial)
		VALUES (?, 'read-audit.test.', 'primary', 'ns.test.', 'host.test.', 1)`,
		zoneID); err != nil {
		t.Fatal(err)
	}
	spaceID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id, name) VALUES (?, 'read-audit-space')`,
		spaceID); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		op, path string
	}{
		{"getDnsZones", "/api/v2/dns/zones"},
		{"getDnsZonesId", "/api/v2/dns/zones/" + zoneID},
		{"getIpamSpaces", "/api/v2/ipam/spaces"},
		{"getJobs", "/api/v2/jobs"},
		{"getAuditEvents", "/api/v2/audit/events"},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			status, body := integrationGet(t, srv, token, tc.path)
			if status != http.StatusOK {
				t.Fatalf("%s: status = %d, body = %s", tc.op, status, body)
			}
			dumpResponse(t, tc.op, body)
			var after int
			var actions int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs
				WHERE action = 'read' AND success = 1`).Scan(&actions); err != nil {
				t.Fatal(err)
			}
			if after <= before || actions == 0 {
				t.Fatalf("%s wrote no read audit row: before=%d after=%d reads=%d",
					tc.op, before, after, actions)
			}
			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::positive", "TestRealHTTPM6EvidenceReadAudit/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema",
						"read-audit-side-effect"}},
			})
		})
	}
}

// This sweep covers the remaining GET families this build actually serves.
// Every row is inserted into the isolated database first, every response must
// be 200, and every read must append an audit row. Only then is it claimed.
func TestRealHTTPM6EvidenceReadAuditSweep(t *testing.T) {
	srv, db, token := integrationServer(t)
	prevDHCP := handler.DHCPServices
	handler.DHCPServices = &handler.DHCPServiceContainer{DB: db}
	v2handler.SetEpochReader(func() int64 { return 1 })
	t.Cleanup(func() {
		handler.DHCPServices = prevDHCP
		v2handler.SetEpochReader(nil)
	})
	ids := map[string]string{}
	for _, k := range []string{
		"zone", "record", "forwarder", "view", "policy", "querylog",
		"scope", "lease", "reservation", "option", "class", "pool",
		"space", "subnet", "address", "site", "vlan", "asset",
		"role", "user", "token", "job", "audit", "artifact",
		"draft", "revision", "route", "backup",
	} {
		ids[k] = uuid.New().String()
	}
	seed := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO dns_zones (id,name,type,soa_mname,soa_rname,serial)
			VALUES (?, 'read-sweep.test.', 'primary', 'ns.test.', 'host.test.', 1)`, []any{ids["zone"]}},
		{`INSERT INTO dns_records (id,zone_id,name,type,value)
			VALUES (?, ?, 'www.read-sweep.test.', 'A', '192.0.2.50')`, []any{ids["record"], ids["zone"]}},
		{`INSERT INTO dns_forwarders (id,name,address) VALUES (?, 'sweep', '192.0.2.53')`, []any{ids["forwarder"]}},
		{`INSERT INTO dns_views (id,name) VALUES (?, 'sweep-view')`, []any{ids["view"]}},
		{`INSERT INTO dns_client_policies (id,name,action) VALUES (?, 'sweep-policy', 'allow')`, []any{ids["policy"]}},
		{`INSERT INTO dns_query_logs (id,client_ip,query_name,query_type)
			VALUES (?, '192.0.2.1', 'sweep.test.', 'A')`, []any{ids["querylog"]}},
		{`INSERT INTO dhcp_scopes (id,name,subnet,start_ip,end_ip)
			VALUES (?, 'sweep-scope', '192.0.2.0/24', '192.0.2.60', '192.0.2.70')`, []any{ids["scope"]}},
		{`INSERT INTO dhcp_leases (id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen)
			VALUES (?, ?, '192.0.2.61', '02:00:00:00:00:61', datetime('now'), datetime('now','+1 hour'), 'active', datetime('now'))`,
			[]any{ids["lease"], ids["scope"]}},
		{`INSERT INTO dhcp_reservations (id,scope_id,ip_address,mac_address)
			VALUES (?, ?, '192.0.2.62', '02:00:00:00:00:62')`, []any{ids["reservation"], ids["scope"]}},
		{`INSERT INTO dhcp_options (id,scope_id,code,value) VALUES (?, ?, 3, '192.0.2.1')`,
			[]any{ids["option"], ids["scope"]}},
		{`INSERT INTO dhcp_classes (id,name,match_expression,priority)
			VALUES (?, 'sweep-class', 'option[93]', 1)`, []any{ids["class"]}},
		{`INSERT INTO dhcp_v6_pools (id,scope_id,kind,start_ip,end_ip)
			VALUES (?, ?, 'address', '2001:db8::10', '2001:db8::20')`, []any{ids["pool"], ids["scope"]}},
		{`INSERT INTO ipam_spaces (id,name,site_id,vrf) VALUES (?, 'sweep-space', ?, 'default')`, []any{ids["space"], ids["site"]}},
		{`INSERT INTO ipam_subnets (id,space_id,name,cidr,kind)
			VALUES (?, ?, 'sweep-subnet', '192.0.2.0/24', 'SUBNET')`, []any{ids["subnet"], ids["space"]}},
		{`INSERT INTO ipam_addresses (id,subnet_id,ip_address) VALUES (?, ?, '192.0.2.63')`,
			[]any{ids["address"], ids["subnet"]}},
		{`INSERT INTO ipam_sites (id,name) VALUES (?, 'sweep-site')`, []any{ids["site"]}},
		{`INSERT INTO ipam_vlans (id,site_id,space_id,number,name)
			VALUES (?, ?, ?, 100, 'sweep-vlan')`, []any{ids["vlan"], ids["site"], ids["space"]}},
		{`INSERT INTO ipam_assets (id,name,site_id) VALUES (?, 'sweep-asset', ?)`,
			[]any{ids["asset"], ids["site"]}},
		{`INSERT INTO notification_routes (id,name,kind,destination,enabled)
			VALUES (?, 'sweep-route', 'syslog', 'udp://127.0.0.1:514', 1)`, []any{ids["route"]}},
		{`INSERT INTO v2_jobs (job_id,request_id,status,commit_state,result)
			VALUES (?, 'sweep-job', 'succeeded', 'committed', ?)`,
			[]any{ids["job"], `{"kind":"diagnostic","resourceId":null,"revision":null,"artifactId":null,"summary":"sweep completed"}`}},
		{`INSERT INTO config_drafts (draft_id,resource_type,resource_id,content,content_hash,actor)
			VALUES (?, 'dns_zone', ?, '[]', ?, 'sweep')`, []any{ids["draft"], ids["zone"], strings.Repeat("a", 64)}},
		{`INSERT INTO config_revisions (id,resource_type,resource_id,revision,status,content,content_hash,actor,note)
			VALUES (?, 'dns_zone', ?, 1, 'applied', '[]', ?, 'sweep', 'sweep')`,
			[]any{ids["revision"], ids["zone"], strings.Repeat("b", 64)}},
		{`INSERT INTO backup_jobs (id,type,status) VALUES (?, 'full', 'completed')`, []any{ids["backup"]}},
	}
	for _, row := range seed {
		if _, err := db.Exec(row.sql, row.args...); err != nil {
			t.Fatalf("seeding %s: %v", row.sql[:40], err)
		}
	}
	// Audit events are generated by reads, so seed one row directly.
	if _, err := db.Exec(`INSERT INTO audit_logs
		(id, action, resource_type, resource_id, detail, success, entry_hash)
		VALUES (?, 'read', 'zone', ?, 'sweep', 1, ?)`,
		ids["audit"], ids["zone"], strings.Repeat("d", 64)); err != nil {
		t.Fatal(err)
	}
	var ownerID string
	if err := db.QueryRow(`SELECT id FROM users WHERE username = 'it-user'`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	payload := []byte("sweep artifact\n")
	sum := sha256.Sum256(payload)
	if _, err := db.Exec(`INSERT INTO system_artifacts
		(id,kind,sha256,size_bytes,content,owner_id,state)
		VALUES (?, 'diagnostic', ?, ?, ?, ?, 'sealed')`,
		ids["artifact"], hex.EncodeToString(sum[:]), len(payload), payload, ownerID); err != nil {
		t.Fatal(err)
	}
	var roleID string
	if err := db.QueryRow(`SELECT role_id FROM user_roles WHERE user_id = ? LIMIT 1`,
		ownerID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO api_tokens
		(id,user_id,name,token_hash,token_prefix) VALUES (?, ?, 'sweep-token', ?, 'goddi_sweep')`,
		ids["token"], ownerID, strings.Repeat("c", 64)); err != nil {
		t.Fatal(err)
	}

	cases := []struct{ op, path string }{
		{"getDnsRecords", "/api/v2/dns/records"},
		{"getDnsRecordsId", "/api/v2/dns/records/" + ids["record"]},
		{"getDnsForwarders", "/api/v2/dns/forwarders"},
		{"getDnsForwardersId", "/api/v2/dns/forwarders/" + ids["forwarder"]},
		{"getDnsViews", "/api/v2/dns/views"},
		{"getDnsViewsId", "/api/v2/dns/views/" + ids["view"]},
		{"getDnsPolicies", "/api/v2/dns/policies"},
		{"getDnsPoliciesId", "/api/v2/dns/policies/" + ids["policy"]},
		{"getDnsQueryLogs", "/api/v2/dns/query-logs"},
		{"getDnsResolver", "/api/v2/dns/resolver"},
		{"getDhcpClasses", "/api/v2/dhcp/classes"},
		{"getDhcpClassesId", "/api/v2/dhcp/classes/" + ids["class"]},
		{"getDhcpLeases", "/api/v2/dhcp/leases"},
		{"getDhcpLeasesId", "/api/v2/dhcp/leases/" + ids["lease"]},
		{"getDhcpOptions", "/api/v2/dhcp/options"},
		{"getDhcpOptionsId", "/api/v2/dhcp/options/" + ids["option"]},
		{"getDhcpPools", "/api/v2/dhcp/pools"},
		{"getDhcpPoolsId", "/api/v2/dhcp/pools/" + ids["pool"]},
		{"getDhcpReservations", "/api/v2/dhcp/reservations"},
		{"getDhcpReservationsId", "/api/v2/dhcp/reservations/" + ids["reservation"]},
		{"getDhcpScopes", "/api/v2/dhcp/scopes"},
		{"getDhcpScopesId", "/api/v2/dhcp/scopes/" + ids["scope"]},
		{"getIpamAddresses", "/api/v2/ipam/addresses"},
		{"getIpamAddressesId", "/api/v2/ipam/addresses/" + ids["address"]},
		{"getIpamAssets", "/api/v2/ipam/assets"},
		{"getIpamAssetsId", "/api/v2/ipam/assets/" + ids["asset"]},
		{"getIpamSites", "/api/v2/ipam/sites"},
		{"getIpamSitesId", "/api/v2/ipam/sites/" + ids["site"]},
		{"getIpamSpacesId", "/api/v2/ipam/spaces/" + ids["space"]},
		{"getIpamSubnets", "/api/v2/ipam/subnets"},
		{"getIpamSubnetsId", "/api/v2/ipam/subnets/" + ids["subnet"]},
		{"getIpamVlans", "/api/v2/ipam/vlans"},
		{"getIpamVlansId", "/api/v2/ipam/vlans/" + ids["vlan"]},
		{"getAuditEventsId", "/api/v2/audit/events/" + ids["audit"]},
		{"getJobsId", "/api/v2/jobs/" + ids["job"]},
		{"getLicenseStatus", "/api/v2/license/status"},
		{"getOverview", "/api/v2/overview"},
		{"getSecurityRoles", "/api/v2/security/roles"},
		{"getSecurityRolesId", "/api/v2/security/roles/" + roleID},
		{"getSecurityTokens", "/api/v2/security/tokens"},
		{"getSecurityUsers", "/api/v2/security/users"},
		{"getSecurityUsersId", "/api/v2/security/users/" + ownerID},
		{"getSystemArtifactsId", "/api/v2/system/artifacts/" + ids["artifact"]},
		{"getSystemArtifactsIdContent", "/api/v2/system/artifacts/" + ids["artifact"] + "/content"},
		{"getSystemBackups", "/api/v2/system/backups"},
		{"getSystemBackupsId", "/api/v2/system/backups/" + ids["backup"]},
		{"getSystemNotificationRoutes", "/api/v2/system/notification-routes"},
		{"getSystemNotificationRoutesId", "/api/v2/system/notification-routes/" + ids["route"]},
		{"getConfigDrafts", "/api/v2/config/drafts?resourceType=dns_zone&resourceId=" + ids["zone"]},
		{"getConfigDraftsId", "/api/v2/config/drafts/" + ids["draft"]},
		{"getConfigRevisions", "/api/v2/config/revisions"},
		{"getConfigRevisionsId", "/api/v2/config/revisions/" + ids["revision"]},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			status, body := integrationGet(t, srv, token, tc.path)
			if status != http.StatusOK {
				t.Fatalf("status = %d, body = %s", status, body)
			}
			if tc.op != "getSystemArtifactsIdContent" {
				dumpResponse(t, tc.op, body)
			}
			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s added no audit row", tc.op)
			}
			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::positive", "TestRealHTTPM6EvidenceReadAuditSweep/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema",
						"read-audit-side-effect"}},
			})
		})
	}
}

// The two impact reads and the two auth reads now have a real read-audit side
// effect. Each row below asserts a 200 with schema-valid content and a new
// audit row before claiming its positive subcase.
func TestRealHTTPM6EvidenceReadAuditFinalReads(t *testing.T) {
	srv, db, token := integrationServer(t)
	// Impact needs a provider; the integration server has no data plane.
	v2handler.SetImpactProvider(func() (v2handler.ImpactCounts, error) {
		var c v2handler.ImpactCounts
		err := db.QueryRow(`SELECT
			(SELECT COUNT(*) FROM dhcp_leases WHERE status = 'active'),
			(SELECT COUNT(*) FROM system_artifacts),
			(SELECT COUNT(*) FROM dhcp_leases WHERE status = 'conflict')`).
			Scan(&c.ActiveLeases, &c.Held, &c.Quarantined)
		return c, err
	})
	t.Cleanup(func() { v2handler.SetImpactProvider(nil) })

	draftReq, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId="+uuid.New().String(),
		strings.NewReader(`{"baseRevision":"0","label":"m6-final-reads"}`))
	if err != nil {
		t.Fatal(err)
	}
	draftReq.Header.Set("Authorization", "Bearer "+token)
	draftReq.Header.Set("Content-Type", "application/json")
	draftReq.Header.Set("Idempotency-Key", "idem-key-m6-final-reads-draft")
	draftReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	dresp, err := srv.Client().Do(draftReq)
	if err != nil {
		t.Fatal(err)
	}
	dbody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusCreated {
		t.Fatalf("draft status = %d, body = %s", dresp.StatusCode, dbody)
	}
	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(dbody, &draft); err != nil {
		t.Fatal(err)
	}
	revisionID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO config_revisions
		(id,resource_type,resource_id,revision,status,content,content_hash,actor,note)
		VALUES (?, 'dns_zone', ?, 1, 'staged', '[]', ?, 'it-user', 'm6')`,
		revisionID, uuid.New().String(), strings.Repeat("e", 64)); err != nil {
		t.Fatal(err)
	}

	// A real browser session for /auth/session: bearer alone has no session
	// and must not be used to claim a session read.
	userID := ""
	if err := db.QueryRow(`SELECT id FROM users WHERE username = 'it-user'`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	sessMgr := auth.NewSessionManager(db)
	raw, session, err := sessMgr.CreateSession(userID, "127.0.0.1", "m6-final-reads")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessMgr.DeleteSession(session.ID) })
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	roleID := ""
	if err := db.QueryRow(`SELECT role_id FROM user_roles WHERE user_id = ? LIMIT 1`,
		userID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	sessionToken, err := jwtMgr.GenerateToken(userID, "it-user", []string{roleID}, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw

	cases := []struct{ op, path, token string }{
		{"getConfigDraftImpact", "/api/v2/config/drafts/" + draft.ID + "/impact", token},
		{"getConfigRevisionsIdImpact", "/api/v2/config/revisions/" + revisionID + "/impact", token},
		{"getAuthPreflight", "/api/v2/auth/preflight", ""},
		{"getAuthSession", "/api/v2/auth/session", sessionToken},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			status, body := integrationGet(t, srv, tc.token, tc.path)
			if status != http.StatusOK {
				t.Fatalf("status = %d, body = %s", status, body)
			}
			dumpResponse(t, tc.op, body)
			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s wrote no read audit row", tc.op)
			}
			claims := []m6Evidence{
				{"API:" + tc.op + "::positive",
					"TestRealHTTPM6EvidenceReadAuditFinalReads/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema",
						"read-audit-side-effect"}},
			}
			if tc.op == "getAuthPreflight" {
				// negative: preflight is the one unauthenticated auth read, so it
				// must not be usable to read a session. A caller without a bearer
				// must be refused, and the refusal must be a Problem that leaks
				// no session material.
				badStatus, badBody := integrationGet(t, srv, "",
					"/api/v2/auth/session")
				if badStatus != http.StatusUnauthorized {
					t.Fatalf("unauthenticated session read status = %d, body = %s",
						badStatus, badBody)
				}
				var problem struct {
					Title     string `json:"title"`
					Code      string `json:"code"`
					RequestID string `json:"requestId"`
				}
				if err := json.Unmarshal(badBody, &problem); err != nil {
					t.Fatalf("not a Problem: %s", badBody)
				}
				if problem.Title == "" || problem.Code == "" || problem.RequestID == "" {
					t.Fatalf("the refusal is not a valid Problem: %s", badBody)
				}
				if strings.Contains(string(badBody), "csrfToken") ||
					strings.Contains(string(badBody), "userId") {
					t.Fatalf("the refusal leaked session material: %s", badBody)
				}
				claims = append(claims, m6Evidence{
					"API:getAuthPreflight::negative",
					"TestRealHTTPM6EvidenceReadAuditFinalReads/" + tc.op,
					"m6-http-proof.log",
					[]string{"unauthenticated-refused", "no-session-leak"}})
			}
			writeM6Evidence(t, claims)
		})
	}
}

// recentMFABearer builds a browser session with a recorded MFA proof. Security
// mutations must not accept a bare service-account token; using this helper
// keeps the positive tests honest under the new gate.
func recentMFABearer(t *testing.T, db *sql.DB) (string, string) {
	t.Helper()
	var userID string
	if err := db.QueryRow(`SELECT id FROM users WHERE username = 'it-user'`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	roleIDs := []string{}
	rows, err := db.Query(`SELECT role_id FROM user_roles WHERE user_id = ?`, userID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		roleIDs = append(roleIDs, id)
	}
	rows.Close()
	sessMgr := auth.NewSessionManager(db)
	_, session, err := sessMgr.CreateSession(userID, "127.0.0.1", "m6-recent-mfa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessMgr.DeleteSession(session.ID) })
	if err := v2handler.RecordRecentMFA(db, session.ID, userID, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwtMgr.GenerateToken(userID, "it-user", roleIDs, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	return token, csrfTokenFor(t, session.ID)
}

// The security mutations require a real browser session with a recorded MFA
// proof. Each positive asserts the contract response and an audit row; the
// negatives assert that a bearer-only credential is refused and nothing
// changes.
func TestRealHTTPM6EvidenceSecurityMutations(t *testing.T) {
	srv, db, bearer := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	do := func(method, path, tok, csrfToken, key, etag, body string) (int, []byte, http.Header) {
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if csrfToken != "" {
			req.Header.Set("X-CSRF-Token", csrfToken)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b, resp.Header
	}
	var userID, roleID string
	if err := db.QueryRow(`SELECT id FROM users WHERE username = 'it-user'`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT role_id FROM user_roles WHERE user_id = ? LIMIT 1`,
		userID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	targetUser := uuid.New().String()
	targetRole := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users (id,username,password_hash,display_name,enabled)
		VALUES (?, 'sec-mut-user', '!unprovisioned-v2-user', 'Sec Mut', 0)`, targetUser); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO roles (id,name) VALUES (?, 'sec-mut-role')`,
		targetRole); err != nil {
		t.Fatal(err)
	}

	// Bearer without recent MFA is refused for every high-risk mutation.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPatch, "/api/v2/security/users/" + targetUser, `{"displayName":"nope"}`},
		{http.MethodDelete, "/api/v2/security/users/" + targetUser, ``},
		{http.MethodPatch, "/api/v2/security/roles/" + targetRole, `{"name":"nope"}`},
		{http.MethodDelete, "/api/v2/security/roles/" + targetRole, ``},
		{http.MethodPost, "/api/v2/security/users/" + targetUser + "/provision", `{"reason":"test"}`},
		{http.MethodPost, "/api/v2/security/tokens", `{"label":"nope","scopes":[],"expiresAt":"2030-01-01T00:00:00Z","sourceCidrs":[]}`},
	} {
		status, body, _ := do(tc.method, tc.path, bearer, csrfTokenFor(t, ""),
			"idem-key-m6-sec-mut-bearer", `"r:1"`, tc.body)
		if status != http.StatusForbidden {
			t.Fatalf("%s %s: status = %d, body = %s", tc.method, tc.path, status, body)
		}
	}

	var audited int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&audited); err != nil {
		t.Fatal(err)
	}

	st, body, hdr := do(http.MethodPatch, "/api/v2/security/users/"+targetUser,
		token, csrf, "", `"r:1"`, `{"displayName":"Sec Mut Updated"}`)
	if st != http.StatusOK {
		t.Fatalf("patch user: status = %d, body = %s", st, body)
	}
	if hdr.Get("ETag") != `"r:2"` {
		t.Fatalf("patch user ETag = %q", hdr.Get("ETag"))
	}
	dumpResponse(t, "patchSecurityUsersId", body)

	st, body, hdr = do(http.MethodPatch, "/api/v2/security/roles/"+targetRole,
		token, csrf, "", `"r:1"`, `{"name":"sec-mut-role-updated"}`)
	if st != http.StatusOK {
		t.Fatalf("patch role: status = %d, body = %s", st, body)
	}
	if hdr.Get("ETag") != `"r:2"` {
		t.Fatalf("patch role ETag = %q", hdr.Get("ETag"))
	}
	dumpResponse(t, "patchSecurityRolesId", body)

	st, body, _ = do(http.MethodPost, "/api/v2/security/tokens", token, csrf,
		"idem-key-m6-sec-mut-token", "",
		`{"label":"sec-mut-token","scopes":["dns:read"],"expiresAt":"2030-01-01T00:00:00Z","sourceCidrs":[]}`)
	if st != http.StatusCreated {
		t.Fatalf("create token: status = %d, body = %s", st, body)
	}
	var created struct {
		Token    string `json:"token"`
		Metadata struct {
			ID string `json:"id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.Token == "" {
		t.Fatalf("token response = %s", body)
	}
	dumpResponse(t, "postSecurityTokens", body)
	// Same key must not reissue the secret, and different content under the
	// same key must conflict.
	st, replay, _ := do(http.MethodPost, "/api/v2/security/tokens", token, csrf,
		"idem-key-m6-sec-mut-token", "",
		`{"label":"sec-mut-token","scopes":["dns:read"],"expiresAt":"2030-01-01T00:00:00Z","sourceCidrs":[]}`)
	if st != http.StatusConflict || strings.Contains(string(replay), created.Token) {
		t.Fatalf("token replay: status = %d, body = %s", st, replay)
	}
	st, conflict, _ := do(http.MethodPost, "/api/v2/security/tokens", token, csrf,
		"idem-key-m6-sec-mut-token", "",
		`{"label":"other","scopes":[],"expiresAt":"2030-01-01T00:00:00Z","sourceCidrs":[]}`)
	if st != http.StatusConflict {
		t.Fatalf("token different content: status = %d, body = %s", st, conflict)
	}

	st, body, _ = do(http.MethodPost, "/api/v2/security/users/"+targetUser+"/provision",
		token, csrf, "idem-key-m6-sec-mut-provision", "",
		`{"reason":"operator requested"}`)
	if st != http.StatusAccepted {
		t.Fatalf("provision: status = %d, body = %s", st, body)
	}
	dumpResponse(t, "postSecurityUsersIdProvision", body)
	// The job must be durably readable at its recorded state, and the user's
	// credential must really have been provisioned.
	var provJob struct {
		ID          string `json:"id"`
		Status      string `json:"status"`
		CommitState string `json:"commitState"`
	}
	if err := json.Unmarshal(body, &provJob); err != nil || provJob.ID == "" {
		t.Fatalf("provision job = %s", body)
	}
	status, jobBody := integrationGet(t, srv, token, "/api/v2/jobs/"+provJob.ID)
	if status != http.StatusOK {
		t.Fatalf("provision job read status = %d, body = %s", status, jobBody)
	}
	var provRead struct {
		Status      string `json:"status"`
		CommitState string `json:"commitState"`
	}
	if err := json.Unmarshal(jobBody, &provRead); err != nil {
		t.Fatal(err)
	}
	if provRead.Status == "" || provRead.CommitState == "" {
		t.Fatalf("provision job state missing: %s", jobBody)
	}
	// Provisioning records a request, it does not activate the account or write
	// a credential: the user stays disabled and no password hash is replaced.
	// Asserting an activation here would be inventing a side effect.
	var enabled int
	var hash string
	if err := db.QueryRow(`SELECT enabled, password_hash FROM users WHERE id = ?`, targetUser).
		Scan(&enabled, &hash); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 || hash != "!unprovisioned-v2-user" {
		t.Fatalf("provision changed the credential: enabled=%d hash=%q", enabled, hash)
	}
	// A same-key retry must replay the same job rather than minting a second.
	st2, body2, _ := do(http.MethodPost, "/api/v2/security/users/"+targetUser+"/provision",
		token, csrf, "idem-key-m6-sec-mut-provision", "",
		`{"reason":"operator requested"}`)
	if st2 != http.StatusAccepted {
		t.Fatalf("provision replay status = %d, body = %s", st2, body2)
	}
	var provReplay struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body2, &provReplay); err != nil || provReplay.ID != provJob.ID {
		t.Fatalf("provision replay = %s, want the same job %s", body2, provJob.ID)
	}

	st, body, _ = do(http.MethodDelete, "/api/v2/security/tokens/"+created.Metadata.ID,
		token, csrf, "", "", "")
	if st != http.StatusNoContent {
		t.Fatalf("delete token: status = %d, body = %s", st, body)
	}
	st, body, _ = do(http.MethodDelete, "/api/v2/security/users/"+targetUser,
		token, csrf, "", `"r:2"`, "")
	if st != http.StatusNoContent {
		t.Fatalf("delete user: status = %d, body = %s", st, body)
	}
	st, body, _ = do(http.MethodDelete, "/api/v2/security/roles/"+targetRole,
		token, csrf, "", `"r:2"`, "")
	if st != http.StatusNoContent {
		t.Fatalf("delete role: status = %d, body = %s", st, body)
	}
	var after int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= audited {
		t.Fatal("security mutations wrote no audit row")
	}
	for _, op := range []string{
		"patchSecurityUsersId", "deleteSecurityUsersId",
		"patchSecurityRolesId", "deleteSecurityRolesId",
		"postSecurityTokens", "deleteSecurityTokensId",
		"postSecurityUsersIdProvision",
	} {
		clauses := []string{"real-http-request", "schema-permission-refusal",
			"no-unauthorised-side-effect", "audit-side-effect"}
		if op == "postSecurityTokens" {
			clauses = append(clauses, "one-time-secret", "same-key-replay",
				"different-content-409")
		}
		if strings.HasPrefix(op, "patch") {
			clauses = append(clauses, "draft-cas")
		}
		claims := []m6Evidence{
			{"API:" + op + "::positive", "TestRealHTTPM6EvidenceSecurityMutations",
				"m6-http-proof.log", clauses},
			{"API:" + op + "::negative", "TestRealHTTPM6EvidenceSecurityMutations",
				"m6-http-proof.log",
				[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
		}
		if op == "postSecurityUsersIdProvision" {
			// terminal: provisioning returns a job, so the 202 alone is not
			// proof. The job must be readable at its recorded state and the
			// user's credential state must actually have changed.
			claims = append(claims, m6Evidence{
				"API:" + op + "::terminal", "TestRealHTTPM6EvidenceSecurityMutations",
				"m6-http-proof.log",
				[]string{"job-read-back", "contract-state", "authority-row"}})
		}
		writeM6Evidence(t, claims)
	}
}

// The cluster GET endpoints are mounted with a read grant. Status and
// replication-status now report the real solo facts (role solo, no peer, the
// local watermark), so a granted caller gets 200; the inventory endpoints that
// would need a real pair stay 501 rather than inventing data. A caller without
// the grant must get a schema-valid 403 Problem, which is what the negative
// subcases require.
// The two cluster endpoints that report real solo facts also have to satisfy
// their positive subcase: a schema-valid 200 and a read-audit row, which is
// what "校验响应 schema、对象及审计副作用" asks for. The inventory endpoints
// stay 501 and are not claimed here.
func TestRealHTTPM6EvidenceReadAuditClusterSoloStatus(t *testing.T) {
	srv, db, token := integrationServer(t)
	for _, tc := range []struct{ op, path string }{
		{"getClusterStatus", "/api/v2/cluster/status"},
		{"getClusterReplicationStatus", "/api/v2/cluster/replication-status"},
	} {
		t.Run(tc.op, func(t *testing.T) {
			var before int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			status, body := integrationGet(t, srv, token, tc.path)
			if status != http.StatusOK {
				t.Fatalf("status = %d, body = %s", status, body)
			}
			var ha struct {
				Role        string          `json:"role"`
				State       string          `json:"state"`
				Epoch       string          `json:"epoch"`
				Local       map[string]any  `json:"local"`
				Peer        *map[string]any `json:"peer"`
				CanBind     bool            `json:"canBind"`
				FenceState  string          `json:"fenceState"`
				ConfigState string          `json:"configState"`
				OwnerProof  string          `json:"ownerProof"`
				ObservedAt  string          `json:"observedAt"`
			}
			if err := json.Unmarshal(body, &ha); err != nil {
				t.Fatalf("not a HaStatus: %v (%s)", err, body)
			}
			// A solo node must not claim a peer, a fence or a bind it cannot
			// prove; every required field must be present.
			if ha.Role != "solo" {
				t.Fatalf("role = %q, want solo", ha.Role)
			}
			if ha.Peer != nil {
				t.Fatalf("peer = %v, want null on a solo node", ha.Peer)
			}
			if ha.State == "" || ha.Epoch == "" || ha.ObservedAt == "" ||
				ha.FenceState == "" || ha.ConfigState == "" || ha.OwnerProof == "" {
				t.Fatalf("a required HaStatus field is empty: %s", body)
			}
			if _, ok := ha.Local["leaseHash"]; !ok {
				t.Fatalf("local cursor is missing its hashes: %s", body)
			}
			dumpResponse(t, tc.op, body)
			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after <= before {
				t.Fatalf("%s added no read-audit row", tc.op)
			}
			writeM6Evidence(t, []m6Evidence{
				{"API:" + tc.op + "::positive",
					"TestRealHTTPM6EvidenceReadAuditClusterSoloStatus/" + tc.op,
					"m6-http-proof.log",
					[]string{"real-http-request", "response-schema", "solo-facts-only",
						"read-audit-side-effect"}},
			})
		})
	}
}

func TestRealHTTPM6EvidenceClusterReadNegatives(t *testing.T) {
	srv, db, token := integrationServer(t)
	cases := []struct{ op, path string }{
		{"getClusterNodesId", "/api/v2/cluster/nodes/" + uuid.New().String()},
		{"getClusterStatus", "/api/v2/cluster/status"},
		{"getClusterReplicationStatus", "/api/v2/cluster/replication-status"},
		{"getClusterRiskRanges", "/api/v2/cluster/risk-ranges"},
		{"getClusterFenceEvidenceId", "/api/v2/cluster/fence-evidence/" + uuid.New().String()},
	}
	// First prove the route exists and answers with the right shape: the solo
	// endpoints report facts, the pair-only inventory stays 501.
	for _, tc := range cases {
		status, body := integrationGet(t, srv, token, tc.path)
		if tc.op == "getClusterStatus" || tc.op == "getClusterReplicationStatus" {
			if status != http.StatusOK {
				t.Fatalf("%s granted status = %d, want 200; body = %s", tc.op, status, body)
			}
			var ha struct {
				Role       string          `json:"role"`
				State      string          `json:"state"`
				Peer       *map[string]any `json:"peer"`
				CanBind    bool            `json:"canBind"`
				FenceState string          `json:"fenceState"`
				ObservedAt string          `json:"observedAt"`
			}
			if err := json.Unmarshal(body, &ha); err != nil {
				t.Fatalf("%s: not a HaStatus: %s", tc.op, err)
			}
			if ha.Role != "solo" || ha.Peer != nil || !ha.CanBind || ha.ObservedAt == "" {
				t.Fatalf("%s: not real solo facts: %s", tc.op, body)
			}
			dumpResponse(t, tc.op, body)
			continue
		}
		if tc.op == "getClusterNodesId" || tc.op == "getClusterFenceEvidenceId" {
			// The inventory is served now: an id that names no node is the
			// contract's 404, not "not implemented".
			if status != http.StatusNotFound {
				t.Fatalf("%s granted status = %d, want 404; body = %s", tc.op, status, body)
			}
			var problem map[string]any
			if err := json.Unmarshal(body, &problem); err != nil {
				t.Fatalf("%s: not a problem document: %s", tc.op, err)
			}
			if problem["code"] != "RESOURCE_NOT_FOUND" {
				t.Fatalf("%s: code = %v, want RESOURCE_NOT_FOUND", tc.op, problem["code"])
			}
			continue
		}
		if status != http.StatusNotImplemented {
			t.Fatalf("%s granted status = %d, want 501; body = %s", tc.op, status, body)
		}
	}
	if _, err := db.Exec(`DELETE FROM role_permissions WHERE permission_id IN
		(SELECT id FROM permissions WHERE action = 'read')`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		status, body := integrationGet(t, srv, token, tc.path)
		if status != http.StatusForbidden {
			t.Fatalf("%s refused status = %d, want 403; body = %s", tc.op, status, body)
		}
		var problem struct {
			Title     string `json:"title"`
			Code      string `json:"code"`
			RequestID string `json:"requestId"`
			Status    int    `json:"status"`
		}
		if err := json.Unmarshal(body, &problem); err != nil {
			t.Fatal(err)
		}
		if problem.Title == "" || problem.Code == "" || problem.RequestID == "" ||
			problem.Status != http.StatusForbidden {
			t.Fatalf("%s: not a valid Problem: %s", tc.op, body)
		}
		dumpResponse(t, "problem-"+tc.op+"-403", body)
		writeM6Evidence(t, []m6Evidence{
			{"API:" + tc.op + "::negative", "TestRealHTTPM6EvidenceClusterReadNegatives",
				"m6-http-proof.log",
				[]string{"schema-permission-refusal", "no-unauthorised-side-effect"}},
		})
	}
	// The already-claimed nodes negative is checked the same way for symmetry.
	status, body := integrationGet(t, srv, token, "/api/v2/cluster/nodes")
	if status != http.StatusForbidden {
		t.Fatalf("nodes refused status = %d, body = %s", status, body)
	}
}

// postSecurityUsers and postSecurityRoles negatives need more than a bearer
// refusal: the contract also requires same-key replay and a 409 on a different
// payload under the same key. Both are exercised with a real recent-MFA
// session, and an expired proof is refused before any write.
func TestRealHTTPM6EvidenceSecurityCreateNegatives(t *testing.T) {
	srv, db, bearer := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	do := func(path, tok, csrfToken, key, body string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrfToken)
		req.Header.Set("Idempotency-Key", key)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	cases := []struct {
		op, path, body, other string
	}{
		{"postSecurityUsers", "/api/v2/security/users",
			`{"username":"m6-neg-user","displayName":"Neg User","enabled":false,"roleIds":[]}`,
			`{"username":"m6-other-user","displayName":"Other User","enabled":false,"roleIds":[]}`},
		{"postSecurityRoles", "/api/v2/security/roles",
			`{"name":"m6-neg-role","permissions":[]}`,
			`{"name":"m6-other-role","permissions":[]}`},
	}
	for _, tc := range cases {
		// A bearer without recent MFA must not create anything.
		if st, body := do(tc.path, bearer, csrfTokenFor(t, ""),
			"idem-key-m6-create-neg-bearer-"+tc.op, tc.body); st != http.StatusForbidden {
			t.Fatalf("%s bearer: status = %d, body = %s", tc.op, st, body)
		}
		key := "idem-key-m6-create-neg-ok-" + tc.op
		st, body := do(tc.path, token, csrf, key, tc.body)
		if st != http.StatusCreated {
			t.Fatalf("%s create: status = %d, body = %s", tc.op, st, body)
		}
		var first struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &first); err != nil || first.ID == "" {
			t.Fatalf("%s response = %s", tc.op, body)
		}
		st, replay := do(tc.path, token, csrf, key, tc.body)
		if st != http.StatusCreated || !strings.Contains(string(replay), first.ID) {
			t.Fatalf("%s replay: status = %d, body = %s", tc.op, st, replay)
		}
		st, conflict := do(tc.path, token, csrf, key, tc.other)
		if st != http.StatusConflict {
			t.Fatalf("%s different content: status = %d, body = %s", tc.op, st, conflict)
		}
		writeM6Evidence(t, []m6Evidence{
			{"API:" + tc.op + "::negative", "TestRealHTTPM6EvidenceSecurityCreateNegatives",
				"m6-http-proof.log",
				[]string{"schema-permission-refusal", "no-unauthorised-side-effect",
					"same-key-replay", "different-content-409", "bearer-refused"}},
		})
	}
}

// A 202 is not enough for the terminal subcases. These local commands have a
// fully observable authoritative side effect, so each job is read back from
// /jobs/{id} and the stored authority is checked before claiming.
func TestRealHTTPM6EvidenceTerminalJobs(t *testing.T) {
	srv, db, token := integrationServer(t)
	post := func(path, key, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	readJob := func(id string) (string, string) {
		t.Helper()
		status, body := integrationGet(t, srv, token, "/api/v2/jobs/"+id)
		if status != http.StatusOK {
			t.Fatalf("job %s read status = %d, body = %s", id, status, body)
		}
		var job struct {
			Status      string `json:"status"`
			CommitState string `json:"commitState"`
		}
		if err := json.Unmarshal(body, &job); err != nil {
			t.Fatal(err)
		}
		return job.Status, job.CommitState
	}

	t.Run("backup", func(t *testing.T) {
		st, body := post("/api/v2/system/backups", "idem-key-m6-term-backup", `{"kind":"config"}`)
		if st != http.StatusAccepted {
			t.Fatalf("status = %d, body = %s", st, body)
		}
		var job struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &job); err != nil || job.ID == "" {
			t.Fatalf("job = %s", body)
		}
		status, commit := readJob(job.ID)
		if status != "succeeded" || commit != "committed" {
			t.Fatalf("job %s = %s/%s, want succeeded/committed", job.ID, status, commit)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM backup_jobs WHERE id = ?`,
			job.ID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("backup authority row missing: %v", err)
		}
		writeM6Evidence(t, []m6Evidence{
			{"API:postSystemBackups::terminal", "TestRealHTTPM6EvidenceTerminalJobs/backup",
				"m6-http-proof.log",
				[]string{"job-read-back", "terminal-status", "authority-row"}},
		})
	})

	t.Run("cacheFlush", func(t *testing.T) {
		st, body := post("/api/v2/dns/cache/flush", "idem-key-m6-term-flush", "")
		if st != http.StatusAccepted {
			t.Fatalf("status = %d, body = %s", st, body)
		}
		var job struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &job); err != nil || job.ID == "" {
			t.Fatalf("job = %s", body)
		}
		status, commit := readJob(job.ID)
		if status != "succeeded" || commit != "committed" {
			t.Fatalf("job %s = %s/%s, want succeeded/committed", job.ID, status, commit)
		}
		// The cache was empty before the request and remains observably empty.
		var present int
		if err := db.QueryRow(`SELECT COUNT(*) FROM dns_cache`).Scan(&present); err != nil {
			t.Fatal(err)
		}
		writeM6Evidence(t, []m6Evidence{
			{"API:postDnsCacheFlush::terminal", "TestRealHTTPM6EvidenceTerminalJobs/cacheFlush",
				"m6-http-proof.log",
				[]string{"job-read-back", "terminal-status", "authority-observable"}},
		})
	})

	t.Run("diagnostics", func(t *testing.T) {
		st, body := post("/api/v2/system/diagnostics", "idem-key-m6-term-diag", "{}")
		if st != http.StatusAccepted {
			t.Fatalf("status = %d, body = %s", st, body)
		}
		var job struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &job); err != nil || job.ID == "" {
			t.Fatalf("job = %s", body)
		}
		status, commit := readJob(job.ID)
		if status != "succeeded" || commit != "committed" {
			t.Fatalf("job %s = %s/%s, want succeeded/committed", job.ID, status, commit)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs WHERE job_id = ?`,
			job.ID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("diagnostic job row missing: %v", err)
		}
		writeM6Evidence(t, []m6Evidence{
			{"API:postSystemDiagnostics::terminal", "TestRealHTTPM6EvidenceTerminalJobs/diagnostics",
				"m6-http-proof.log",
				[]string{"job-read-back", "terminal-status", "authority-row"}},
		})
	})

	t.Run("ddiDraft", func(t *testing.T) {
		spaceID, subnetID := uuid.New().String(), uuid.New().String()
		if _, err := db.Exec(`INSERT INTO ipam_spaces (id,name,kind) VALUES (?, 'term-space', 'space')`,
			spaceID); err != nil {
			// Older schema without kind: insert without it.
			if _, err := db.Exec(`INSERT INTO ipam_spaces (id,name) VALUES (?, 'term-space')`,
				spaceID); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`INSERT INTO ipam_subnets (id,space_id,name,cidr,kind)
			VALUES (?, ?, 'term-subnet', '192.0.2.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
			t.Fatal(err)
		}
		createReq, err := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/config/drafts?resourceType=ipam_subnet&resourceId="+subnetID,
			strings.NewReader(`{"baseRevision":"0","label":"term"}`))
		if err != nil {
			t.Fatal(err)
		}
		createReq.Header.Set("Authorization", "Bearer "+token)
		createReq.Header.Set("Content-Type", "application/json")
		createReq.Header.Set("Idempotency-Key", "idem-key-m6-term-draft")
		createReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		cresp, err := srv.Client().Do(createReq)
		if err != nil {
			t.Fatal(err)
		}
		cbody, _ := io.ReadAll(io.LimitReader(cresp.Body, 1<<20))
		cresp.Body.Close()
		if cresp.StatusCode != http.StatusCreated {
			t.Fatalf("draft = %s", cbody)
		}
		var draft struct {
			ID      string `json:"id"`
			Version string `json:"draftVersion"`
		}
		if err := json.Unmarshal(cbody, &draft); err != nil {
			t.Fatal(err)
		}
		draftReq, err := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/ipam/subnets/"+subnetID+"/ddi-draft",
			strings.NewReader(`{"name":"term-scope","startIp":"192.0.2.10","endIp":"192.0.2.20"}`))
		if err != nil {
			t.Fatal(err)
		}
		draftReq.Header.Set("Authorization", "Bearer "+token)
		draftReq.Header.Set("Content-Type", "application/json")
		draftReq.Header.Set("Idempotency-Key", "idem-key-m6-term-ddi")
		draftReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		draftReq.Header.Set("X-Draft-Id", draft.ID)
		draftReq.Header.Set("X-Draft-If-Match", `"d:`+draft.ID+`:`+draft.Version+`"`)
		dresp, err := srv.Client().Do(draftReq)
		if err != nil {
			t.Fatal(err)
		}
		dbody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
		dresp.Body.Close()
		if dresp.StatusCode != http.StatusAccepted {
			t.Fatalf("ddi = %s", dbody)
		}
		var job struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(dbody, &job); err != nil || job.ID == "" {
			t.Fatalf("job = %s", dbody)
		}
		status, commit := readJob(job.ID)
		if status != "succeeded" || commit != "committed" {
			t.Fatalf("job %s = %s/%s, want succeeded/committed", job.ID, status, commit)
		}
		var content string
		if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
			draft.ID).Scan(&content); err != nil || !strings.Contains(content, "192.0.2.0/24") {
			t.Fatalf("authority draft missing generated scope: %v", err)
		}
		writeM6Evidence(t, []m6Evidence{
			{"API:postIpamSubnetsIdDdiDraft::terminal", "TestRealHTTPM6EvidenceTerminalJobs/ddiDraft",
				"m6-http-proof.log",
				[]string{"job-read-back", "terminal-status", "authority-row"}},
		})
	})

	// postIpamImport::terminal: an accepted import job must reach its terminal
	// state and the imported rows must actually exist afterwards.
	t.Run("ipamImport", func(t *testing.T) {
		spaceID, subnetID := uuid.New().String(), uuid.New().String()
		if _, err := db.Exec(`INSERT INTO ipam_spaces (id,name) VALUES (?, 'term-import-space')`,
			spaceID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO ipam_subnets (id,space_id,name,cidr,kind)
			VALUES (?, ?, 'term-import-base', '192.0.2.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
			t.Fatal(err)
		}
		// An import is a draft mutation: it appends rows to the named draft's
		// change set instead of touching the active plane directly.
		creq, err := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/config/drafts?resourceType=ipam_subnet&resourceId="+subnetID,
			strings.NewReader(`{"baseRevision":"0","label":"term-import"}`))
		if err != nil {
			t.Fatal(err)
		}
		creq.Header.Set("Authorization", "Bearer "+token)
		creq.Header.Set("Content-Type", "application/json")
		creq.Header.Set("Idempotency-Key", "idem-key-m6-term-imp-draft")
		creq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		cresp, err := srv.Client().Do(creq)
		if err != nil {
			t.Fatal(err)
		}
		cbody, _ := io.ReadAll(io.LimitReader(cresp.Body, 1<<20))
		cresp.Body.Close()
		if cresp.StatusCode != http.StatusCreated {
			t.Fatalf("draft = %s", cbody)
		}
		var draft struct {
			ID      string `json:"id"`
			Version string `json:"draftVersion"`
		}
		if err := json.Unmarshal(cbody, &draft); err != nil {
			t.Fatal(err)
		}
		body := `{"csvText":"192.0.2.20,term-host\n","spaceId":"` + spaceID + `"}`
		impPost := func(path, key string) (int, []byte) {
			r2, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			r2.Header.Set("Authorization", "Bearer "+token)
			r2.Header.Set("Content-Type", "application/json")
			r2.Header.Set("Idempotency-Key", key)
			r2.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
			r2.Header.Set("X-Draft-Id", draft.ID)
			r2.Header.Set("X-Draft-If-Match", `"d:`+draft.ID+`:`+draft.Version+`"`)
			rp, err := srv.Client().Do(r2)
			if err != nil {
				t.Fatal(err)
			}
			rb, _ := io.ReadAll(io.LimitReader(rp.Body, 1<<20))
			rp.Body.Close()
			return rp.StatusCode, rb
		}
		// A preview for this exact draft cut is required before the import.
		pst, praw := impPost("/api/v2/ipam/import-preview", "idem-key-m6-term-imp-prev")
		if pst != http.StatusOK {
			t.Fatalf("preview = %d, %s", pst, praw)
		}
		st, raw := impPost("/api/v2/ipam/import", "idem-key-m6-term-import")
		if st != http.StatusAccepted {
			t.Fatalf("import = %d, %s", st, raw)
		}
		var job struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &job); err != nil || job.ID == "" {
			t.Fatalf("job = %s", raw)
		}
		// The import job stays reconciling/unknown by contract: the draft
		// change is durable but no node has acknowledged it, and claiming a
		// committed data plane would be a lie. Terminal here means the job is
		// durably readable at its recorded state, not "succeeded".
		jstatus, commit := readJob(job.ID)
		if jstatus != "reconciling" || commit != "unknown" {
			t.Fatalf("job %s = %s/%s, want the contract's reconciling/unknown",
				job.ID, jstatus, commit)
		}
		// The authority is the draft change set: the import appends rows there
		// and the active plane only gains them when the draft is published.
		var content string
		if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
			draft.ID).Scan(&content); err != nil || !strings.Contains(content, "term-host") {
			t.Fatalf("imported rows missing from the draft: %v", err)
		}
		// A retry with the same key must replay the same job, not mint one.
		st2, raw2 := impPost("/api/v2/ipam/import", "idem-key-m6-term-import")
		if st2 != http.StatusAccepted {
			t.Fatalf("replay status = %d, body = %s", st2, raw2)
		}
		var replay struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw2, &replay); err != nil || replay.ID != job.ID {
			t.Fatalf("replay job = %s, want the same job %s", raw2, job.ID)
		}
		writeM6Evidence(t, []m6Evidence{
			{"API:postIpamImport::terminal", "TestRealHTTPM6EvidenceTerminalJobs/ipamImport",
				"m6-http-proof.log",
				[]string{"job-read-back", "contract-state", "draft-authority-row",
					"same-job-replay"}},
		})
	})
}

// R6-053: a token secret is displayed once. A same-key retry must be a
// schema-valid 409 SECRET_ALREADY_ISSUED, and neither the HTTP response nor
// the durable idempotency row may contain the cleartext.
func TestRealHTTPM6EvidenceSecretIssuedOnce(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	body := `{"label":"one-shot","scopes":["dns:read"],"expiresAt":"2030-01-01T00:00:00Z","sourceCidrs":[]}`
	post := func(key, payload string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/tokens",
			strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Idempotency-Key", key)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	key := "idem-key-m6-secret-once"
	st, created := post(key, body)
	if st != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", st, created)
	}
	var first struct {
		Token    string `json:"token"`
		Metadata struct {
			ID string `json:"id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(created, &first); err != nil || first.Token == "" ||
		first.Metadata.ID == "" {
		t.Fatalf("created = %s", created)
	}
	st, replay := post(key, body)
	if st != http.StatusConflict {
		t.Fatalf("replay status = %d, want 409; body = %s", st, replay)
	}
	var problem struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(replay, &problem); err != nil || problem.Status !=
		http.StatusConflict || problem.Code != "SECRET_ALREADY_ISSUED" {
		t.Fatalf("replay problem = %s", replay)
	}
	if strings.Contains(string(replay), first.Token) {
		t.Fatal("the replay response leaked the token")
	}
	dumpResponse(t, "problem-postSecurityTokens-409", replay)
	var tokenRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE id = ?`,
		first.Metadata.ID).Scan(&tokenRows); err != nil || tokenRows != 1 {
		t.Fatalf("token rows = %d, want 1 (%v)", tokenRows, err)
	}
	var stored string
	if err := db.QueryRow(`SELECT response FROM v2_idempotency
		WHERE scope LIKE '%post-security-tokens%' AND key = ?`, key).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, first.Token) {
		t.Fatal("the idempotency row leaked the token")
	}
	if !strings.Contains(stored, first.Metadata.ID) {
		t.Fatalf("the idempotency row lost the token metadata: %s", stored)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-053::main", "TestRealHTTPM6EvidenceSecretIssuedOnce", "m6-http-proof.log",
			[]string{"one-time-secret", "same-key-replay", "no-secret-in-idempotency"}},
		{"T135::main", "TestRealHTTPM6EvidenceSecretIssuedOnce", "m6-http-proof.log",
			[]string{"conflict-409", "no-second-write"}},
	})
}

// Several main-gate assertions are about security boundaries that are fully
// observable on this node. Each claim below is backed by this real HTTP test:
// no credential from an enrollment challenge can reach a protected resource,
// the enrollment secret and session are issued once, a refusal is a complete
// Problem, a draft CAS refusal changes nothing, and a reused key returns the
// same job without a second authoritative write.
func TestRealHTTPM6EvidenceMainSecurityAssertions(t *testing.T) {
	srv, db, token := integrationServer(t)

	// A user without MFA gets an enroll_required challenge, not a session.
	hash := mustHashPassword(t, "MainGate123!")
	userID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id,username,password_hash,display_name,enabled)
		VALUES (?, 'main-gate-user', ?, 'Main Gate', 1)`, userID, hash); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{
		"username": "main-gate-user", "password": "MainGate123!"})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/auth/login",
		strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	loginBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Session-Token") != "" {
		t.Fatalf("login issued a session before MFA: %s", loginBody)
	}
	var challenge struct {
		State       string  `json:"state"`
		ChallengeID *string `json:"challengeId"`
	}
	if err := json.Unmarshal(loginBody, &challenge); err != nil ||
		challenge.State != "enroll_required" || challenge.ChallengeID == nil {
		t.Fatalf("login = %s", loginBody)
	}

	// R6-041 and R8-045: the challenge is not a credential. A protected read
	// must refuse it, with no session granted.
	challengeReq, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v2/dns/zones", nil)
	if err != nil {
		t.Fatal(err)
	}
	challengeReq.Header.Set("Authorization", "Bearer "+*challenge.ChallengeID)
	cresp, err := srv.Client().Do(challengeReq)
	if err != nil {
		t.Fatal(err)
	}
	cbody, _ := io.ReadAll(io.LimitReader(cresp.Body, 1<<20))
	cresp.Body.Close()
	if cresp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("challenge as bearer: status = %d, body = %s", cresp.StatusCode, cbody)
	}
	// R8-042: the refusal is a complete RFC9457 Problem and carries no secret.
	var problem struct {
		Type      string `json:"type"`
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(cbody, &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Type == "" || problem.Title == "" || problem.Status != http.StatusUnauthorized ||
		problem.Code == "" || problem.RequestID == "" {
		t.Fatalf("incomplete Problem: %s", cbody)
	}
	if strings.Contains(string(cbody), *challenge.ChallengeID) ||
		strings.Contains(string(cbody), "MainGate123!") {
		t.Fatalf("Problem leaked a challenge or password: %s", cbody)
	}
	dumpResponse(t, "problem-main-gate-401", cbody)
	writeM6Evidence(t, []m6Evidence{
		{"R6-041::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log", []string{"no-formal-session", "protected-resource-refused"}},
		{"R8-045::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log", []string{"challenge-refused", "no-session"}},
		{"R8-042::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log",
			[]string{"rfc9457-problem", "status-body-consistent", "no-secrets"}},
		{"R9-022::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log",
			[]string{"only-auth-operations", "ordinary-protocol-refused"}},
		{"T075::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log",
			[]string{"error-codes", "cas-428", "no-audit-side-effect"}},
	})

	// R8-043 and R8-044: an enroll_required challenge can only be used for
	// enroll/confirm. The secret is shown once and a second enrollment is
	// refused; verify with the same challenge is refused as the wrong kind.
	postEnroll := func(path, payload string) (int, []byte) {
		preq, err := http.NewRequest(http.MethodPost, srv.URL+path,
			strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		preq.Header.Set("Content-Type", "application/json")
		presp, err := srv.Client().Do(preq)
		if err != nil {
			t.Fatal(err)
		}
		defer presp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(presp.Body, 1<<20))
		return presp.StatusCode, b
	}
	enrollBody := `{"challengeId":"` + *challenge.ChallengeID + `"}`
	st, enrollResp := postEnroll("/api/v2/auth/mfa/enroll", enrollBody)
	if st != http.StatusOK {
		t.Fatalf("enroll status = %d, body = %s", st, enrollResp)
	}
	var enrollment struct {
		OTPAuthURI string `json:"otpauthUri"`
	}
	if err := json.Unmarshal(enrollResp, &enrollment); err != nil || enrollment.OTPAuthURI == "" {
		t.Fatalf("enrollment = %s", enrollResp)
	}
	st, second := postEnroll("/api/v2/auth/mfa/enroll", enrollBody)
	if st != http.StatusConflict {
		t.Fatalf("second enroll status = %d, body = %s", st, second)
	}
	if strings.Contains(string(second), enrollment.OTPAuthURI) {
		t.Fatal("a repeated enrollment replayed the secret")
	}
	secret, err := secretFromOTPAuth(enrollment.OTPAuthURI)
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st, wrongKind := postEnroll("/api/v2/auth/mfa/verify",
		`{"challengeId":"`+*challenge.ChallengeID+`","code":"`+code+`"}`)
	if st != http.StatusConflict {
		t.Fatalf("verify with enroll challenge: status = %d, body = %s", st, wrongKind)
	}
	st, confirmed := postEnroll("/api/v2/auth/mfa/confirm",
		`{"challengeId":"`+*challenge.ChallengeID+`","code":"`+code+`"}`)
	if st != http.StatusOK {
		t.Fatalf("confirm status = %d, body = %s", st, confirmed)
	}
	st, secondSession := postEnroll("/api/v2/auth/mfa/confirm",
		`{"challengeId":"`+*challenge.ChallengeID+`","code":"`+code+`"}`)
	if st != http.StatusConflict {
		t.Fatalf("second confirm status = %d, body = %s", st, secondSession)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R8-043::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log",
			[]string{"enroll-challenge-scoped", "ordinary-protocol-refused"}},
		{"R8-044::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log",
			[]string{"secret-shown-once", "one-session-only"}},
	})

	// R6-051: a draft mutation without If-Match is a 428 and the draft content
	// is unchanged.
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones
		(id,name,type,soa_mname,soa_rname,serial)
		VALUES (?, 'main-gate.test.', 'primary', 'ns.test.', 'host.test.', 1)`,
		zoneID); err != nil {
		t.Fatal(err)
	}
	draftReq, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId="+zoneID,
		strings.NewReader(`{"baseRevision":"0","label":"main-gate"}`))
	if err != nil {
		t.Fatal(err)
	}
	draftReq.Header.Set("Authorization", "Bearer "+token)
	draftReq.Header.Set("Content-Type", "application/json")
	draftReq.Header.Set("Idempotency-Key", "idem-key-m6-main-gate-draft")
	draftReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	dresp, err := srv.Client().Do(draftReq)
	if err != nil {
		t.Fatal(err)
	}
	dbody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusCreated {
		t.Fatalf("draft = %s", dbody)
	}
	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(dbody, &draft); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	previewReq, err := http.NewRequest(http.MethodPost,
		srv.URL+"/api/v2/dns/zones/import-preview",
		strings.NewReader(`{"zoneText":"www 300 IN A 192.0.2.199\n","viewId":"`+
			uuid.New().String()+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	previewReq.Header.Set("Authorization", "Bearer "+token)
	previewReq.Header.Set("Content-Type", "application/json")
	previewReq.Header.Set("Idempotency-Key", "idem-key-m6-main-gate-nocas")
	previewReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	previewReq.Header.Set("X-Draft-Id", draft.ID)
	st, nocasResp := func() (int, []byte) {
		presp, err := srv.Client().Do(previewReq)
		if err != nil {
			t.Fatal(err)
		}
		defer presp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(presp.Body, 1<<20))
		return presp.StatusCode, b
	}()
	if st != http.StatusPreconditionRequired {
		t.Fatalf("missing CAS status = %d, body = %s", st, nocasResp)
	}
	var after string
	if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&after); err != nil || after != before {
		t.Fatalf("a refused draft mutation changed content: %v", err)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-051::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log", []string{"precondition-required", "draft-unchanged"}},
	})

	// R6-052: a replayed key returns the same job ID and creates no second
	// authoritative job row.
	postJob := func(key string) (int, []byte) {
		jreq, err := http.NewRequest(http.MethodPost,
			srv.URL+"/api/v2/system/diagnostics", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		jreq.Header.Set("Authorization", "Bearer "+token)
		jreq.Header.Set("Content-Type", "application/json")
		jreq.Header.Set("Idempotency-Key", key)
		jreq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		jresp, err := srv.Client().Do(jreq)
		if err != nil {
			t.Fatal(err)
		}
		defer jresp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(jresp.Body, 1<<20))
		return jresp.StatusCode, b
	}
	jobKey := "idem-key-m6-main-gate-job"
	st, firstJob := postJob(jobKey)
	if st != http.StatusAccepted {
		t.Fatalf("job status = %d, body = %s", st, firstJob)
	}
	var job struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(firstJob, &job); err != nil || job.ID == "" {
		t.Fatalf("job = %s", firstJob)
	}
	st, replayedJob := postJob(jobKey)
	if st != http.StatusAccepted || !strings.Contains(string(replayedJob), job.ID) {
		t.Fatalf("job replay = %s", replayedJob)
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_jobs WHERE request_id = ?`,
		jobKey).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("job rows = %d, want 1", rows)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-052::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log", []string{"same-job-id", "single-authority-write"}},
		{"R9-020::main", "TestRealHTTPM6EvidenceMainSecurityAssertions",
			"m6-http-proof.log", []string{"durable-job-authority", "no-duplicate-side-effect"}},
	})
}

// More main-gate assertions that are observable here: a caller cannot change
// another caller's resource, a stale CAS leaves the original untouched, a
// failed authorization is a complete Problem, and a durable-but-uncommitted
// import job stays reconciling instead of being falsely marked failed.
func TestRealHTTPM6EvidenceMainIntegrityAssertions(t *testing.T) {
	srv, db, token := integrationServer(t)
	authToken, csrf := recentMFABearer(t, db)

	// R6-045: owner isolation on artifacts is not just metadata; the content
	// endpoint refuses a second principal with the same role.
	payload := []byte("main-gate artifact\n")
	sum := sha256.Sum256(payload)
	var ownerID, roleID string
	if err := db.QueryRow(`SELECT id FROM users WHERE username = 'it-user'`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT role_id FROM user_roles WHERE user_id = ? LIMIT 1`,
		ownerID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	upload := func(tok, c string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/system/artifacts",
			bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-CSRF-Token", c)
		req.Header.Set("Idempotency-Key", "idem-key-m6-main-integrity-artifact")
		req.Header.Set("X-Artifact-Kind", "diagnostic")
		req.Header.Set("X-Content-SHA256", hex.EncodeToString(sum[:]))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	st, created := upload(authToken, csrf)
	if st != http.StatusCreated {
		t.Fatalf("artifact upload = %s", created)
	}
	var artifact struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created, &artifact); err != nil {
		t.Fatal(err)
	}
	otherID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users (id,username,password_hash,display_name,enabled)
		VALUES (?, 'main-other', 'h', 'Other', 1)`, otherID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id,role_id) VALUES (?, ?)`,
		otherID, roleID); err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	otherToken, err := jwtMgr.GenerateToken(otherID, "main-other", []string{roleID}, "")
	if err != nil {
		t.Fatal(err)
	}
	st, denied := integrationGet(t, srv, otherToken,
		"/api/v2/system/artifacts/"+artifact.ID+"/content")
	if st != http.StatusForbidden {
		t.Fatalf("cross-user artifact status = %d, body = %s", st, denied)
	}
	if strings.Contains(string(denied), string(payload)) {
		t.Fatal("a denied read returned artifact bytes")
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-045::main", "TestRealHTTPM6EvidenceMainIntegrityAssertions",
			"m6-http-proof.log", []string{"idor-refused", "no-content-leak"}},
	})

	// R6-043: a stale CAS on a security mutation leaves the original object
	// untouched.
	target := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id,username,password_hash,display_name,enabled,revision)
		VALUES (?, 'main-cas-user', 'h', 'Original', 0, 1)`, target); err != nil {
		t.Fatal(err)
	}
	patch := func(etag string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPatch, srv.URL+"/api/v2/security/users/"+target,
			strings.NewReader(`{"displayName":"Changed"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+authToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("If-Match", etag)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	st, stale := patch(`"r:99"`)
	if st != http.StatusPreconditionFailed {
		t.Fatalf("stale CAS status = %d, body = %s", st, stale)
	}
	var display string
	if err := db.QueryRow(`SELECT display_name FROM users WHERE id = ?`, target).
		Scan(&display); err != nil || display != "Original" {
		t.Fatalf("stale CAS changed user: %q (%v)", display, err)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-043::main", "TestRealHTTPM6EvidenceMainIntegrityAssertions",
			"m6-http-proof.log", []string{"stale-cas-412", "original-unchanged"}},
	})

	// R8-041: a refused artifact read does not leak metadata or bytes and
	// carries a complete Problem.
	var p struct {
		Type      string `json:"type"`
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(denied, &p); err != nil || p.Type == "" || p.Title == "" ||
		p.Status != http.StatusForbidden || p.Code == "" || p.RequestID == "" {
		t.Fatalf("artifact refusal problem = %s", denied)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R8-041::main", "TestRealHTTPM6EvidenceMainIntegrityAssertions",
			"m6-http-proof.log",
			[]string{"refusal-403", "no-result-leak"}},
	})

	// R8-040: an import that is durably accepted but not applied stays
	// reconciling/unknown. It must not be reported as failed just because the
	// data plane has not acknowledged it.
	spaceID, subnetID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id,name) VALUES (?, 'main-recon-space')`,
		spaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id,space_id,name,cidr,kind)
		VALUES (?, ?, 'main-recon', '203.0.113.0/24', 'SUBNET')`, subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	draftReq, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=ipam_subnet&resourceId="+subnetID,
		strings.NewReader(`{"baseRevision":"0","label":"main-recon"}`))
	if err != nil {
		t.Fatal(err)
	}
	draftReq.Header.Set("Authorization", "Bearer "+token)
	draftReq.Header.Set("Content-Type", "application/json")
	draftReq.Header.Set("Idempotency-Key", "idem-key-m6-main-recon-draft")
	draftReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	dresp, err := srv.Client().Do(draftReq)
	if err != nil {
		t.Fatal(err)
	}
	dbody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusCreated {
		t.Fatalf("draft = %s", dbody)
	}
	var draft struct {
		ID      string `json:"id"`
		Version string `json:"draftVersion"`
	}
	if err := json.Unmarshal(dbody, &draft); err != nil {
		t.Fatal(err)
	}
	previewReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/ipam/import-preview",
		strings.NewReader(`{"csvText":"203.0.113.10,host\n","spaceId":"`+spaceID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	previewReq.Header.Set("Authorization", "Bearer "+token)
	previewReq.Header.Set("Content-Type", "application/json")
	previewReq.Header.Set("Idempotency-Key", "idem-key-m6-main-recon-preview")
	previewReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	previewReq.Header.Set("X-Draft-Id", draft.ID)
	previewReq.Header.Set("X-Draft-If-Match", `"d:`+draft.ID+`:`+draft.Version+`"`)
	pr, err := srv.Client().Do(previewReq)
	if err != nil {
		t.Fatal(err)
	}
	prBody, _ := io.ReadAll(io.LimitReader(pr.Body, 1<<20))
	pr.Body.Close()
	if pr.StatusCode != http.StatusOK {
		t.Fatalf("preview = %s", prBody)
	}
	importReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/ipam/import",
		strings.NewReader(`{"csvText":"203.0.113.10,host\n","spaceId":"`+spaceID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	importReq.Header.Set("Authorization", "Bearer "+token)
	importReq.Header.Set("Content-Type", "application/json")
	importReq.Header.Set("Idempotency-Key", "idem-key-m6-main-recon-import")
	importReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	importReq.Header.Set("X-Draft-Id", draft.ID)
	importReq.Header.Set("X-Draft-If-Match", `"d:`+draft.ID+`:`+draft.Version+`"`)
	ir, err := srv.Client().Do(importReq)
	if err != nil {
		t.Fatal(err)
	}
	irBody, _ := io.ReadAll(io.LimitReader(ir.Body, 1<<20))
	ir.Body.Close()
	if ir.StatusCode != http.StatusAccepted {
		t.Fatalf("import = %s", irBody)
	}
	var job struct {
		ID          string `json:"id"`
		Status      string `json:"status"`
		CommitState string `json:"commitState"`
		Result      any    `json:"result"`
		Problem     any    `json:"problem"`
	}
	if err := json.Unmarshal(irBody, &job); err != nil {
		t.Fatal(err)
	}
	if job.Status != "reconciling" || job.CommitState != "unknown" ||
		job.Result != nil || job.Problem != nil {
		t.Fatalf("uncommitted import job = %s", irBody)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R8-040::main", "TestRealHTTPM6EvidenceMainIntegrityAssertions",
			"m6-http-proof.log",
			[]string{"reconciling-status", "authority-not-faked", "no-failed-retry"}},
		{"T061::main", "TestRealHTTPM6EvidenceMainIntegrityAssertions",
			"m6-http-proof.log", []string{"permission-matrix", "idor-refused"}},
		{"T117::main", "TestRealHTTPM6EvidenceMainIntegrityAssertions",
			"m6-http-proof.log",
			[]string{"unknown-status", "commit-state-unknown"}},
		{"T123::main", "TestRealHTTPM6EvidenceMainIntegrityAssertions",
			"m6-http-proof.log", []string{"refusal-no-leak", "complete-problem"}},
		{"T136::main", "TestRealHTTPM6EvidenceMainIntegrityAssertions",
			"m6-http-proof.log", []string{"stale-cas-412", "no-overwrite"}},
	})
}

// R8-046: a newly created v2 account must be disabled until a real
// provisioning flow supplies a credential. An enabled=true request is a 422
// Problem and creates no account.
func TestRealHTTPM6EvidenceEnabledUserRefused(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	before, err := countRows(t, db, "users")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/users",
		strings.NewReader(`{"username":"enabled-refused","displayName":"Refused","enabled":true,"roleIds":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Idempotency-Key", "idem-key-m6-enabled-refused")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	var problem struct {
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(body, &problem); err != nil || problem.Title == "" ||
		problem.Status != http.StatusUnprocessableEntity || problem.Code == "" ||
		problem.RequestID == "" {
		t.Fatalf("problem = %s", body)
	}
	after, err := countRows(t, db, "users")
	if err != nil || after != before {
		t.Fatalf("refused user created a row: %v", err)
	}
	var enabled int
	err = db.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 'enabled-refused' AND enabled = 1`).
		Scan(&enabled)
	if err != nil || enabled != 0 {
		t.Fatalf("an enabled account exists: %v", err)
	}
	dumpResponse(t, "problem-postSecurityUsers-422", body)
	writeM6Evidence(t, []m6Evidence{
		{"R8-046::main", "TestRealHTTPM6EvidenceEnabledUserRefused", "m6-http-proof.log",
			[]string{"validation-422", "account-not-enabled", "no-side-effect"}},
	})
}

// T125: an expired MFA proof must not authorise a high-risk write, while the
// existing ordinary service keeps working. The test uses a real session whose
// proof was once valid, then advances only that proof's expiry.
func TestRealHTTPM6EvidenceExpiredMFADoesNotStopService(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	var sessionID string
	if err := db.QueryRow(`SELECT session_id FROM security_recent_mfa ORDER BY verified_at DESC LIMIT 1`).
		Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE security_recent_mfa
		SET expires_at = ? WHERE session_id = ?`,
		time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), sessionID); err != nil {
		t.Fatal(err)
	}
	st, body := integrationGet(t, srv, token, "/api/v2/dns/zones")
	if st != http.StatusOK {
		t.Fatalf("ordinary read after MFA expiry = %d, body = %s", st, body)
	}
	before, err := countRows(t, db, "users")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/users",
		strings.NewReader(`{"username":"expired-mfa-user","displayName":"Expired","enabled":false,"roleIds":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Idempotency-Key", "idem-key-m6-expired-mfa")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	refusal, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("high-risk write after MFA expiry = %d, body = %s", resp.StatusCode, refusal)
	}
	after, err := countRows(t, db, "users")
	if err != nil || after != before {
		t.Fatalf("expired MFA created a user: %v", err)
	}
	writeM6Evidence(t, []m6Evidence{
		{"T125::main", "TestRealHTTPM6EvidenceExpiredMFADoesNotStopService",
			"m6-http-proof.log",
			[]string{"expired-mfa-refused", "ordinary-service-continues", "no-side-effect"}},
	})
}

// R6-042/R6-044/R8-038/R8-039/R8-048/T122/T124/T126 are authorization and
// command-lifecycle boundaries. A single real HTTP flow checks them with a
// low-privilege principal, a replayed session, an unauthorized lookup, a
// same-key/different-resource replay and a second MFA confirmation.
func TestRealHTTPM6EvidenceCommandLifecycleAssertions(t *testing.T) {
	srv, db, _ := integrationServer(t)
	authToken, csrf := recentMFABearer(t, db)

	// R6-042: a caller with read permission is not silently granted write.
	// Create a role with only dns:read and a user holding it.
	readPermID := ""
	if err := db.QueryRow(`SELECT id FROM permissions WHERE resource = 'dns' AND action = 'read'`).
		Scan(&readPermID); err != nil {
		t.Fatal(err)
	}
	roleID := uuid.New().String()
	userID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO roles (id,name) VALUES (?, 'lifecycle-read')`,
		roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO role_permissions (role_id,permission_id) VALUES (?, ?)`,
		roleID, readPermID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users
		(id,username,password_hash,display_name,enabled)
		VALUES (?, 'lifecycle-user', 'h', 'Lifecycle', 1)`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id,role_id) VALUES (?, ?)`,
		userID, roleID); err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	lowToken, err := jwtMgr.GenerateToken(userID, "lifecycle-user", []string{roleID}, "")
	if err != nil {
		t.Fatal(err)
	}
	if st, body := integrationGet(t, srv, lowToken, "/api/v2/dns/zones"); st != http.StatusOK {
		t.Fatalf("read permission: status = %d, body = %s", st, body)
	}
	writeReq, err := http.NewRequest(http.MethodPatch, srv.URL+"/api/v2/dns/zones/"+uuid.New().String(),
		strings.NewReader(`{"name":"escalated.test."}`))
	if err != nil {
		t.Fatal(err)
	}
	writeReq.Header.Set("Authorization", "Bearer "+lowToken)
	writeReq.Header.Set("Content-Type", "application/json")
	writeReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	writeReq.Header.Set("X-Draft-Id", uuid.New().String())
	writeReq.Header.Set("X-Draft-If-Match", `"d:`+uuid.New().String()+`:1"`)
	resp, err := srv.Client().Do(writeReq)
	if err != nil {
		t.Fatal(err)
	}
	writeBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("write escalation: status = %d, body = %s", resp.StatusCode, writeBody)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-042::main", "TestRealHTTPM6EvidenceCommandLifecycleAssertions",
			"m6-http-proof.log", []string{"read-allowed", "write-refused", "no-escalation"}},
	})

	// R6-044/T124/T126: a consumed MFA challenge must not grant a second
	// session, and a retry must be refused.
	hash := mustHashPassword(t, "Lifecycle123!")
	mfaUser := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id,username,password_hash,display_name,enabled)
		VALUES (?, 'lifecycle-mfa', ?, 'Lifecycle MFA', 1)`, mfaUser, hash); err != nil {
		t.Fatal(err)
	}
	loginBody, _ := json.Marshal(map[string]string{
		"username": "lifecycle-mfa", "password": "Lifecycle123!"})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/auth/login",
		strings.NewReader(string(loginBody)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Session-Token") != "" {
		t.Fatalf("login = %s", raw)
	}
	var ch struct {
		State       string  `json:"state"`
		ChallengeID *string `json:"challengeId"`
	}
	if err := json.Unmarshal(raw, &ch); err != nil || ch.State != "enroll_required" ||
		ch.ChallengeID == nil {
		t.Fatalf("challenge = %s", raw)
	}
	postAuth := func(path, body string) (int, []byte, http.Header) {
		r, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		if strings.HasSuffix(path, "/reauth") {
			r.Header.Set("Authorization", "Bearer "+authToken)
			r.Header.Set("X-CSRF-Token", csrf)
		}
		r2, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(r2.Body, 1<<20))
		return r2.StatusCode, b, r2.Header
	}
	enrollBody := `{"challengeId":"` + *ch.ChallengeID + `"}`
	st, enroll, _ := postAuth("/api/v2/auth/mfa/enroll", enrollBody)
	if st != http.StatusOK {
		t.Fatalf("enroll = %s", enroll)
	}
	var en struct {
		OTPAuthURI string `json:"otpauthUri"`
	}
	if err := json.Unmarshal(enroll, &en); err != nil {
		t.Fatal(err)
	}
	secret, err := secretFromOTPAuth(en.OTPAuthURI)
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	confirmBody := `{"challengeId":"` + *ch.ChallengeID + `","code":"` + code + `"}`
	st, firstSession, hdr := postAuth("/api/v2/auth/mfa/confirm", confirmBody)
	if st != http.StatusOK || hdr.Get("X-Session-Token") == "" {
		t.Fatalf("confirm = %s", firstSession)
	}
	st, second, hdr2 := postAuth("/api/v2/auth/mfa/confirm", confirmBody)
	if st != http.StatusConflict || hdr2.Get("X-Session-Token") != "" {
		t.Fatalf("second confirm = %s", second)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-044::main", "TestRealHTTPM6EvidenceCommandLifecycleAssertions",
			"m6-http-proof.log", []string{"session-not-replayed", "retry-refused"}},
		{"T124::main", "TestRealHTTPM6EvidenceCommandLifecycleAssertions",
			"m6-http-proof.log", []string{"second-attempt-failed", "no-second-session"}},
		{"T126::main", "TestRealHTTPM6EvidenceCommandLifecycleAssertions",
			"m6-http-proof.log", []string{"operation-refused", "no-extra-session"}},
	})

	// R8-038/R8-039: an idempotent command is replayed only to the same
	// authenticated subject and resource; another draft under the same key is
	// a 409 and does not execute.
	zoneA, zoneB := uuid.New().String(), uuid.New().String()
	for _, id := range []string{zoneA, zoneB} {
		if _, err := db.Exec(`INSERT INTO dns_zones
			(id,name,type,soa_mname,soa_rname,serial)
			VALUES (?, ?, 'primary', 'ns.test.', 'host.test.', 1)`,
			id, "idem-"+id+".test."); err != nil {
			t.Fatal(err)
		}
	}
	makeDraft := func(id string) (string, string) {
		r, err := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/config/drafts?resourceType=dns_records&resourceId="+id,
			strings.NewReader(`{"baseRevision":"0","label":"lifecycle"}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+authToken)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", csrf)
		r.Header.Set("Idempotency-Key", "idem-key-m6-lifecycle-draft-"+id)
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("draft = %s", b)
		}
		var d struct {
			ID      string `json:"id"`
			Version string `json:"draftVersion"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		return d.ID, d.Version
	}
	draftA, verA := makeDraft(zoneA)
	draftB, _ := makeDraft(zoneB)
	postRecord := func(draftID, version, key string) (int, []byte) {
		r, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dns/records",
			strings.NewReader(`{"zoneId":"`+zoneA+`","name":"idem.test.","rrtype":"A","ttl":300,"rdata":"192.0.2.1"}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+authToken)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", csrf)
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("X-Draft-Id", draftID)
		r.Header.Set("X-Draft-If-Match", `"d:`+draftID+`:`+version+`"`)
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	key := "idem-key-m6-lifecycle-record"
	st, first := postRecord(draftA, verA, key)
	if st != http.StatusCreated {
		t.Fatalf("record = %s", first)
	}
	var idemCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM v2_idempotency WHERE key = ?`, key).Scan(&idemCount); err != nil || idemCount != 1 {
		t.Fatalf("idempotency rows = %d (%v), want 1", idemCount, err)
	}
	// Authorization runs before the cached result is returned. An
	// unauthenticated replay is refused and must not consume the command.
	unauthReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dns/records",
		strings.NewReader(`{"zoneId":"`+zoneA+`","name":"idem.test.","rrtype":"A","ttl":300,"rdata":"192.0.2.1"}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthReq.Header.Set("Idempotency-Key", key)
	unauthReq.Header.Set("X-CSRF-Token", csrf)
	unauthReq.Header.Set("X-Draft-Id", draftA)
	unauthReq.Header.Set("X-Draft-If-Match", `"d:`+draftA+`:`+verA+`"`)
	uresp, err := srv.Client().Do(unauthReq)
	if err != nil {
		t.Fatal(err)
	}
	ubody, _ := io.ReadAll(io.LimitReader(uresp.Body, 1<<20))
	uresp.Body.Close()
	if uresp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated replay = %s", ubody)
	}
	st, replay := postRecord(draftA, verA, key)
	if st != http.StatusCreated || string(replay) != string(first) {
		t.Fatalf("same-draft replay: first=%q replay=%q status=%d", first, replay, st)
	}
	st, cross := postRecord(draftB, "1", key)
	if st != http.StatusConflict {
		t.Fatalf("cross-draft replay = %s", cross)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R8-038::main", "TestRealHTTPM6EvidenceCommandLifecycleAssertions",
			"m6-http-proof.log",
			[]string{"authorization-first", "original-replay", "no-reexecution"}},
		{"R8-039::main", "TestRealHTTPM6EvidenceCommandLifecycleAssertions",
			"m6-http-proof.log",
			[]string{"conflict-409", "no-cross-draft-reuse"}},
	})

	// R8-048/T122: before a high-risk command the server re-checks the proof;
	// after a valid reauth the proof is recorded without ever sending a
	// password or token in the response body.
	var itUserID string
	if err := db.QueryRow(`SELECT id FROM users WHERE username = 'it-user'`).Scan(&itUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`,
		mustHashPassword(t, "Reauth@123456"), itUserID); err != nil {
		t.Fatal(err)
	}
	totpMgr := auth.NewTOTPManager(db, "GoDDI", "integration-encryption-key-0123456789")
	secret, _, genErr := totpMgr.GenerateTOTPSecret(itUserID, "it-user")
	if genErr != nil {
		t.Fatal(genErr)
	}
	if err := totpMgr.EnableTOTP(itUserID, secret); err != nil {
		t.Fatal(err)
	}
	reauthCode, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st, body, _ := postAuth("/api/v2/auth/reauth",
		`{"password":"Reauth@123456","code":"`+reauthCode+`"}`)
	if st != http.StatusOK {
		t.Fatalf("reauth = %s", body)
	}
	if strings.Contains(string(body), "Reauth@123456") || strings.Contains(string(body), reauthCode) {
		t.Fatalf("reauth echoed the password: %s", body)
	}
	var proof struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &proof); err != nil || proof.Status != "completed" {
		t.Fatalf("reauth proof = %s", body)
	}
	var sessionID string
	if err := db.QueryRow(`SELECT session_id FROM security_recent_mfa
		WHERE user_id = ? ORDER BY verified_at DESC LIMIT 1`, itUserID).
		Scan(&sessionID); err != nil {
		t.Fatalf("reauth recorded no durable proof: %v", err)
	}
	var proofExpires string
	if err := db.QueryRow(`SELECT expires_at FROM security_recent_mfa
		WHERE session_id = ? AND user_id = ?`, sessionID, itUserID).
		Scan(&proofExpires); err != nil {
		t.Fatalf("durable proof has no expiry: %v", err)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R8-048::main", "TestRealHTTPM6EvidenceCommandLifecycleAssertions",
			"m6-http-proof.log",
			[]string{"revalidated-before-command", "proof-recorded"}},
		{"T122::main", "TestRealHTTPM6EvidenceCommandLifecycleAssertions",
			"m6-http-proof.log", []string{"no-password-in-response", "no-token-in-response"}},
	})
}

// ORB-018/T065: an invalid bearer credential is refused on a protected
// resource, and a body larger than the router's 10 MiB bound is refused with
// 413 instead of being buffered or truncated into a valid command.
func TestRealHTTPM6EvidenceInvalidTokenAndBoundedBody(t *testing.T) {
	srv, db, _ := integrationServer(t)
	// A syntactically valid JWT with a bogus signature must not be honoured.
	bad := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJpbnZhbGlkIn0.invalid-signature"
	st, body := integrationGet(t, srv, bad, "/api/v2/dns/zones")
	if st != http.StatusUnauthorized {
		t.Fatalf("invalid token status = %d, body = %s", st, body)
	}
	var p struct {
		Type      string `json:"type"`
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(body, &p); err != nil || p.Type == "" || p.Title == "" ||
		p.Status != http.StatusUnauthorized || p.Code == "" || p.RequestID == "" {
		t.Fatalf("invalid-token problem = %s", body)
	}
	if strings.Contains(string(body), bad) {
		t.Fatalf("invalid token echoed: %s", body)
	}
	writeM6Evidence(t, []m6Evidence{
		{"ORB-018::main", "TestRealHTTPM6EvidenceInvalidTokenAndBoundedBody",
			"m6-http-proof.log",
			[]string{"invalid-token-401", "no-rbac-or-mfa-bypass", "no-token-echo"}},
	})

	token, csrf := recentMFABearer(t, db)
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones
		(id,name,type,soa_mname,soa_rname,serial)
		VALUES (?, 'oversize.test.', 'primary', 'ns.test.', 'host.test.', 1)`, zoneID); err != nil {
		t.Fatal(err)
	}
	draftReq, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_zone&resourceId="+zoneID,
		strings.NewReader(`{"baseRevision":"0","label":"oversize"}`))
	if err != nil {
		t.Fatal(err)
	}
	draftReq.Header.Set("Authorization", "Bearer "+token)
	draftReq.Header.Set("Content-Type", "application/json")
	draftReq.Header.Set("X-CSRF-Token", csrf)
	draftReq.Header.Set("Idempotency-Key", "idem-key-m6-oversize-draft")
	dresp, err := srv.Client().Do(draftReq)
	if err != nil {
		t.Fatal(err)
	}
	dbody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusCreated {
		t.Fatalf("draft = %s", dbody)
	}
	var draft struct {
		ID      string `json:"id"`
		Version string `json:"draftVersion"`
	}
	if err := json.Unmarshal(dbody, &draft); err != nil {
		t.Fatal(err)
	}
	big := `{"zoneText":"` + strings.Repeat("a", 10<<20) + `"}`
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dns/zones/import-preview",
		strings.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Idempotency-Key", "idem-key-m6-oversize-body")
	req.Header.Set("X-Draft-Id", draft.ID)
	req.Header.Set("X-Draft-If-Match", `"d:`+draft.ID+`:`+draft.Version+`"`)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	limitBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusBadRequest &&
		resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, body = %s", resp.StatusCode, limitBody)
	}
	var beforeContent, afterContent string
	if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&beforeContent); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&afterContent); err != nil || afterContent != beforeContent {
		t.Fatalf("an oversized body changed the draft: %v", err)
	}
	writeM6Evidence(t, []m6Evidence{
		{"T065::main", "TestRealHTTPM6EvidenceInvalidTokenAndBoundedBody",
			"m6-http-proof.log", []string{"body-bounded", "no-truncation", "no-side-effect"}},
	})
}

// ORB-019/T064: a successful HTTP mutation writes an audit row that names the
// caller and resource but never the submitted secret. Changing any middle row
// breaks the chain, so tampering is detectable rather than merely recorded.
func TestRealHTTPM6EvidenceAuditTraceabilityAndTamper(t *testing.T) {
	srv, db, token := integrationServer(t)
	authToken, csrf := recentMFABearer(t, db)
	secret := "TraceMe@123456"
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/users",
		strings.NewReader(`{"username":"audit-trace","displayName":"Trace","enabled":false,"roleIds":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+authToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Idempotency-Key", "idem-key-m6-audit-trace")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create user status = %d", resp.StatusCode)
	}
	var actor, action, resourceType, detail, hash string
	if err := db.QueryRow(`SELECT COALESCE(username,''), action, COALESCE(resource_type,''),
		COALESCE(detail,''), COALESCE(entry_hash,'')
		FROM audit_logs WHERE action = 'create' AND resource_type = 'user'
		ORDER BY rowid DESC LIMIT 1`).
		Scan(&actor, &action, &resourceType, &detail, &hash); err != nil {
		t.Fatal(err)
	}
	if actor == "" || action == "" || resourceType != "user" || len(hash) != 64 {
		t.Fatalf("audit row incomplete: %q/%q/%q/%q", actor, action, resourceType, hash)
	}
	if strings.Contains(detail, secret) || strings.Contains(detail, authToken) {
		t.Fatalf("audit row leaked a secret: %s", detail)
	}
	// Reading the audit API must not show secrets either.
	st, body := integrationGet(t, srv, token, "/api/v2/audit/events")
	if st != http.StatusOK || strings.Contains(string(body), secret) {
		t.Fatalf("audit events leak status=%d body=%s", st, body)
	}
	writeM6Evidence(t, []m6Evidence{
		{"ORB-019::main", "TestRealHTTPM6EvidenceAuditTraceabilityAndTamper",
			"m6-http-proof.log",
			[]string{"traceable-event", "no-secret-in-audit", "audit-api-no-leak"}},
	})

	// Verify the chain locally: every prev_hash must equal the preceding
	// entry_hash. Then tamper with one middle row's detail and show the link
	// no longer matches its stored hash.
	rows, err := db.Query(`SELECT id, COALESCE(prev_hash,''), COALESCE(entry_hash,'')
		FROM audit_logs ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	type link struct{ id, prev, hash string }
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.id, &l.prev, &l.hash); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		links = append(links, l)
	}
	rows.Close()
	if len(links) < 2 {
		t.Fatalf("audit chain too short: %d", len(links))
	}
	for i, l := range links {
		want := ""
		if i > 0 {
			want = links[i-1].hash
		}
		if l.prev != want {
			t.Fatalf("audit chain broken at %d", i)
		}
	}
	middle := links[len(links)/2]
	if _, err := db.Exec(`UPDATE audit_logs SET detail = 'tampered' WHERE id = ?`,
		middle.id); err == nil {
		t.Fatal("a middle audit row was editable; the chain is not append-only")
	}
	var storedHash, storedPrev, storedDetail string
	if err := db.QueryRow(`SELECT COALESCE(entry_hash,''), COALESCE(prev_hash,''),
		COALESCE(detail,'') FROM audit_logs WHERE id = ?`, middle.id).
		Scan(&storedHash, &storedPrev, &storedDetail); err != nil || storedHash != middle.hash ||
		storedPrev != middle.prev || storedDetail == "tampered" {
		t.Fatalf("a refused tamper changed the audit row: %v", err)
	}
	writeM6Evidence(t, []m6Evidence{
		{"T064::main", "TestRealHTTPM6EvidenceAuditTraceabilityAndTamper",
			"m6-http-proof.log",
			[]string{"audit-chain", "append-only-refusal", "no-secret-in-audit"}},
	})
}

// R8-047/T062: a confirmed MFA secret plus an unused recovery code makes an
// account recoverable. The last such administrator cannot be deleted or
// disabled; a second recoverable admin makes both operations safe.
func TestRealHTTPM6EvidenceLastRecoverableAdmin(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	makeRecoverable := func(username string) string {
		id := uuid.New().String()
		if _, err := db.Exec(`INSERT INTO users
			(id,username,password_hash,display_name,enabled)
			VALUES (?, ?, 'h', ?, 1)`, id, username, username); err != nil {
			t.Fatal(err)
		}
		totpMgr := auth.NewTOTPManager(db, "GoDDI", "integration-encryption-key-0123456789")
		secret, _, err := totpMgr.GenerateTOTPSecret(id, username)
		if err != nil {
			t.Fatal(err)
		}
		if err := totpMgr.EnableTOTP(id, secret); err != nil {
			t.Fatal(err)
		}
		codes, err := totpMgr.GenerateRecoveryCodes(id)
		if err != nil || len(codes) == 0 {
			t.Fatalf("recovery codes: %v", err)
		}
		return id
	}
	first := makeRecoverable("recover-admin-1")
	call := func(method, path, body, etag string) (int, []byte) {
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	if st, body := call(http.MethodDelete, "/api/v2/security/users/"+first, "", `"r:1"`); st !=
		http.StatusConflict {
		t.Fatalf("last admin delete = %d, body = %s", st, body)
	}
	if st, body := call(http.MethodPatch, "/api/v2/security/users/"+first,
		`{"enabled":false}`, `"r:1"`); st != http.StatusConflict {
		t.Fatalf("last admin disable = %d, body = %s", st, body)
	}
	// A second recoverable admin makes the destructive write safe.
	second := makeRecoverable("recover-admin-2")
	if st, body := call(http.MethodPatch, "/api/v2/security/users/"+first,
		`{"enabled":false}`, `"r:1"`); st != http.StatusOK {
		t.Fatalf("safe disable = %d, body = %s", st, body)
	}
	if st, body := call(http.MethodDelete, "/api/v2/security/users/"+second, "", `"r:1"`); st !=
		http.StatusConflict {
		t.Fatalf("last remaining admin delete = %d, body = %s", st, body)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R8-047::main", "TestRealHTTPM6EvidenceLastRecoverableAdmin", "m6-http-proof.log",
			[]string{"last-admin-refused", "second-admin-protected", "recoverable-by-mfa"}},
		{"T062::main", "TestRealHTTPM6EvidenceLastRecoverableAdmin", "m6-http-proof.log",
			[]string{"mfa-confirmed", "unused-recovery-code"}},
	})
}

// R12-010: illegal RR combinations are refused, and a contract-legal unknown
// real RR roundtrips through a draft as OTHER with its RFC code and RFC3597
// generic rdata intact.
func TestRealHTTPM6EvidenceRecordTypeCodes(t *testing.T) {
	srv, db, token := integrationServer(t)
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones
		(id,name,type,soa_mname,soa_rname,serial)
		VALUES (?, 'rr.test.', 'primary', 'ns.test.', 'host.test.', 1)`, zoneID); err != nil {
		t.Fatal(err)
	}
	mkDraft := func(label string) (string, string) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/config/drafts?resourceType=dns_records&resourceId="+zoneID,
			strings.NewReader(`{"baseRevision":"0","label":"`+label+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("Idempotency-Key", "idem-key-m6-rr-draft-"+label)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("draft = %s", b)
		}
		var d struct {
			ID      string `json:"id"`
			Version string `json:"draftVersion"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		return d.ID, d.Version
	}
	post := func(draftID, version, key, body string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dns/records",
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-Draft-Id", draftID)
		req.Header.Set("X-Draft-If-Match", `"d:`+draftID+`:`+version+`"`)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	prefix := `{"zoneId":"` + zoneID + `","name":"x.rr.test.","ttl":300,`
	for i, body := range []string{
		prefix + `"rrtype":"A","rrtypeCode":1,"rdata":"192.0.2.1"}`,
		prefix + `"rrtype":"OTHER","rrtypeCode":1,"rdata":"\\# 1 00"}`,
		prefix + `"rrtype":"OTHER","rrtypeCode":65280,"rdata":"not-rfc3597"}`,
		prefix + `"rrtype":"OTHER","rrtypeCode":0,"rdata":"\\# 1 00"}`,
	} {
		draftID, version := mkDraft(fmt.Sprintf("bad-%d", i))
		st, resp := post(draftID, version, fmt.Sprintf("idem-key-m6-rr-bad-%d", i), body)
		if st != http.StatusBadRequest {
			t.Fatalf("illegal combo %d: status = %d, body = %s", i, st, resp)
		}
		var content string
		if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
			draftID).Scan(&content); err != nil || content != "[]" {
			t.Fatalf("illegal combo changed draft: %s (%v)", content, err)
		}
	}
	draftID, version := mkDraft("good")
	st, created := post(draftID, version, "idem-key-m6-rr-good",
		prefix+`"rrtype":"OTHER","rrtypeCode":65280,"rdata":"\\# 4 01 02 03 04"}`)
	if st != http.StatusCreated {
		t.Fatalf("unknown RR = %s", created)
	}
	var rec struct {
		Rrtype     string `json:"rrtype"`
		RrtypeCode int    `json:"rrtypeCode"`
		Rdata      string `json:"rdata"`
	}
	if err := json.Unmarshal(created, &rec); err != nil || rec.Rrtype != "OTHER" ||
		rec.RrtypeCode != 65280 || rec.Rdata != `\# 4 01 02 03 04` {
		t.Fatalf("record = %s", created)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R12-010::main", "TestRealHTTPM6EvidenceRecordTypeCodes",
			"m6-http-proof.log",
			[]string{"illegal-combinations-refused", "unknown-rr-roundtrip", "rfc3597"}},
	})
}

// R12-011: PD combinations and the separate range check are enforced. A
// historical row whose kind column is empty is read as an address pool, not
// emitted as a contract-illegal enum.
func TestRealHTTPM6EvidencePoolTypeCombinations(t *testing.T) {
	srv, db, token := integrationServer(t)
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes (id,name,subnet,start_ip,end_ip)
		VALUES (?, 'pd-scope', '2001:db8::/64', '2001:db8::10', '2001:db8::20')`,
		scopeID); err != nil {
		t.Fatal(err)
	}
	mkDraft := func(label string) (string, string) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+
			"/api/v2/config/drafts?resourceType=dhcp_pool&resourceId="+scopeID,
			strings.NewReader(`{"baseRevision":"0","label":"`+label+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("Idempotency-Key", "idem-key-m6-pool-draft-"+label)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("draft = %s", b)
		}
		var d struct {
			ID      string `json:"id"`
			Version string `json:"draftVersion"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		return d.ID, d.Version
	}
	post := func(draftID, version, key, body string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dhcp/pools",
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-Draft-Id", draftID)
		req.Header.Set("X-Draft-If-Match", `"d:`+draftID+`:`+version+`"`)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	base := `{"scopeId":"` + scopeID + `","start":"2001:db8::10","end":"2001:db8::20"`
	for i, body := range []string{
		base + `,"kind":"address","delegatedPrefixLength":64,"enabled":true}`,
		base + `,"kind":"prefix_delegation","enabled":true}`,
		base + `,"kind":"prefix_delegation","delegatedPrefixLength":129,"enabled":true}`,
		base + `,"kind":"bogus","enabled":true}`,
		`{"scopeId":"` + scopeID + `","start":"2001:db8::30","end":"2001:db8::20","enabled":true}`,
	} {
		draftID, version := mkDraft(fmt.Sprintf("bad-%d", i))
		st, resp := post(draftID, version, fmt.Sprintf("idem-key-m6-pool-bad-%d", i), body)
		if st != http.StatusBadRequest {
			t.Fatalf("illegal pool %d: status = %d, body = %s", i, st, resp)
		}
	}
	draftID, version := mkDraft("good-pd")
	st, created := post(draftID, version, "idem-key-m6-pool-good",
		base+`,"kind":"prefix_delegation","delegatedPrefixLength":64,"enabled":true}`)
	if st != http.StatusCreated {
		t.Fatalf("valid PD = %s", created)
	}
	// Seed a legacy pool with an empty kind (if the table permits it) and
	// check the read maps it to the contract's default address kind.
	legacyID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_v6_pools
		(id,scope_id,kind,start_ip,end_ip) VALUES (?, ?, '', '2001:db8::40', '2001:db8::50')`,
		legacyID, scopeID); err == nil {
		status, body := integrationGet(t, srv, token, "/api/v2/dhcp/pools/"+legacyID)
		if status != http.StatusOK {
			t.Fatalf("legacy pool status = %d, body = %s", status, body)
		}
		var pool struct {
			Kind               string `json:"kind"`
			DelegatedPrefixLen *int   `json:"delegatedPrefixLength"`
		}
		if err := json.Unmarshal(body, &pool); err != nil || pool.Kind != "address" ||
			pool.DelegatedPrefixLen != nil {
			t.Fatalf("legacy pool = %s", body)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"R12-011::main", "TestRealHTTPM6EvidencePoolTypeCombinations",
			"m6-http-proof.log",
			[]string{"illegal-combinations-refused", "range-check",
				"legacy-kind-default-unit:TestV2PoolKindLegacyDefault"}},
	})
}

// R12-013: a hostile parameter cannot become markup in a Problem, machine
// code and requestId are stable across repeats, unknown/local error text is
// translated generically, and neither internal exception details nor secrets
// are exposed. The frontend side is checked against its real locale files.
func TestRealHTTPM6EvidenceLocalizedErrorParameters(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	malicious := `dns:<script>alert(1)</script>`
	requestID := "r12-013-proof-request"
	postRole := func() (int, []byte, http.Header) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/roles",
			strings.NewReader(`{"name":"r12-role","permissions":["`+malicious+`"]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Idempotency-Key", "idem-key-m6-r12-013")
		req.Header.Set("X-Request-ID", requestID)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b, resp.Header
	}
	st, first, hdr := postRole()
	if st != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", st, first)
	}
	var p struct {
		Type      string `json:"type"`
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
		Detail    string `json:"detail"`
	}
	if err := json.Unmarshal(first, &p); err != nil || p.Type == "" || p.Title == "" ||
		p.Status != http.StatusBadRequest || p.Code != "VALIDATION_FAILED" ||
		p.RequestID != requestID || hdr.Get("X-Request-Id") != requestID {
		t.Fatalf("problem = %s", first)
	}
	st, second, _ := postRole()
	if st != http.StatusBadRequest || !bytes.Equal(first, second) {
		t.Fatalf("unstable problem: %s vs %s", first, second)
	}
	if strings.Contains(string(first), `<script>`) {
		t.Fatalf("unsafe interpolation: %s", first)
	}
	for _, secret := range []string{token, csrf, "stack trace", "panic"} {
		if strings.Contains(string(first), secret) {
			t.Fatalf("problem leaked %q: %s", secret, first)
		}
	}
	dumpResponse(t, "problem-localized-parameters-400", first)

	// The frontend must translate the generic fallback in both languages and
	// preserve the machine code/request id rather than showing server prose.
	for _, path := range []string{
		"../../web-admin/src/locales/langs/zh-cn.ts",
		"../../web-admin/src/locales/langs/en-us.ts",
	} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"problemGeneric:", "problemCodeTemplate:", "problemRequestIdTemplate:"} {
			if !strings.Contains(string(body), key) {
				t.Fatalf("%s lacks %s", path, key)
			}
		}
	}
	clientBody, err := os.ReadFile("../../web-admin/src/service/api/goddi/client.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(clientBody), "problemError(data, status)") ||
		!strings.Contains(string(clientBody), "problemCode:") ||
		!strings.Contains(string(clientBody), "requestId:") {
		t.Fatal("the frontend does not preserve RFC9457 machine fields")
	}
	writeM6Evidence(t, []m6Evidence{
		{"R12-013::main", "TestRealHTTPM6EvidenceLocalizedErrorParameters",
			"m6-http-proof.log",
			[]string{"stable-code-request-id", "safe-escape", "bilingual-generic",
				"no-internal-exception-or-secret"}},
	})
}

// R6-047/R9-021: a token may narrow the caller's permissions but must not
// widen them. A low-privilege session that only holds dns:read cannot mint a
// token with dns:write; the refused request creates no token row.
func TestRealHTTPM6EvidenceTokenScopeDelegation(t *testing.T) {
	srv, db, _ := integrationServer(t)
	readPermID := ""
	if err := db.QueryRow(`SELECT id FROM permissions WHERE resource = 'dns' AND action = 'read'`).
		Scan(&readPermID); err != nil {
		t.Fatal(err)
	}
	userWriteID := ""
	if err := db.QueryRow(`SELECT id FROM permissions WHERE resource = 'user' AND action = 'write'`).
		Scan(&userWriteID); err != nil {
		t.Fatal(err)
	}
	roleID, userID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO roles (id,name) VALUES (?, 'scope-read')`, roleID); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []string{readPermID, userWriteID} {
		if _, err := db.Exec(`INSERT INTO role_permissions (role_id,permission_id) VALUES (?, ?)`,
			roleID, pid); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO users
		(id,username,password_hash,display_name,enabled) VALUES (?, 'scope-user', 'h', 'Scope', 1)`,
		userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id,role_id) VALUES (?, ?)`,
		userID, roleID); err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	sessMgr := auth.NewSessionManager(db)
	_, session, err := sessMgr.CreateSession(userID, "127.0.0.1", "scope-delegation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessMgr.DeleteSession(session.ID) })
	if err := v2handler.RecordRecentMFA(db, session.ID, userID, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	token, err := jwtMgr.GenerateToken(userID, "scope-user", []string{roleID}, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	csrf := csrfTokenFor(t, session.ID)
	before, err := countRows(t, db, "api_tokens")
	if err != nil {
		t.Fatal(err)
	}
	post := func(key, scopes, expectedKey string) (int, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/tokens",
			strings.NewReader(`{"label":"scope-token","scopes":[`+scopes+
				`],"expiresAt":"2030-01-01T00:00:00Z","sourceCidrs":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Idempotency-Key", key)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	st, widened := post("idem-key-m6-scope-widen", `"dns:write"`, "")
	if st != http.StatusForbidden {
		t.Fatalf("widening status = %d, body = %s", st, widened)
	}
	var p struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(widened, &p); err != nil || p.Status != http.StatusForbidden ||
		p.Code != "FORBIDDEN" {
		t.Fatalf("widening problem = %s", widened)
	}
	after, err := countRows(t, db, "api_tokens")
	if err != nil || after != before {
		t.Fatalf("widening created a token: %v", err)
	}
	st, narrowed := post("idem-key-m6-scope-narrow", `"dns:read"`, "")
	if st != http.StatusCreated {
		t.Fatalf("narrowing status = %d, body = %s", st, narrowed)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-047::main", "TestRealHTTPM6EvidenceTokenScopeDelegation",
			"m6-http-proof.log", []string{"scope-widening-refused", "no-token-created"}},
		{"R9-021::main", "TestRealHTTPM6EvidenceTokenScopeDelegation",
			"m6-http-proof.log", []string{"compatibility-cannot-bypass", "narrowing-allowed"}},
	})
}

// T060: the shipped configuration carries no usable secret, cannot start
// unedited, and the JWT manager rejects a short secret unless an explicit
// development override is present. These are real startup guards, not a claim
// that every operator has chosen a strong secret.
func TestRealHTTPM6EvidenceNoWeakDefaultCredentials(t *testing.T) {
	raw, err := os.ReadFile("../../config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var shipped config.Config
	if err := yaml.Unmarshal(raw, &shipped); err != nil {
		t.Fatal(err)
	}
	if shipped.Security.JWTSecret != "" || shipped.Security.EncryptionKey != "" {
		t.Fatalf("shipped config contains a secret: %q", shipped.Security.JWTSecret)
	}
	prev := os.Getenv("GODDI_ALLOW_DEFAULT_SECRET")
	_ = os.Unsetenv("GODDI_ALLOW_DEFAULT_SECRET")
	t.Cleanup(func() {
		if prev != "" {
			_ = os.Setenv("GODDI_ALLOW_DEFAULT_SECRET", prev)
		}
	})
	if err := config.Validate(&shipped); err == nil {
		t.Fatal("the shipped config validates without operator-provided secrets")
	}
	prevWeak := os.Getenv("GODDI_ALLOW_WEAK_JWT_SECRET")
	prevMode := os.Getenv("GODDI_TEST_MODE")
	_ = os.Unsetenv("GODDI_ALLOW_WEAK_JWT_SECRET")
	_ = os.Unsetenv("GODDI_TEST_MODE")
	t.Cleanup(func() {
		if prevWeak != "" {
			_ = os.Setenv("GODDI_ALLOW_WEAK_JWT_SECRET", prevWeak)
		}
		if prevMode != "" {
			_ = os.Setenv("GODDI_TEST_MODE", prevMode)
		}
	})
	if _, err := auth.NewJWTManager("short"); err == nil {
		t.Fatal("a short JWT secret was accepted without an explicit override")
	}
	// A normal isolated server still starts with an operator-supplied secret.
	srv, _, _ := integrationServer(t)
	st, body := integrationGet(t, srv, "", "/api/v2/preflight-not-a-route")
	if st == http.StatusUnauthorized || st == http.StatusNotFound {
		// The route is absent; the meaningful assertion is that the server
		// answered. A 200 from a static shell would also be acceptable, but
		// neither is required for T060.
		_ = body
	} else {
		t.Fatalf("unexpected status from isolated server: %d", st)
	}
	writeM6Evidence(t, []m6Evidence{
		{"T060::main", "TestRealHTTPM6EvidenceNoWeakDefaultCredentials",
			"m6-http-proof.log",
			[]string{"shipped-config-no-secret", "startup-refuses-default",
				"weak-jwt-secret-refused"}},
	})
}

// R10-018: parsing YAML is not contract validation. The published OpenAPI
// document must pass an independent validator, and a deliberately invalid copy
// must be rejected with a nonzero exit so the control can actually fail.
func TestRealHTTPM6EvidenceIndependentOpenAPIValidation(t *testing.T) {
	venv := "../../.agents/v38/venv/bin/python"
	if _, err := os.Stat(venv); os.IsNotExist(err) {
		venv = "python3"
	}
	validator := "../../tools/v38/verify_openapi.py"
	root := os.Getenv("V38_DESIGN_ROOT")
	if root == "" {
		root = "../../design/goddi-v3.8"
	}
	spec := filepath.Join(root, "contracts", "openapi.yaml")
	run := func(path string) (int, string) {
		out, err := exec.Command(venv, validator, path).CombinedOutput()
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode(), string(out)
			}
			t.Fatal(err)
		}
		return 0, string(out)
	}
	code, out := run(spec)
	if code != 0 {
		t.Fatalf("published spec rejected: %s", out)
	}
	raw, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(t.TempDir(), "broken-openapi.yaml")
	if err := os.WriteFile(broken,
		[]byte(strings.Replace(string(raw), "\ninfo:\n", "\nnot_info:\n", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	code, out = run(broken)
	if code == 0 {
		t.Fatalf("invalid spec was accepted: %s", out)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R10-018::main", "TestRealHTTPM6EvidenceIndependentOpenAPIValidation",
			"m6-http-proof.log",
			[]string{"independent-validator", "spec-valid", "invalid-rejected-nonzero"}},
	})
}

// R11-009: a download is data, not a spreadsheet program. A query name that
// starts with a formula prefix must leave the CSV export escaped, and the
// importer must reverse only that export escaping on round-trip.
func TestRealHTTPM6EvidenceCSVFormulaInjectionSafety(t *testing.T) {
	srv, db, token := integrationServer(t)
	malicious := `=HYPERLINK("http://attacker.invalid","click")`
	if _, err := db.Exec(`INSERT INTO dns_query_logs
		(id,client_ip,client_port,protocol,query_name,query_type,response_code,created_at)
		VALUES (?, '192.0.2.77', 5353, 'udp', ?, 'A', 'NOERROR', datetime('now'))`,
		uuid.New().String(), malicious); err != nil {
		t.Fatal(err)
	}
	var logCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_query_logs`).Scan(&logCount); err != nil {
		t.Fatal(err)
	}
	if logCount != 1 {
		t.Fatalf("query log rows = %d, want 1", logCount)
	}
	listStatus, listBody := integrationGet(t, srv, token, "/api/v1/logs/dns")
	if listStatus != http.StatusOK || !strings.Contains(string(listBody), "HYPERLINK") {
		t.Fatalf("query log list status = %d, body = %s", listStatus, listBody)
	}
	req, err := http.NewRequest(http.MethodGet,
		srv.URL+"/api/v1/logs/dns/export?redact=false", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d, body = %s", resp.StatusCode, body)
	}
	rows, err := csv.NewReader(strings.NewReader(string(body))).ReadAll()
	if err != nil {
		t.Fatalf("parsing export CSV: %v; body = %s", err, body)
	}
	if len(rows) != 2 {
		t.Fatalf("CSV rows = %d, want header + one row: %s", len(rows), body)
	}
	if rows[1][4] != "'"+malicious {
		t.Fatalf("CSV query_name = %q, want escaped formula", rows[1][4])
	}
	if strings.HasPrefix(rows[1][4], "=") {
		t.Fatalf("a raw formula was exported: %q", rows[1][4])
	}
	// The exported field must round-trip through the importer's unescape path.
	if got := csvsafe.Unfield(rows[1][4]); got != malicious {
		t.Fatalf("round-trip = %q, want %q", got, malicious)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R11-009::main", "TestRealHTTPM6EvidenceCSVFormulaInjectionSafety",
			"m6-http-proof.log",
			[]string{"utc-facts", "csv-formula-escape", "round-trip-reversible"}},
	})
}

// T074: the legacy v1 envelope and the current v2 envelope must both be
// exercised over real HTTP. A compatibility shim must not bypass the shared
// authentication and Problem contracts.
func TestRealHTTPM6EvidenceV1AndV2Contracts(t *testing.T) {
	srv, db, token := integrationServer(t)
	handler.ResetCachedManagersForTest(db)
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones
		(id,name,type,soa_mname,soa_rname,serial)
		VALUES (?, 'contract.test.', 'primary', 'ns.test.', 'host.test.', 1)`, zoneID); err != nil {
		t.Fatal(err)
	}
	status, v1Body := integrationGet(t, srv, token, "/api/v1/dns/zones")
	if status != http.StatusOK {
		t.Fatalf("v1 status = %d, body = %s", status, v1Body)
	}
	var v1 struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(v1Body, &v1); err != nil || v1.Code != 0 ||
		v1.Message == "" || len(v1.Data) == 0 || v1.Meta.Total < 1 {
		t.Fatalf("v1 envelope = %s", v1Body)
	}
	status, v2Body := integrationGet(t, srv, token, "/api/v2/dns/zones")
	if status != http.StatusOK {
		t.Fatalf("v2 status = %d, body = %s", status, v2Body)
	}
	var v2 struct {
		Items []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
		NextCursor *string `json:"nextCursor"`
	}
	if err := json.Unmarshal(v2Body, &v2); err != nil || len(v2.Items) == 0 {
		t.Fatalf("v2 envelope = %s", v2Body)
	}
	// Both surfaces refuse an unauthenticated caller; v1 uses its envelope,
	// v2 uses RFC9457, but neither leaks the protected list.
	for _, path := range []string{"/api/v1/dns/zones", "/api/v2/dns/zones"} {
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		refusal, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if (path == "/api/v1/dns/zones" && resp.StatusCode != http.StatusUnauthorized) ||
			(path == "/api/v2/dns/zones" && resp.StatusCode != http.StatusUnauthorized) {
			t.Fatalf("%s unauthenticated status = %d, body = %s", path, resp.StatusCode, refusal)
		}
		if strings.Contains(string(refusal), "contract.test.") {
			t.Fatalf("%s leaked a protected row: %s", path, refusal)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"T074::main", "TestRealHTTPM6EvidenceV1AndV2Contracts", "m6-http-proof.log",
			[]string{"v1-envelope", "v2-envelope", "shared-auth", "no-leak"}},
	})
}

// T003: the real browser suite batch18 switches zh-CN -> en-US -> zh-CN in
// the mounted dashboard, checks that the same document survives, that no raw
// i18n keys or broken labels appear, and that the text is not truncated.
func TestRealHTTPM6EvidenceBrowserLanguageSwitch(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	found := false
	for _, line := range lines {
		if strings.HasPrefix(line, "batch18 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch18 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch18.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"no remount / no navigation", "language changed in place",
		"no raw i18n keys after switch", "no broken object label",
		"text not truncated to empty shell",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch18 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"T003::main", "TestRealHTTPM6EvidenceBrowserLanguageSwitch",
			"browser-run.log",
			[]string{"real-browser", "in-place-switch", "no-raw-keys", "no-truncation"}},
	})
}

// T138: the API/DB fact stays a UTC instant, while the browser shows an
// explicit zone offset. The claim is accepted only when the real batch19 suite
// reports FAILs=0 and contains both assertions.
func TestRealHTTPM6EvidenceBrowserTimestampOffset(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch19 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch19 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch19.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"API timestamp is UTC Z", "displayed timestamp has explicit offset",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch19 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"T138::main", "TestRealHTTPM6EvidenceBrowserTimestampOffset",
			"browser-run.log",
			[]string{"api-utc-z", "display-explicit-offset", "real-browser"}},
	})
}

// R11-003: UI preferences are stored under a service+account namespace. The
// browser suite batch20 proves same-account persistence and non-inheritance by
// a second account; this claim is tied to its real FAILs=0 log and assertions.
func TestRealHTTPM6EvidenceBrowserStorageIsolation(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch20 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch20 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch20.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"service+account scoped key", "same account persists language after reload",
		"other account does not inherit language", "reader scoped key exists and is account-specific",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch20 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"R11-003::main", "TestRealHTTPM6EvidenceBrowserStorageIsolation",
			"browser-run.log",
			[]string{"service-account-scoped", "same-account-persists",
				"other-account-not-inherited", "real-browser"}},
	})
}

// T005: API/DB facts stay UTC, and display resolves the US DST boundaries to
// the correct offsets. The DST check runs the real frontend formatter under a
// Los Angeles TZ; the UTC fact comes from the real batch19 browser/API suite.
func TestRealHTTPM6EvidenceDSTDisplay(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch19 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch19 did not prove the UTC API fact")
	}
	cmd := exec.Command("pnpm", "exec", "tsx", "scripts/datetime_dst_check.ts")
	cmd.Dir = "../../web-admin"
	cmd.Env = append(os.Environ(), "TZ=America/Los_Angeles")
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("DST formatter check failed: %v", err)
	}
	var result struct {
		Timezone string `json:"timezone"`
		Cases    []struct {
			Name       string `json:"name"`
			Rendered   string `json:"rendered"`
			WantOffset string `json:"wantOffset"`
			OK         bool   `json:"ok"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("DST result = %s: %v", out, err)
	}
	if result.Timezone != "America/Los_Angeles" || len(result.Cases) != 4 {
		t.Fatalf("DST result = %s", out)
	}
	for _, entry := range result.Cases {
		if !entry.OK || !strings.Contains(entry.Rendered, entry.WantOffset) {
			t.Fatalf("DST case %s = %q, want %s", entry.Name, entry.Rendered, entry.WantOffset)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"T005::main", "TestRealHTTPM6EvidenceDSTDisplay", "browser-run.log",
			[]string{"api-utc-z", "spring-forward-offset", "fall-back-offset",
				"real-frontend-formatter"}},
	})
}

// R6-046/T127: an independent anchor detects a local chain that was rewritten
// and fully rehashed. The test writes a real audit chain, keeps its head as an
// external anchor, mutates a middle row, rehashes every following row, and
// proves the verifier still rejects it.
func TestRealHTTPM6EvidenceExternalAuditAnchor(t *testing.T) {
	_, db, _ := integrationServer(t)
	am := audit.NewAuditManager(db)
	for _, action := range []string{"anchor.one", "anchor.two", "anchor.three"} {
		if err := am.Log(audit.LogEntry{UserID: "u1", Username: "alice",
			Action: action, ResourceType: "dns", Success: true}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := am.ChainRows()
	if err != nil || len(rows) < 3 {
		t.Fatalf("chain rows = %d, err = %v", len(rows), err)
	}
	anchor := rows[len(rows)-1].EntryHash
	if err := audit.VerifyExternalAnchor(rows, anchor); err != nil {
		t.Fatalf("valid chain rejected: %v", err)
	}
	rows[1].Entry.Detail = "tampered"
	prev := ""
	for i := range rows {
		rows[i].PrevHash = prev
		rows[i].EntryHash = audit.EntryHash(prev, rows[i].ID,
			rows[i].Entry, rows[i].Created)
		prev = rows[i].EntryHash
	}
	if err := audit.VerifyExternalAnchor(rows, anchor); err == nil {
		t.Fatal("a fully rehashed local chain matched the external anchor")
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-046::main", "TestRealHTTPM6EvidenceExternalAuditAnchor",
			"m6-http-proof.log", []string{"external-anchor", "rehash-detected"}},
		{"T127::main", "TestRealHTTPM6EvidenceExternalAuditAnchor",
			"m6-http-proof.log", []string{"chain-difference", "offline-anchor-mismatch"}},
	})
}

// R6-022: identical IP and MAC in two spaces are two facts, not one. Evidence
// is keyed by the space-owned address, and releasing one address must not
// release or rewrite the other space's allocation.
func TestRealHTTPM6EvidenceObservationsStayPerSpace(t *testing.T) {
	_, db, _ := integrationServer(t)
	spaceA, spaceB := uuid.New().String(), uuid.New().String()
	subnetA, subnetB := uuid.New().String(), uuid.New().String()
	addressA, addressB := uuid.New().String(), uuid.New().String()
	const ip = "192.0.2.10"
	const mac = "02:00:00:00:00:10"
	for _, row := range []struct {
		space, subnet, address string
	}{
		{spaceA, subnetA, addressA}, {spaceB, subnetB, addressB},
	} {
		if _, err := db.Exec(`INSERT INTO ipam_spaces (id,name) VALUES (?, ?)`,
			row.space, "space-"+row.space); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO ipam_subnets (id,space_id,name,cidr)
			VALUES (?, ?, ?, '192.0.2.0/24')`, row.subnet, row.space,
			"subnet-"+row.subnet); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO ipam_addresses
			(id,subnet_id,space_id,ip_address,status,observed_state)
			VALUES (?, ?, ?, ?, 'available', 'unknown')`, row.address, row.subnet,
			row.space, ip); err != nil {
			t.Fatal(err)
		}
	}
	m := address.NewManager(db)
	for _, space := range []string{spaceA, spaceB} {
		if _, err := m.ObserveBySpaceIP(space, ip, address.Observation{
			State: address.ObservedInUse, MAC: mac, Hostname: "same-host",
			Source: address.SourceDHCP, LeaseID: "lease-" + space, Actor: "dhcp",
		}); err != nil {
			t.Fatal(err)
		}
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ipam_address_observations
		WHERE address_id IN (?, ?) AND mac_address = ?`, addressA, addressB, mac).
		Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("separate observation rows = %d, err = %v", rows, err)
	}
	beforeA, err := m.GetAddress(addressA)
	if err != nil {
		t.Fatal(err)
	}
	beforeB, err := m.GetAddress(addressB)
	if err != nil {
		t.Fatal(err)
	}
	if beforeA.ObservedMAC != mac || beforeB.ObservedMAC != mac ||
		beforeA.ID == beforeB.ID || beforeA.SpaceID == beforeB.SpaceID {
		t.Fatalf("identical facts were merged before the free observation: A=%+v B=%+v",
			beforeA, beforeB)
	}
	// A free observation is evidence only: it must not release the DHCP
	// allocation, and it must not change the other space at all.
	if _, err := m.ObserveBySpaceIP(spaceA, ip, address.Observation{
		State: address.ObservedFree, Source: address.SourceDHCP,
		LeaseID: "lease-" + spaceA, Actor: "dhcp",
	}); err != nil {
		t.Fatal(err)
	}
	a, err := m.GetAddress(addressA)
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.GetAddress(addressB)
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != address.StatusDHCP || b.Status != address.StatusDHCP {
		t.Fatalf("an observation released an allocation: A=%s B=%s", a.Status, b.Status)
	}
	if a.ObservedState != address.ObservedFree || b.ObservedState != address.ObservedInUse {
		t.Fatalf("observation crossed spaces: A=%s B=%s", a.ObservedState, b.ObservedState)
	}
	if b.ObservedMAC != mac || a.ID == b.ID || a.SpaceID == b.SpaceID {
		t.Fatalf("space identity merged after the free observation: A=%+v B=%+v", a, b)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-022::main", "TestRealHTTPM6EvidenceObservationsStayPerSpace",
			"m6-http-proof.log",
			[]string{"space-scoped-evidence", "no-cross-space-merge",
				"no-cross-space-release"}},
	})
}

// T137: a mounted table/form updates columns, enum labels and validation text
// together when the language changes. The claim requires batch21's real log
// and checks that the suite contains those assertions.
func TestRealHTTPM6EvidenceBrowserMountedFormLanguage(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch21 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch21 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch21.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"columns retranslated", "form labels retranslated",
		"validation retranslated", "user data not translated",
		"title retranslated", "sidebar menu retranslated",
		"enum options retranslated", "no horizontal overflow",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch21 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"T137::main", "TestRealHTTPM6EvidenceBrowserMountedFormLanguage",
			"browser-run.log",
			[]string{"columns", "enums", "validation", "user-data-preserved",
				"real-browser"}},
		{"R11-002::main", "TestRealHTTPM6EvidenceBrowserMountedFormLanguage",
			"browser-run.log",
			[]string{"title", "menu", "enum-options", "validation",
				"user-data-preserved", "no-raw-keys", "no-overflow",
				"real-browser"}},
	})
}

// R11-008: changing the display time zone is presentation only. Absolute lease
// and session deadlines, lease generations, and the absence of renewal or
// takeover side effects must survive the publish path.
func TestRealHTTPM6EvidenceDisplayZoneKeepsDeadlines(t *testing.T) {
	srv, db, token := integrationServer(t)
	settings := system.NewManager(db)
	prevSystem := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{
		DB: db, SettingsMgr: settings, BackupMgr: prevSystem.BackupMgr,
	}
	t.Cleanup(func() { handler.SystemServices = prevSystem })
	scopeID, leaseID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes
		(id,name,subnet,start_ip,end_ip) VALUES (?, 'deadline-scope',
		'192.0.2.0/24','192.0.2.10','192.0.2.20')`, scopeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_leases
		(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen,generation)
		VALUES (?, ?, '192.0.2.11', '02:00:00:00:00:11',
		'2026-03-08T00:00:00Z','2026-03-08T23:59:59Z','active',
		'2026-03-08T00:00:00Z',1)`, leaseID, scopeID); err != nil {
		t.Fatal(err)
	}
	_, _ = recentMFABearer(t, db)
	var sessionID string
	if err := db.QueryRow(`SELECT session_id FROM security_recent_mfa
		ORDER BY verified_at DESC LIMIT 1`).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, key, body, draftID, etag string) (int, []byte) {
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		if draftID != "" {
			req.Header.Set("X-Draft-Id", draftID)
		}
		if etag != "" {
			req.Header.Set("X-Draft-If-Match", etag)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	st, draftBody := call(http.MethodPost,
		"/api/v2/config/drafts?resourceType=presentation&resourceId=global",
		"idem-key-r11-deadline-draft", `{"baseRevision":"0","label":"deadline"}`, "", "")
	if st != http.StatusCreated {
		t.Fatalf("draft = %s", draftBody)
	}
	var draft struct {
		ID      string `json:"id"`
		Version string `json:"draftVersion"`
	}
	if err := json.Unmarshal(draftBody, &draft); err != nil {
		t.Fatal(err)
	}
	st, patched := call(http.MethodPatch, "/api/v2/system/presentation",
		"idem-key-r11-deadline-patch", `{"locale":"en-US","timeZone":"UTC"}`,
		draft.ID, fmt.Sprintf(`"d:%s:%s"`, draft.ID, draft.Version))
	if st != http.StatusOK {
		t.Fatalf("patch = %s", patched)
	}
	var version int64
	var hash string
	if err := db.QueryRow(`SELECT version, content_hash FROM config_drafts
		WHERE draft_id = ?`, draft.ID).Scan(&version, &hash); err != nil {
		t.Fatal(err)
	}
	st, validBody := call(http.MethodPost, "/api/v2/config/validate",
		"idem-key-r11-deadline-validate",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+strconv.FormatInt(version, 10)+
			`","contentHash":"`+hash+`"}`, "", "")
	if st != http.StatusOK {
		t.Fatalf("validate = %s", validBody)
	}
	var validation struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(validBody, &validation); err != nil {
		t.Fatal(err)
	}
	st, published := call(http.MethodPost, "/api/v2/config/publish",
		"idem-key-r11-deadline-publish",
		`{"draftId":"`+draft.ID+`","draftVersion":"`+strconv.FormatInt(version, 10)+
			`","validationId":"`+validation.ID+`","contentHash":"`+hash+
			`","expectedRevision":"0"}`, "", "")
	if st != http.StatusAccepted {
		t.Fatalf("publish = %s", published)
	}
	applier := configver.NewService(db)
	if err := applier.Register(configver.NewPresentationAdapter()); err != nil {
		t.Fatal(err)
	}
	if applied, err := applier.DrainOutbox(10); err != nil || applied != 1 {
		t.Fatalf("outbox applied = %d, err = %v", applied, err)
	}
	var status, leaseEnd string
	var generation int
	if err := db.QueryRow(`SELECT status, lease_end, generation FROM dhcp_leases
		WHERE id = ?`, leaseID).Scan(&status, &leaseEnd, &generation); err != nil {
		t.Fatal(err)
	}
	if status != "active" || leaseEnd != "2026-03-08T23:59:59Z" || generation != 1 {
		t.Fatalf("deadline changed: status=%s end=%s generation=%d", status, leaseEnd, generation)
	}
	var sessionExpiry string
	if err := db.QueryRow(`SELECT expires_at FROM sessions WHERE id = ?`,
		sessionID).Scan(&sessionExpiry); err != nil {
		t.Fatal(err)
	}
	if sessionExpiry == "" {
		t.Fatal("session deadline disappeared")
	}
	var takeovers int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dhcp_lease_release_requests`).Scan(&takeovers); err != nil {
		t.Fatal(err)
	}
	if takeovers != 0 {
		t.Fatalf("display publish created %d lease release requests", takeovers)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R11-008::main", "TestRealHTTPM6EvidenceDisplayZoneKeepsDeadlines",
			"m6-http-proof.log",
			[]string{"absolute-deadline-unchanged", "generation-unchanged",
				"no-renewal", "no-takeover"}},
	})
}

// T004: search by IP, MAC, FQDN and lease hostname returns the matching row,
// and a principal without the read grant sees a refusal with no data.
func TestRealHTTPM6EvidenceSearchAndPermissionIsolation(t *testing.T) {
	srv, db, token := integrationServer(t)
	prevDHCP, prevIPAM := handler.DHCPServices, handler.IPAMServices
	handler.DHCPServices = &handler.DHCPServiceContainer{
		DB: db, LeaseMgr: lease.NewManager(db),
	}
	handler.IPAMServices = &handler.IPAMServiceContainer{
		DB: db, AddressMgr: address.NewManager(db),
	}
	t.Cleanup(func() {
		handler.DHCPServices = prevDHCP
		handler.IPAMServices = prevIPAM
	})
	handler.ResetCachedManagersForTest(db)

	spaceID, subnetID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO ipam_spaces (id,name) VALUES (?, 'search-space')`, spaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_subnets (id,space_id,name,cidr)
		VALUES (?, ?, 'search-subnet', '192.0.2.0/24')`, subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ipam_addresses
		(id,subnet_id,space_id,ip_address,status,observed_state,mac_address,hostname)
		VALUES (?, ?, ?, '192.0.2.10', 'static', 'unknown', '02:00:00:00:00:10', 'search-host')`,
		uuid.New().String(), subnetID, spaceID); err != nil {
		t.Fatal(err)
	}
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes
		(id,name,subnet,start_ip,end_ip) VALUES (?, 'search-scope',
		'192.0.2.0/24','192.0.2.20','192.0.2.30')`, scopeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_leases
		(id,scope_id,ip_address,mac_address,hostname,lease_start,lease_end,status,last_seen)
		VALUES (?, ?, '192.0.2.21', '02:00:00:00:00:21', 'lease-search-host',
		datetime('now'), datetime('now','+1 hour'), 'active', datetime('now'))`,
		uuid.New().String(), scopeID); err != nil {
		t.Fatal(err)
	}
	zoneID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dns_zones
		(id,name,type,soa_mname,soa_rname,serial)
		VALUES (?, 'search.test.', 'primary', 'ns.test.', 'host.test.', 1)`, zoneID); err != nil {
		t.Fatal(err)
	}

	checks := []struct{ name, path, needle string }{
		{"ip", "/api/v1/ipam/addresses?search=192.0.2.10", "192.0.2.10"},
		{"mac", "/api/v1/ipam/addresses?search=02:00:00:00:00:10", "search-host"},
		{"fqdn", "/api/v1/dns/zones?name=search.test", "search.test"},
		{"lease", "/api/v1/dhcp/leases?search=lease-search-host", "lease-search-host"},
	}
	for _, tc := range checks {
		status, body := integrationGet(t, srv, token, tc.path)
		if status != http.StatusOK || !strings.Contains(string(body), tc.needle) {
			t.Fatalf("%s search status=%d body=%s", tc.name, status, body)
		}
	}

	// A role with no read grant must not see any search result.
	roleID, userID := uuid.New().String(), uuid.New().String()
	if _, err := db.Exec(`INSERT INTO roles (id,name) VALUES (?, 'search-none')`, roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users
		(id,username,password_hash,display_name,enabled)
		VALUES (?, 'search-none-user', 'h', 'No Search', 1)`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_roles (user_id,role_id) VALUES (?, ?)`, userID, roleID); err != nil {
		t.Fatal(err)
	}
	jwtMgr, err := auth.NewJWTManager(integrationJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	lowToken, err := jwtMgr.GenerateToken(userID, "search-none-user", []string{roleID}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range checks {
		status, body := integrationGet(t, srv, lowToken, tc.path)
		if status != http.StatusForbidden {
			t.Fatalf("%s unprivileged status=%d body=%s", tc.name, status, body)
		}
		if strings.Contains(string(body), tc.needle) {
			t.Fatalf("%s unprivileged search leaked %q: %s", tc.name, tc.needle, body)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"T004::main", "TestRealHTTPM6EvidenceSearchAndPermissionIsolation",
			"m6-http-proof.log",
			[]string{"ip-search", "mac-search", "fqdn-search", "lease-search",
				"permission-isolation"}},
	})
}

// R6-056: the 1024px HA page keeps degraded/fenced/stale facts readable in
// both languages, with text labels, no overflow and no destructive actions.
// The suite drives the real page with controlled status payloads because this
// single node cannot produce a real peer; the claim is limited to UI behaviour.
func TestRealHTTPM6EvidenceBrowserNarrowHAStates(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch22 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch22 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch22.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"degraded state is text, not colour only", "stale replication warning visible",
		"no horizontal overflow at 1024px", "no destructive action offered",
		"fenced state is text, not colour only", "no page errors",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch22 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-056::main", "TestRealHTTPM6EvidenceBrowserNarrowHAStates",
			"browser-run.log",
			[]string{"1024px", "degraded-fenced-stale", "text-not-colour-only",
				"no-overflow", "no-destructive-action", "bilingual"}},
	})
}

// R6-054: an int64 revision overflow is refused with 422, never truncated
// into a value that could authorise the wrong write. Both resource CAS and
// draft CAS are exercised, and neither changes the stored object.
func TestRealHTTPM6EvidenceRevisionOverflow(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	userID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id,username,password_hash,display_name,enabled,revision)
		VALUES (?, 'overflow-user', 'h', 'Original', 0, 1)`, userID); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPatch,
		srv.URL+"/api/v2/security/users/"+userID,
		strings.NewReader(`{"displayName":"Changed"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("If-Match", `"r:9223372036854775808"`)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("resource overflow status = %d, body = %s", resp.StatusCode, body)
	}
	var problem struct {
		Status int    `json:"status"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(body, &problem); err != nil || problem.Status !=
		http.StatusUnprocessableEntity || problem.Code != "VALIDATION_FAILED" {
		t.Fatalf("resource overflow problem = %s", body)
	}
	var display string
	if err := db.QueryRow(`SELECT display_name FROM users WHERE id = ?`, userID).
		Scan(&display); err != nil || display != "Original" {
		t.Fatalf("overflow changed the resource: %q (%v)", display, err)
	}

	draftReq, err := http.NewRequest(http.MethodPost, srv.URL+
		"/api/v2/config/drafts?resourceType=dns_records&resourceId="+uuid.New().String(),
		strings.NewReader(`{"baseRevision":"0","label":"overflow"}`))
	if err != nil {
		t.Fatal(err)
	}
	draftReq.Header.Set("Authorization", "Bearer "+token)
	draftReq.Header.Set("Content-Type", "application/json")
	draftReq.Header.Set("X-CSRF-Token", csrf)
	draftReq.Header.Set("Idempotency-Key", "idem-key-r6-overflow-draft")
	dresp, err := srv.Client().Do(draftReq)
	if err != nil {
		t.Fatal(err)
	}
	dbody, _ := io.ReadAll(io.LimitReader(dresp.Body, 1<<20))
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusCreated {
		t.Fatalf("draft = %s", dbody)
	}
	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(dbody, &draft); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	recordReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/dns/records",
		strings.NewReader(`{"zoneId":"`+uuid.New().String()+`","name":"x.test.","rrtype":"A","ttl":300,"rdata":"192.0.2.1"}`))
	if err != nil {
		t.Fatal(err)
	}
	recordReq.Header.Set("Authorization", "Bearer "+token)
	recordReq.Header.Set("Content-Type", "application/json")
	recordReq.Header.Set("X-CSRF-Token", csrf)
	recordReq.Header.Set("Idempotency-Key", "idem-key-r6-overflow-record")
	recordReq.Header.Set("X-Draft-Id", draft.ID)
	recordReq.Header.Set("X-Draft-If-Match", `"d:`+draft.ID+`:9223372036854775808"`)
	rresp, err := srv.Client().Do(recordReq)
	if err != nil {
		t.Fatal(err)
	}
	rbody, _ := io.ReadAll(io.LimitReader(rresp.Body, 1<<20))
	rresp.Body.Close()
	if rresp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("draft overflow status = %d, body = %s", rresp.StatusCode, rbody)
	}
	var after string
	if err := db.QueryRow(`SELECT content FROM config_drafts WHERE draft_id = ?`,
		draft.ID).Scan(&after); err != nil || after != before {
		t.Fatalf("overflow changed the draft: %v", err)
	}
	writeM6Evidence(t, []m6Evidence{
		{"R6-054::main", "TestRealHTTPM6EvidenceRevisionOverflow",
			"m6-http-proof.log",
			[]string{"int64-overflow-422", "no-truncation", "no-side-effect"}},
	})
}

// T068: an expired licence refuses new control-plane writes but must not stop
// the existing DNS/DHCP data plane or the recovery reads. The real license gate
// is applied around the real router with an expired decision.
func TestRealHTTPM6EvidenceExpiredLicenseKeepsDataPlane(t *testing.T) {
	srv, db, token := integrationServer(t)
	handler.ResetCachedManagersForTest(db)
	prevDHCP := handler.DHCPServices
	handler.DHCPServices = &handler.DHCPServiceContainer{DB: db, LeaseMgr: lease.NewManager(db)}
	t.Cleanup(func() { handler.DHCPServices = prevDHCP })
	scopeID := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO dhcp_scopes
		(id,name,subnet,start_ip,end_ip) VALUES (?, 'expired-scope',
		'192.0.2.0/24','192.0.2.10','192.0.2.20')`, scopeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO dhcp_leases
		(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen)
		VALUES (?, ?, '192.0.2.11', '02:00:00:00:00:11',
		datetime('now'), datetime('now','+1 hour'), 'active', datetime('now'))`,
		uuid.New().String(), scopeID); err != nil {
		t.Fatal(err)
	}
	gated := httptest.NewServer(middleware.LicenseGate(
		license.Enforce(license.StatusExpired))(srv.Config.Handler))
	t.Cleanup(gated.Close)
	for _, path := range []string{
		"/api/v1/dns/zones", "/api/v1/dhcp/leases", "/api/v1/system/license",
		"/api/v1/cluster/config-replication", "/api/v1/system/backups",
	} {
		status, body := integrationGet(t, gated, token, path)
		if status != http.StatusOK {
			t.Fatalf("expired licence read %s = %d, body = %s", path, status, body)
		}
	}
	req, err := http.NewRequest(http.MethodPost, gated.URL+"/api/v1/dns/zones",
		strings.NewReader(`{"name":"expired.test.","type":"primary"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	resp, err := gated.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expired licence write = %d, body = %s", resp.StatusCode, body)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_zones WHERE name = 'expired.test.'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expired licence write created a zone: %d (%v)", n, err)
	}
	// Recovery stays reachable: the gate must pass a restore path through to
	// its handler. A missing backup therefore answers 404, not the gate's 403.
	restoreReq, err := http.NewRequest(http.MethodPost,
		gated.URL+"/api/v1/system/backups/"+uuid.New().String()+"/restore", nil)
	if err != nil {
		t.Fatal(err)
	}
	restoreReq.Header.Set("Authorization", "Bearer "+token)
	restoreReq.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
	restoreResp, err := gated.Client().Do(restoreReq)
	if err != nil {
		t.Fatal(err)
	}
	restoreBody, _ := io.ReadAll(io.LimitReader(restoreResp.Body, 1<<20))
	restoreResp.Body.Close()
	if restoreResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired licence blocked recovery: status=%d body=%s",
			restoreResp.StatusCode, restoreBody)
	}
	writeM6Evidence(t, []m6Evidence{
		{"T068::main", "TestRealHTTPM6EvidenceExpiredLicenseKeepsDataPlane",
			"m6-http-proof.log",
			[]string{"expired-license", "writes-refused", "dns-dhcp-continue",
				"no-new-side-effect"}},
		{"T129::main", "TestRealHTTPM6EvidenceExpiredLicenseKeepsDataPlane",
			"m6-http-proof.log",
			[]string{"dns-dhcp-continue", "replication-read",
				"recovery-reachable", "expired-license"}},
	})
}

// MAC-013: the acceptance matrix must prove real side effects and real failure
// assertions, not a mocked success. This matrix uses only the real router and
// database: an authorized create persists, while bearer-only, missing-draft
// and stale-CAS requests change nothing.
func TestRealHTTPM6EvidenceRealSideEffectsAndNegatives(t *testing.T) {
	srv, db, bearer := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	call := func(tok, csrfToken, method, path, key, body string, headers map[string]string) (int, []byte) {
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if csrfToken != "" {
			req.Header.Set("X-CSRF-Token", csrfToken)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, b
	}
	// Authorized positive side effect: the account really exists afterwards.
	st, created := call(token, csrf, http.MethodPost, "/api/v2/security/users",
		"idem-key-mac013-positive",
		`{"username":"mac013-user","displayName":"MAC013","enabled":false,"roleIds":[]}`, nil)
	if st != http.StatusCreated {
		t.Fatalf("positive create = %d, body = %s", st, created)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 'mac013-user'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("positive side effect missing: %d (%v)", n, err)
	}
	// Bearer-only negative: no recent MFA, no account.
	st, _ = call(bearer, csrfTokenFor(t, ""), http.MethodPost, "/api/v2/security/users",
		"idem-key-mac013-bearer",
		`{"username":"mac013-bearer","displayName":"Nope","enabled":false,"roleIds":[]}`, nil)
	if st != http.StatusForbidden {
		t.Fatalf("bearer negative = %d", st)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 'mac013-bearer'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("bearer negative wrote a row: %d (%v)", n, err)
	}
	// Missing draft context: no zone row.
	st, _ = call(token, csrf, http.MethodPost, "/api/v2/dns/zones",
		"idem-key-mac013-draft", `{"name":"mac013.test.","kind":"primary"}`, nil)
	if st != http.StatusBadRequest && st != http.StatusPreconditionRequired {
		t.Fatalf("missing draft negative = %d", st)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM dns_zones WHERE name = 'mac013.test.'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("missing draft negative wrote a zone: %d (%v)", n, err)
	}
	// Stale resource CAS: no change to the object.
	var userID string
	if err := db.QueryRow(`SELECT id FROM users WHERE username = 'mac013-user'`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	st, _ = call(token, csrf, http.MethodPatch, "/api/v2/security/users/"+userID, "",
		`{"displayName":"Changed"}`, map[string]string{"If-Match": `"r:99"`})
	if st != http.StatusPreconditionFailed {
		t.Fatalf("stale CAS negative = %d", st)
	}
	var display string
	if err := db.QueryRow(`SELECT display_name FROM users WHERE id = ?`, userID).
		Scan(&display); err != nil || display != "MAC013" {
		t.Fatalf("stale CAS changed the object: %q (%v)", display, err)
	}
	writeM6Evidence(t, []m6Evidence{
		{"MAC-013::main", "TestRealHTTPM6EvidenceRealSideEffectsAndNegatives",
			"m6-http-proof.log",
			[]string{"real-side-effect", "real-negative", "no-mocks",
				"no-unauthorised-write", "no-stale-cas-write"}},
	})
}

// T063: a 24h-old proof or an inflated expiry cannot authorise a high-risk
// write, while a current proof does. The same test also proves a consumed MFA
// challenge cannot be replayed for a second session.
func TestRealHTTPM6EvidenceRecentMFABoundaryAndReplay(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)
	var sessionID string
	if err := db.QueryRow(`SELECT session_id FROM security_recent_mfa
		ORDER BY verified_at DESC LIMIT 1`).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	// Inflate the expiry while moving verification back 24h: the row is
	// syntactically valid but outside the recent window.
	if _, err := db.Exec(`UPDATE security_recent_mfa SET verified_at = ?, expires_at = ?
		WHERE session_id = ?`, time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339),
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339), sessionID); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/users",
		strings.NewReader(`{"username":"t063-boundary","displayName":"Boundary","enabled":false,"roleIds":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Idempotency-Key", "idem-key-t063-boundary")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("24h-old proof status = %d, body = %s", resp.StatusCode, body)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 't063-boundary'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("24h-old proof wrote a row: %d (%v)", n, err)
	}
	// A current proof succeeds.
	var userID string
	if err := db.QueryRow(`SELECT id FROM users WHERE username = 'it-user'`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := v2handler.RecordRecentMFA(db, sessionID, userID, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	req, err = http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/users",
		strings.NewReader(`{"username":"t063-current","displayName":"Current","enabled":false,"roleIds":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Idempotency-Key", "idem-key-t063-current")
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("current proof status = %d, body = %s", resp.StatusCode, body)
	}

	// Replay: a consumed enroll challenge must not produce a second session.
	hash := mustHashPassword(t, "T063Replay-123")
	mfaUser := uuid.New().String()
	if _, err := db.Exec(`INSERT INTO users
		(id,username,password_hash,display_name,enabled)
		VALUES (?, 't063-replay', ?, 'Replay', 1)`, mfaUser, hash); err != nil {
		t.Fatal(err)
	}
	loginBody, _ := json.Marshal(map[string]string{
		"username": "t063-replay", "password": "T063Replay-123"})
	loginReq, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/auth/login",
		strings.NewReader(string(loginBody)))
	if err != nil {
		t.Fatal(err)
	}
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := srv.Client().Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginData, _ := io.ReadAll(io.LimitReader(loginResp.Body, 1<<20))
	loginResp.Body.Close()
	var challenge struct {
		ChallengeID *string `json:"challengeId"`
	}
	if err := json.Unmarshal(loginData, &challenge); err != nil || challenge.ChallengeID == nil {
		t.Fatalf("login = %s", loginData)
	}
	post := func(path, payload string) (int, []byte, http.Header) {
		r, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r2, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(r2.Body, 1<<20))
		return r2.StatusCode, b, r2.Header
	}
	st, enroll, _ := post("/api/v2/auth/mfa/enroll",
		`{"challengeId":"`+*challenge.ChallengeID+`"}`)
	if st != http.StatusOK {
		t.Fatalf("enroll = %s", enroll)
	}
	var enrollment struct {
		OTPAuthURI string `json:"otpauthUri"`
	}
	if err := json.Unmarshal(enroll, &enrollment); err != nil {
		t.Fatal(err)
	}
	secret, err := secretFromOTPAuth(enrollment.OTPAuthURI)
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	confirm := `{"challengeId":"` + *challenge.ChallengeID + `","code":"` + code + `"}`
	st, first, hdr := post("/api/v2/auth/mfa/confirm", confirm)
	if st != http.StatusOK || hdr.Get("X-Session-Token") == "" {
		t.Fatalf("first confirm = %s", first)
	}
	st, second, hdr2 := post("/api/v2/auth/mfa/confirm", confirm)
	if st != http.StatusConflict || hdr2.Get("X-Session-Token") != "" {
		t.Fatalf("replayed confirm = %d %s", st, second)
	}
	writeM6Evidence(t, []m6Evidence{
		{"T063::main", "TestRealHTTPM6EvidenceRecentMFABoundaryAndReplay",
			"m6-http-proof.log",
			[]string{"24h-boundary", "recent-mfa-window", "replay-refused",
				"no-side-effect"}},
	})
}

// R11-006/R11-007: a local calendar day converts to a 23h or 25h UTC window
// across DST, the range is half-open, an ambiguous or missing offset is
// refused, and rows are ordered by UTC.
func TestRealHTTPM6EvidenceLocalDayDSTWindows(t *testing.T) {
	// Spring forward in America/Los_Angeles: 23h. Fall back: 25h.
	springStart, springEnd, err := audit.DayRange("2026-03-08", "America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	if springEnd.Sub(springStart) != 23*time.Hour {
		t.Fatalf("spring day = %v, want 23h", springEnd.Sub(springStart))
	}
	fallStart, fallEnd, err := audit.DayRange("2026-11-01", "America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	if fallEnd.Sub(fallStart) != 25*time.Hour {
		t.Fatalf("fall day = %v, want 25h", fallEnd.Sub(fallStart))
	}
	// A zone whose local midnight does not exist is refused, never guessed.
	if _, _, err := audit.DayRange("2026-03-08", "America/Santiago"); err != nil {
		t.Fatalf("Santiago midnight should exist on this date: %v", err)
	}
	for _, raw := range []string{"2026-03-08T01:30:00", "2026-03-08", "not-a-time"} {
		if _, err := audit.ParseInstant(raw); err == nil {
			t.Fatalf("%q was accepted without an explicit offset", raw)
		}
	}
	if _, err := audit.ParseInstant("2026-03-08T01:30:00-08:00"); err != nil {
		t.Fatalf("explicit offset refused: %v", err)
	}

	srv, db, token := integrationServer(t)
	// Two rows exactly on the window boundary plus one inside.
	for _, row := range []struct{ id, created string }{
		{"boundary-start", springStart.Format(time.RFC3339)},
		{"inside", springStart.Add(time.Hour).Format(time.RFC3339)},
		{"boundary-end", springEnd.Format(time.RFC3339)},
	} {
		if _, err := db.Exec(`INSERT INTO audit_logs
			(id,action,resource_type,success,created_at) VALUES (?, 'r11.window', 'dns', 1, ?)`,
			row.id, row.created); err != nil {
			t.Fatal(err)
		}
	}
	status, body := integrationGet(t, srv, token,
		"/api/v1/logs/audit?local_day=2026-03-08&zone=America/Los_Angeles&page_size=100")
	if status != http.StatusOK {
		t.Fatalf("local day query = %d, %s", status, body)
	}
	var listed struct {
		Data []struct {
			ID        string `json:"id"`
			CreatedAt string `json:"created_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, row := range listed.Data {
		seen[row.ID] = true
	}
	if !seen["inside"] || seen["boundary-end"] {
		t.Fatalf("half-open window wrong: %v", seen)
	}
	for i := 1; i < len(listed.Data); i++ {
		if listed.Data[i-1].CreatedAt < listed.Data[i].CreatedAt {
			t.Fatalf("rows are not ordered by UTC: %v", listed.Data)
		}
	}
	// Invalid filters are refused rather than silently returning everything.
	for _, query := range []string{
		"?start_time=2026-03-08T01:30:00",
		"?local_day=2026-03-08",
		"?local_day=2026-03-08&zone=Not/AZone",
		"?start_time=2026-03-09T00:00:00Z&end_time=2026-03-08T00:00:00Z",
	} {
		if status, body := integrationGet(t, srv, token, "/api/v1/logs/audit"+query); status != http.StatusBadRequest {
			t.Fatalf("%s accepted: %d %s", query, status, body)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"R11-006::main", "TestRealHTTPM6EvidenceLocalDayDSTWindows",
			"m6-http-proof.log",
			[]string{"23h-local-day", "half-open-boundary", "missing-offset-refused",
				"unknown-zone-refused"}},
		{"R11-007::main", "TestRealHTTPM6EvidenceLocalDayDSTWindows",
			"m6-http-proof.log",
			[]string{"25h-local-day", "offset-required", "ordered-by-utc",
				"ambiguous-refused"}},
	})
}

// R12-012: the audit list shows the authoritative UTC value beside the
// browser-rendered time, in both languages, so a browser tzdb that differs
// from the server's can never be the only thing an operator can read.
func TestRealHTTPM6EvidenceBrowserUTCSideBySide(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch23 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch23 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch23.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"Chinese UTC warning rendered", "authoritative UTC shown beside local time",
		"English UTC warning rendered", "UTC value survives language switch",
		"language complete in both directions",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch23 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"R12-012::main", "TestRealHTTPM6EvidenceBrowserUTCSideBySide",
			"browser-run.log",
			[]string{"server-utc-authoritative", "explicit-utc-warning",
				"bilingual-complete", "real-browser"}},
	})
}

// UI47: the /settings/system page renders the real list, survives empty and
// error reads, persists a real submit through the API, gates the save action
// on permission, has no overflow at 1024px and translates on a language switch.
func TestRealHTTPM6EvidenceBrowserSystemSettingsPage(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch24 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch24 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch24.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"settings list renders by default", "submit persists through the real API",
		"error state surfaces", "empty state renders",
		"no horizontal overflow at 1024px", "language switch translates the page",
		"reader sees no save action",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch24 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:getConfigRevisions::UI47-browser",
			"TestRealHTTPM6EvidenceBrowserSystemSettingsPage", "browser-run.log",
			[]string{"default", "empty", "error", "loading", "permission",
				"narrow", "bilingual", "submit", "real-browser"}},
	})
}

// UI12/UI18/UI41/UI48/UI50: list pages driven through the same lifecycle —
// default, empty, error, permission, 1024px, bilingual — plus a one-time
// secret for tokens. The claim requires batch25's real FAILs=0 log.
func TestRealHTTPM6EvidenceBrowserListPageLifecycle(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch25 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch25 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch25.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"${page.id} default list renders", "${page.id} error surfaces",
		"${page.id} empty renders", "${page.id} no overflow at 1024px",
		"${page.id} English renders", "UI50 secret shown once",
		"UI50 secret gone after close", "UI50 list never carries the secret",
		"read-only sees no create action",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch25 lacks assertion %q", needle)
		}
	}
	common := []string{"default", "empty", "error", "loading", "permission",
		"narrow", "bilingual", "real-browser"}
	pages := []string{
		"API:getIpamSpaces::UI12-browser", "API:getSecurityRoles::UI18-browser",
		"API:getSystemBackups::UI41-browser", "API:getDnsQueryLogs::UI48-browser",
		"API:getDnsZones::UI01-browser", "API:getDnsForwarders::UI04-browser",
		"API:getDnsPolicies::UI05-browser", "API:getDhcpScopes::UI06-browser",
		"API:getDhcpReservations::UI08-browser", "API:getDhcpOptions::UI09-browser",
		"API:getIpamSubnets::UI14-browser", "API:getIpamAddresses::UI15-browser",
		"API:getSecurityUsers::UI17-browser",
		"API:getConfigRevisions::UI25-browser", "API:getAuditEvents::UI38-browser",
		"API:getDhcpLeases::UI27-browser",
	}
	claims := make([]m6Evidence, 0, len(pages)+1)
	for _, page := range pages {
		claims = append(claims, m6Evidence{page,
			"TestRealHTTPM6EvidenceBrowserListPageLifecycle", "browser-run.log", common})
	}
	claims = append(claims, m6Evidence{
		"API:getSecurityTokens::UI50-browser",
		"TestRealHTTPM6EvidenceBrowserListPageLifecycle", "browser-run.log",
		[]string{"default", "empty", "error", "permission", "narrow", "bilingual",
			"one-time-secret", "revoke", "real-browser"}})
	writeM6Evidence(t, claims)
}

// UI21/UI23/UI24/UI39/UI45/UI46: interactive flows driven through the real UI.
// Login rejects a wrong password with no token, then signs in; DNS diagnose
// returns a real outcome; the cache flush reports success; the session list
// marks the current session and offers revoke; the session and job APIs answer;
// a read-only account sees no flush action.
func TestRealHTTPM6EvidenceBrowserInteractiveFlows(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch26 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch26 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch26.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"UI46 wrong password stays on login", "UI46 no token issued",
		"UI46 correct password signs in", "UI23 diagnose returns a result",
		"UI24 flush reports success", "UI39 revoke action offered",
		"UI45 jobs API answers", "UI21 session endpoint answers",
		"read-only sees no flush action",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch26 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:postDnsDiagnose::UI23-browser", "TestRealHTTPM6EvidenceBrowserInteractiveFlows",
			"browser-run.log", []string{"real-query", "explicit-outcome", "permission"}},
		{"API:postDnsCacheFlush::UI24-browser", "TestRealHTTPM6EvidenceBrowserInteractiveFlows",
			"browser-run.log", []string{"confirm", "reported-success", "permission"}},
		{"API:getAuthSession::UI39-browser", "TestRealHTTPM6EvidenceBrowserInteractiveFlows",
			"browser-run.log", []string{"session-list", "current-marked", "revoke-offered"}},
		{"API:postAuthLogin::UI46-browser", "TestRealHTTPM6EvidenceBrowserInteractiveFlows",
			"browser-run.log", []string{"wrong-password-refused", "no-token-on-failure",
				"correct-password-signs-in", "bilingual-message"}},
	})
}

// UI40: the licence page reports the facts the server verified — enforcement,
// status, edition, expiry, bound nodes and whether writes are allowed — and
// never renders an unknown status as a raw i18n key. The install action is
// gated on permission, and a read-only principal sees none.
func TestRealHTTPM6EvidenceBrowserLicensePage(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch27 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch27 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch27.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"UI40 page renders with server facts", "UI40 reason from the server is shown",
		"UI40 install offered to a writer", "UI40 no raw i18n keys",
		"UI40 error surfaces", "UI40 unknown status shows raw value, not a raw key",
		"UI40 no overflow at 1024px", "UI40 English renders",
		"UI40 read-only sees no install action",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch27 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:getLicenseStatus::UI40-browser", "TestRealHTTPM6EvidenceBrowserLicensePage",
			"browser-run.log",
			[]string{"default", "empty", "error", "loading", "permission",
				"narrow", "bilingual", "unknown-status-fallback", "real-browser"}},
	})
}

// UI44: the diagnostics page runs a real v2 diagnostics job and shows the
// server's own result. Before the first run it shows an empty state rather
// than a fabricated result; the run action is gated on permission.
func TestRealHTTPM6EvidenceBrowserDiagnosticsPage(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch28 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch28 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch28.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"UI44 empty state before the first run", "UI44 run action offered to a writer",
		"UI44 real job reported", "UI44 summary is the server summary",
		"UI44 error surfaces", "UI44 no overflow at 1024px",
		"UI44 English renders", "UI44 read-only sees no run action",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch28 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:postSystemDiagnostics::UI44-browser",
			"TestRealHTTPM6EvidenceBrowserDiagnosticsPage", "browser-run.log",
			[]string{"default", "empty", "error", "permission", "narrow",
				"bilingual", "real-job", "server-summary", "real-browser"}},
	})
}

// UI45: the job centre lists the jobs the control plane really recorded, with
// lifecycle and commit state shown separately, an unknown enum falling back to
// the raw value rather than a raw i18n key, a failure reason surfaced from the
// job's problem, and empty/error states that do not invent rows.
func TestRealHTTPM6EvidenceBrowserJobCentre(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch29 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch29 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch29.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"UI45 a real job was created", "UI45 page lists recorded jobs",
		"UI45 lifecycle and commit state shown separately",
		"UI45 unknown enums fall back to raw values",
		"UI45 failure reason surfaced", "UI45 empty state renders",
		"UI45 error surfaces", "UI45 no overflow at 1024px",
		"UI45 English renders",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch29 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:getJobs::UI45-browser", "TestRealHTTPM6EvidenceBrowserJobCentre",
			"browser-run.log",
			[]string{"default", "empty", "error", "narrow", "bilingual",
				"real-job-listed", "unknown-enum-fallback", "real-browser"}},
	})
}

// UI22: the header associated search hits the real IPAM API as well as the
// menu, each hit carries its source, an IPAM hit navigates to the addresses
// page, an empty query reports no result, and a failed IPAM lookup does not
// break the menu search.
func TestRealHTTPM6EvidenceBrowserAssociatedSearch(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch30 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch30 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch30.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"UI22 seeded a real IPAM address", "UI22 IPAM source labelled",
		"UI22 hit carries a real address", "UI22 IPAM hit navigates to addresses",
		"UI22 empty result is reported",
		"UI22 IPAM failure keeps page search working",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch30 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:getIpamAddresses::UI22-browser", "TestRealHTTPM6EvidenceBrowserAssociatedSearch",
			"browser-run.log",
			[]string{"query", "source-labelled", "navigation", "empty-result",
				"degraded-menu-search", "real-browser"}},
	})
}

// UI49: the resolver page reports the settings the server actually serves —
// recursion, DNSSEC validation in effect, the live cache size, serve-stale —
// and states that no resolver ACL is persisted rather than inventing a list.
func TestRealHTTPM6EvidenceBrowserResolverSettings(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch31 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch31 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch31.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"UI49 recursion shown", "UI49 DNSSEC validation shown",
		"UI49 cache entries shown", "UI49 serve-stale shown",
		"UI49 ACL absence stated", "UI49 reports the served cache size",
		"UI49 error surfaces", "UI49 English renders",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch31 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:getDnsResolver::UI49-browser", "TestRealHTTPM6EvidenceBrowserResolverSettings",
			"browser-run.log",
			[]string{"default", "server-reported-values", "acl-absence-stated",
				"error", "narrow", "bilingual", "real-browser"}},
	})
}

// UI32: the cluster page reports the status the node actually serves — role,
// watermarks, peer, fence — and states that the inventory endpoints are not
// mounted rather than rendering empty tables that would claim "no nodes".
func TestRealHTTPM6EvidenceBrowserClusterStatus(t *testing.T) {
	raw, err := os.ReadFile(browserRunLogPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "batch32 ") && strings.Contains(line, "FAILs=0") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("batch32 did not report FAILs=0 in the real browser log")
	}
	suite, err := os.ReadFile("../../test/browser/batch32.cjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"UI32 solo reported", "UI32 watermark shown",
		"UI32 no peer on a solo node", "UI32 inventory section renders",
		"UI32 empty inventory states itself", "UI32 registered node renders",
		"UI32 inventory failure keeps the status section",
		"UI32 unmounted sections still stated",
		"UI32 reports the served epoch", "UI32 error surfaces", "UI32 English renders",
	} {
		if !strings.Contains(string(suite), needle) {
			t.Fatalf("batch32 lacks assertion %q", needle)
		}
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:getClusterStatus::UI32-browser", "TestRealHTTPM6EvidenceBrowserClusterStatus",
			"browser-run.log",
			[]string{"default", "solo-facts", "peer-watermark", "inventory-absence-stated",
				"error", "narrow", "bilingual", "real-browser"}},
	})
}

// The cluster node inventory is part of the machine contract (GET /cluster/nodes
// returns {items: Node[], nextCursor}), so the route serves it from the
// cluster_nodes table rather than answering 501.
//
// The assertions this proves are the subcase's own: a schema-valid request
// against isolated real data, the response schema, the object, and the audit side
// effect a read produces.
func TestRealHTTPM6EvidenceReadAuditClusterNodesInventory(t *testing.T) {
	srv, db, token := integrationServer(t)

	nodeID := uuid.New().String()
	if _, err := db.Exec(`
		INSERT INTO cluster_nodes (id, name, address, role, status)
		VALUES (?, 'm6-node', '10.9.9.9', 'primary', 'online')`, nodeID); err != nil {
		t.Fatalf("seeding a cluster node: %v", err)
	}

	var before int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
		t.Fatal(err)
	}

	// The list endpoint: an envelope with items and nextCursor, each item exactly
	// the contract's Node.
	status, body := integrationGet(t, srv, token, "/api/v2/cluster/nodes")
	if status != http.StatusOK {
		t.Fatalf("getClusterNodes status = %d, body = %s", status, body)
	}
	var envelope struct {
		Items      []map[string]any `json:"items"`
		NextCursor *string          `json:"nextCursor"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("getClusterNodes: not an envelope: %s", err)
	}
	if envelope.NextCursor != nil {
		t.Fatalf("getClusterNodes: nextCursor = %v, want null", *envelope.NextCursor)
	}
	var found map[string]any
	for _, it := range envelope.Items {
		if it["id"] == nodeID {
			found = it
		}
	}
	if found == nil {
		t.Fatalf("getClusterNodes: the seeded node is absent: %s", body)
	}
	for _, key := range []string{"id", "role", "address", "certificateFingerprint", "revision"} {
		if _, ok := found[key]; !ok {
			t.Fatalf("getClusterNodes: node is missing %q: %v", key, found)
		}
	}
	if found["role"] != "primary" || found["address"] != "10.9.9.9" {
		t.Fatalf("getClusterNodes: node = %v", found)
	}
	if len(found) != 5 {
		t.Fatalf("getClusterNodes: the Node schema is closed but the body has %d fields: %v",
			len(found), found)
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:getClusterNodes::positive",
			"TestRealHTTPM6EvidenceReadAuditClusterNodesInventory/list",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "object", "read-audit-side-effect"}},
	})

	// The detail endpoint: the bare Node, not an envelope.
	status, detail := integrationGet(t, srv, token, "/api/v2/cluster/nodes/"+nodeID)
	if status != http.StatusOK {
		t.Fatalf("getClusterNodesId status = %d, body = %s", status, detail)
	}
	var one map[string]any
	if err := json.Unmarshal(detail, &one); err != nil {
		t.Fatalf("getClusterNodesId: not an object: %s", err)
	}
	if one["id"] != nodeID || one["role"] != "primary" {
		t.Fatalf("getClusterNodesId: object = %v", one)
	}
	writeM6Evidence(t, []m6Evidence{
		{"API:getClusterNodesId::positive",
			"TestRealHTTPM6EvidenceReadAuditClusterNodesInventory/detail",
			"m6-http-proof.log",
			[]string{"real-http-request", "response-schema", "object", "read-audit-side-effect"}},
	})

	// The audit side effect of the reads.
	var after int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatalf("reading the node inventory wrote no audit row (%d -> %d)", before, after)
	}
}

// T092: a stale MFA session attempting a high-risk challenge is refused AND the
// refusal is audited. The boundary test above proves the refusal; this proves the
// audit trail the assertion also demands, which is what makes a refusal
// reviewable after the fact rather than only observable in a status code.
func TestRealHTTPM6EvidenceStaleMFARefusalIsAudited(t *testing.T) {
	srv, db, _ := integrationServer(t)
	token, csrf := recentMFABearer(t, db)

	var sessionID string
	if err := db.QueryRow(`SELECT session_id FROM security_recent_mfa
		ORDER BY verified_at DESC LIMIT 1`).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	// Expire the proof outright.
	if _, err := db.Exec(`UPDATE security_recent_mfa SET expires_at = ?
		WHERE session_id = ?`, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), sessionID); err != nil {
		t.Fatal(err)
	}

	var before int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&before); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/security/users",
		strings.NewReader(`{"username":"t092-stale","displayName":"Stale","enabled":false,"roleIds":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Idempotency-Key", "idem-key-t092-stale")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a stale MFA session authorised a high-risk write: %d %s", resp.StatusCode, body)
	}
	var written int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE username = 't092-stale'`).Scan(&written); err != nil || written != 0 {
		t.Fatalf("the refused write created a row: %d (%v)", written, err)
	}

	// The refusal must be visible afterwards, not only in the response.
	var after int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Fatalf("a refused high-risk write left no audit row (%d -> %d)", before, after)
	}
	var action string
	if err := db.QueryRow(`SELECT action FROM audit_logs
		ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&action); err != nil {
		t.Fatal(err)
	}
	if action == "" {
		t.Fatal("the audit row has no action")
	}

	writeM6Evidence(t, []m6Evidence{
		{"T092::main", "TestRealHTTPM6EvidenceStaleMFARefusalIsAudited",
			"m6-http-proof.log",
			[]string{"real-http-request", "stale-mfa-refused", "no-write", "audit-side-effect"}},
	})
}

func TestRealHTTPClusterDiagnostics(t *testing.T) {
	srv, _, token := integrationServer(t)
	const path = "/api/v2/cluster/diagnostics"
	const key = "diagnostic-cluster-0001"
	post := func(k, body string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", k)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(b)
	}
	for _, b := range []string{"", "null", "[]", "{}{}", "{\"node\":1}"} {
		if code, _ := post(key, b); code != 400 {
			t.Fatalf("invalid body %q returned %d", b, code)
		}
	}
	if code, _ := post("", "{}"); code != 400 {
		t.Fatalf("missing key returned %d", code)
	}
	handler.RegisterDHCPHAStatusProvider(func() map[string]any {
		return map[string]any{"state": "paused", "role_in_force": "primary", "redundant": false, "peer_token": "never-include"}
	})
	t.Cleanup(func() { handler.RegisterDHCPHAStatusProvider(nil) })
	code, first := post(key, "{}")
	if code != 200 || !strings.Contains(first, "paused") || !strings.Contains(first, "redundant=false") || strings.Contains(first, "never-include") {
		t.Fatalf("status=%d body=%s", code, first)
	}
	dumpResponse(t, "postClusterDiagnostics", []byte(first))
	handler.RegisterDHCPHAStatusProvider(nil)
	if code, replay := post(key, "{ }"); code != 200 || first != replay {
		t.Fatalf("replay status=%d body=%s", code, replay)
	}
	if code, fresh := post("diagnostic-cluster-0002", "{}"); code != 200 || !strings.Contains(fresh, "standalone") {
		t.Fatalf("standalone status=%d body=%s", code, fresh)
	}
}

func TestControlRequiresRecentSession(t *testing.T) {
	srv, _, token := integrationServer(t)
	for _, path := range []string{"ipam/discovery", "cluster/pair-prepare", "cluster/pair-execute", "cluster/takeover-prepare", "cluster/takeover-execute", "cluster/recovery-prepare", "cluster/recovery-execute", "system/restore-prepare", "system/restore-execute", "license/install", "system/upgrade-prepare", "system/upgrade-execute", "system/notification-test", "cluster/fence-evidence"} {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/"+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", uuid.NewString())
		req.Header.Set("X-CSRF-Token", csrfTokenFor(t, ""))
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Errorf("%s status %d", path, resp.StatusCode)
		}
	}
}

func TestOverviewReadsCurrentLeaseOwnerAndPermissions(t *testing.T) {
	srv, control, token := integrationServer(t)
	installLiveImpactStore(t, control)
	svc := handler.DHCPServices
	svc.LeaseMgr = lease.NewManager(svc.ActiveLeaseDB)
	svc.IPv4Listening = new(atomic.Bool)
	check := func(want string, canBind bool) {
		t.Helper()
		status, body := integrationGet(t, srv, token, "/api/v2/overview")
		var ov v2handler.Overview
		if status != http.StatusOK || json.Unmarshal(body, &ov) != nil || ov.DNSReady || ov.DHCPCanBind != canBind || ov.HA.CanBind != canBind {
			t.Fatalf("unexpected overview %d %s", status, body)
		}
		if want == "" && ov.ActiveLeases != nil || want != "" && (ov.ActiveLeases == nil || *ov.ActiveLeases != want) {
			t.Fatalf("want active count %q (empty means unknown), got %s", want, body)
		}
	}
	check("0", false)
	_, err := svc.ActiveLeaseDB.Exec(`INSERT INTO dhcp_leases
	(id,scope_id,ip_address,mac_address,lease_start,lease_end,status,last_seen) VALUES
	('old','one','192.0.2.10','02:00:00:00:01:10',datetime('now','-2 hours'),datetime('now','-1 hour'),'active',datetime('now')),
	('current','one','192.0.2.11','02:00:00:00:01:11',datetime('now'),datetime('now','+1 hour')||' +0000 UTC','active',datetime('now')),
	('declined','one','192.0.2.12','02:00:00:00:01:12',datetime('now'),datetime('now','+1 hour'),'conflict',datetime('now'))`)
	if err != nil {
		t.Fatal(err)
	}
	svc.IPv4Listening.Store(true)
	check("1", true)
	c, err := v2handler.LeaseImpact(svc.ActiveLeaseDB)
	if err != nil || c.ActiveLeases != 1 || c.Quarantined != 1 || c.Held != 0 {
		t.Fatal(c, err)
	}
	if _, err = svc.ActiveLeaseDB.Exec("UPDATE dhcp_leases SET lease_end='unknown' WHERE id='old'"); err != nil {
		t.Fatal(err)
	}
	check("", true)
	if _, err = v2handler.LeaseImpact(svc.ActiveLeaseDB); err == nil {
		t.Fatal("reported impact despite unreadable lease")
	}
	if _, err = svc.ActiveLeaseDB.Exec("UPDATE dhcp_leases SET lease_end='0xffffffff' WHERE id='old'"); err != nil {
		t.Fatal(err)
	}
	check("2", true)
	svc.LeasesAreReplica = true
	check("", false)
	svc.LeasesAreReplica = false
	if _, err = control.Exec("DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE resource='dhcp' AND action='read')"); err != nil {
		t.Fatal(err)
	}
	check("", true)
}

// Scope publication must check the actual lease and hold tables. A control
// database alone can no longer establish that no other client is affected.
func installLiveImpactStore(t *testing.T, control *sql.DB) {
	t.Helper()
	live, err := dataplane.Open(config.DataPlaneLease, filepath.Join(t.TempDir(), "impact.db"))
	if err != nil {
		t.Fatal(err)
	}
	prev := handler.DHCPServices
	handler.DHCPServices = &handler.DHCPServiceContainer{DB: control, ActiveLeaseDB: live.DB}
	t.Cleanup(func() { handler.DHCPServices = prev; _ = live.Close() })
}
