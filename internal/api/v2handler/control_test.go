package v2handler_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2handler"
	"github.com/jincaiw/GoDDI/internal/license"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

func TestControlOperations(t *testing.T) {
	t.Setenv("GODDI_HOST_CONTROL", "")
	db := newControlServices(t)
	setSystemDB(t, db)
	user := uuid.NewString()
	call := func(path, fields, key, body string, want int) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/v2/"+path, strings.NewReader(body))
		r = r.WithContext(rbac.WithSessionID(rbac.WithUserID(r.Context(), user), "session"))
		r.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		v2handler.ControlOperation(path, fields, false, nil)(rec, r)
		if rec.Code != want {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	space := seedSpace(t, db)
	if _, err := db.Exec(`INSERT INTO ipam_subnets(id,space_id,name,cidr,kind) VALUES(?,?,'s','192.0.2.0/24','SUBNET')`, uuid.NewString(), space); err != nil {
		t.Fatal(err)
	}
	key := uuid.NewString()
	body := fmt.Sprintf(`{"spaceId":"%s","cidr":"192.0.2.0/24"}`, space)
	a := call("ipam/discovery", "spaceId cidr", key, body, 202)
	if a != call("ipam/discovery", "spaceId cidr", key, body, 202) || !strings.Contains(a, "Passive inventory") {
		t.Fatal(a)
	}
	call("ipam/discovery", "spaceId cidr", key, strings.Replace(body, ".0/24", ".1/24", 1), 409)
	call("ipam/discovery", "spaceId cidr", uuid.NewString(), strings.Replace(body, ".0/24", ".1/24", 1), 400)
	call("license/install", "signedLicense", uuid.NewString(), `{"signedLicense":"a","signedLicense":"b"}`, 400)
	for _, op := range []string{"takeover", "recovery"} {
		got := call("cluster/"+op+"-prepare", "expectedEpoch reason", uuid.NewString(), `{"expectedEpoch":"1","reason":"test"}`, 200)
		if !strings.Contains(got, `"blocked":true`) {
			t.Fatal(got)
		}
	}
	node, artifact := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`INSERT INTO cluster_nodes(id,name,address,role,status) VALUES(?,'secondary','192.0.2.1','standby','offline')`, node); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO system_artifacts(id,kind,sha256,size_bytes,content,owner_id,state) VALUES(?,'fence_evidence',?,1,?,?,'sealed')`, artifact, fmt.Sprintf("%x", sha256.Sum256([]byte("x"))), []byte("x"), user); err != nil {
		t.Fatal(err)
	}
	evidence := fmt.Sprintf(`{"expectedEpoch":"1","nodeId":"%s","kind":"authenticated_bmc","artifactRef":"%s"}`, node, artifact)
	got := call("cluster/fence-evidence", "expectedEpoch nodeId kind artifactRef", uuid.NewString(), evidence, 201)
	if !strings.Contains(got, `"status":"pending"`) {
		t.Fatal(got)
	}
	call("cluster/fence-evidence", "expectedEpoch nodeId kind artifactRef", uuid.NewString(), evidence, 409)
	call("cluster/pair-execute", "challengeId proof", uuid.NewString(), fmt.Sprintf(`{"challengeId":"%s","proof":"invalid"}`, uuid.NewString()), 409)
}

func TestControlConcurrentRenewal(t *testing.T) {
	db := newControlServices(t)
	setSystemDB(t, db)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "license.json")
	handler.InitLicenseService(&handler.LicenseService{File: file, PublicKey: pub})
	t.Cleanup(func() { handler.InitLicenseService(nil) })
	now := time.Now().UTC()
	doc, err := license.Sign(priv, license.Claims{LicenseID: "renewal", Customer: "Example", Product: license.Product, Edition: "enterprise", IssuedAt: now.Add(-time.Hour).Format(time.RFC3339), ExpiresAt: now.Add(time.Hour).Format(time.RFC3339), Nodes: 3})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"signedLicense": string(doc)})
	key := uuid.NewString()
	send := func() int {
		r := httptest.NewRequest("POST", "/api/v2/license/install", strings.NewReader(string(body)))
		r = r.WithContext(rbac.WithSessionID(rbac.WithUserID(r.Context(), "owner"), "session"))
		r.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		v2handler.ControlOperation("license/install", "signedLicense", false, nil)(rec, r)
		return rec.Code
	}
	codes := make(chan int, 12)
	for range cap(codes) {
		go func() { codes <- send() }()
	}
	for range cap(codes) {
		if code := <-codes; code != 202 && code != 409 {
			t.Errorf("status %d", code)
		}
	}
	if send() != 202 {
		t.Fatal("no receipt")
	}
	got, e := os.ReadFile(file)
	if e != nil || string(got) != string(doc) {
		t.Fatal("renewal missing")
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM v2_jobs WHERE request_id=?", key).Scan(&count); err != nil || count != 1 {
		t.Fatalf("jobs %d: %v", count, err)
	}
}
