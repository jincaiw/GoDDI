package v2handler

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/backup"
	"github.com/jincaiw/GoDDI/internal/config"
	"github.com/jincaiw/GoDDI/internal/database"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// Tests control-plane sequencing only. Receipts are simulated, never a
// substitute for a host deployment or proof of delivery, isolation or restore.
func TestControlChallengeBinding(t *testing.T) {
	dir := t.TempDir()
	databaseHandle, err := database.New(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(dir, "control.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer databaseHandle.Close()
	if err := databaseHandle.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}
	db := databaseHandle.DB
	prev := handler.SystemServices
	handler.SystemServices = &handler.SystemServiceContainer{DB: db, BackupMgr: backup.NewManager(db, dir, "test")}
	defer func() { handler.SystemServices = prev }()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(q, args...); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.Mkdir(filepath.Join(dir, "backups"), 0700); e != nil {
		t.Fatal(e)
	}
	file := filepath.Join(dir, "backups", "example")
	content := []byte("example")
	if e := os.WriteFile(file, content, 0600); e != nil {
		t.Fatal(e)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	id := uuid.NewString()
	exec("INSERT INTO backup_jobs(id,type,status,file_path) VALUES(?,'full','completed',?)", id, file)
	exec("INSERT INTO notification_routes(id,name,kind,destination,enabled) VALUES(?,'test','email','test@example.invalid',1)", id)
	artifact := func(kind string) string {
		aid := uuid.NewString()
		exec("INSERT INTO system_artifacts(id,kind,sha256,size_bytes,content,owner_id,state) VALUES(?,?,?,?,?,'operator','sealed')", aid, kind, hash, len(content), content)
		return aid
	}
	r := httptest.NewRequest("POST", "/", nil)
	r = r.WithContext(rbac.WithUserID(r.Context(), "operator"))
	digest := strings.Repeat("a", 64)
	commits := 0
	receipt := func(_ context.Context, p map[string]string, phase string) string {
		switch phase {
		case "fence-verified":
			return hash
		case "committed":
			if p["preparedDigest"] != digest {
				t.Fatal("unbound commit")
			}
			commits++
		case "delivered":
			if p["revision"] != "1" {
				t.Fatal("route revision missing")
			}
		case "prepared":
		default:
			t.Fatal(phase)
		}
		return digest
	}
	c := control{db: db, subject: "session-a", key: uuid.NewString(), path: "system/notification-test", params: map[string]string{"routeId": id}}
	if code, v := c.maintenance(r, receipt); code != 202 {
		t.Fatal(code, v)
	}
	for _, op := range []string{"system/restore", "system/upgrade", "cluster/pair", "cluster/takeover", "cluster/recovery"} {
		c.key = uuid.NewString()
		c.path = op + "-prepare"
		c.params = map[string]string{}
		p := map[string]string{"confirmation": digest}
		switch op {
		case "system/restore":
			c.params["backupId"] = id
			c.params["manifestHash"] = hash
			p["manifestHash"] = hash
		case "system/upgrade":
			c.params["packageId"] = artifact("upgrade")
			c.params["sha256"] = hash
			p["sha256"] = hash
		case "cluster/pair":
			c.params["peerAddress"] = "example.invalid"
			c.params["fingerprint"] = hash
			p = map[string]string{"proof": "test-only"}
		default:
			c.params["expectedEpoch"] = "1"
			c.params["reason"] = "test"
			p["expectedEpoch"] = "1"
			p["diagnosisHash"] = digest
			p["fenceEvidenceId"] = uuid.NewString()
			exec("INSERT INTO control_evidence(id,artifact,node,epoch,kind,digest) VALUES(?,?,?,'1','authenticated_bmc',?)", p["fenceEvidenceId"], artifact("fence_evidence"), uuid.NewString(), hash)
		}
		code, v := c.maintenance(r, receipt)
		if code != 200 {
			t.Fatal(op, code, v)
		}
		p["challengeId"] = v.(map[string]any)["challengeId"].(string)
		c.params = p
		c.key = uuid.NewString()
		c.path = op + "-execute"
		c.subject = "session-b"
		if code, _ := c.maintenance(r, receipt); code != 409 {
			t.Fatal("session substitution", op, code)
		}
		c.subject = "session-a"
		if code, v := c.maintenance(r, receipt); code != 202 {
			t.Fatal(op, code, v)
		}
		if code, _ := c.maintenance(r, receipt); code != 409 {
			t.Fatal("challenge reused", op, code)
		}
	}
	if commits != 5 {
		t.Fatal(commits)
	}
}
