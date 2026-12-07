package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jincaiw/GoDDI/internal/clustercoord"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
	"github.com/jincaiw/GoDDI/internal/license"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// The licence gate and the coordinator are separate features that ship together.
// They must compose correctly: an expired licence stops configuration writes, but
// it must NOT stop the coordinator's peer endpoints, which live outside /api/v1.
// If it did, an expired licence would also break cluster coordination and, through
// it, the DHCP data plane -- the exact outage the licence policy exists to avoid.
func TestExpiredLicenceStopsWritesButNotCoordination(t *testing.T) {
	dir := t.TempDir()
	dbh, err := database.New(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(dir, "compose.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbh.Close() })
	if err := dbh.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	if err := rbac.NewRBACManager(dbh.DB).InitializePredefinedData(); err != nil {
		t.Fatal(err)
	}

	// An expired licence on disk.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body, err := license.Sign(priv, license.Claims{
		LicenseID: "lic-x", Customer: "Example", Product: license.Product,
		IssuedAt:  time.Now().AddDate(-2, 0, 0).UTC().Format(time.RFC3339),
		ExpiresAt: time.Now().AddDate(-1, 0, 0).UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	licFile := filepath.Join(dir, "license.json")
	if err := os.WriteFile(licFile, body, 0o600); err != nil {
		t.Fatal(err)
	}

	coord, err := clustercoord.New(clustercoord.Config{
		NodeID:          "a",
		Members:         []clustercoord.Member{{ID: "a"}, {ID: "b"}, {ID: "c", Witness: true}},
		ElectionTimeout: time.Second, HeartbeatInterval: 100 * time.Millisecond,
	}, clustercoord.NewMemStore())
	if err != nil {
		t.Fatal(err)
	}
	SetClusterCoordinator(coord)
	t.Cleanup(func() { SetClusterCoordinator(nil) })

	cfg := &config.Config{}
	cfg.Security.JWTSecret = "composition-test-secret-0123456789"
	cfg.Security.LoginRateLimit = 1000
	cfg.Security.LoginRateWindow = 60
	cfg.License.PublicKey = base64.StdEncoding.EncodeToString(pub)
	cfg.License.File = licFile
	cfg.ClusterCoord.Enabled = true
	cfg.ClusterCoord.NodeID = "a"
	cfg.ClusterCoord.Members = "a,b,c:witness"
	cfg.ClusterCoord.PeerToken = "peer-token-0123456789"

	srv := httptest.NewServer(NewRouter(cfg, dbh))
	defer srv.Close()

	// A configuration write is refused by the expired licence (403, before auth).
	resp, err := http.Post(srv.URL+"/api/v1/dhcp/scopes", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("config write under an expired licence = %d, want 403", resp.StatusCode)
	}

	// The coordinator peer endpoint still works: it is outside /api/v1, so the
	// licence gate never sees it. A valid peer token gets a vote answer.
	vote := func(token string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/internal/cluster/coord/vote",
			strings.NewReader(`{"term":1,"candidate":"b"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(clustercoord.TokenHeader, token)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		return r.StatusCode
	}
	if code := vote("peer-token-0123456789"); code != http.StatusOK {
		t.Fatalf("coordinator vote under an expired licence = %d, want 200 (coordination must not be licence-gated)", code)
	}
	// And it is still protected by the peer token.
	if code := vote("wrong-token"); code != http.StatusUnauthorized {
		t.Fatalf("coordinator vote with a bad token = %d, want 401", code)
	}
}
