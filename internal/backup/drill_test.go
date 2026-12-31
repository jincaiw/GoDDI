package backup

import (
	"errors"
	"os"
	"slices"
	"testing"
)

func TestIsolatedRestoreAndIntegrity(t *testing.T) {
	m, db := setupBackupTest(t)
	defer db.Close()
	ctx := t.Context()
	if _, e := db.Exec("INSERT INTO system_settings(key,value) VALUES('site-label','before')"); e != nil {
		t.Fatal(e)
	}
	job, e := m.CreateBackup(BackupOptions{Type: "full"})
	if e != nil {
		t.Fatal(e)
	}
	c, e := m.Coverage(ctx, job.ID)
	if e != nil || c.Checksum != "verified" || c.Version != "test" || c.Last != nil || len(c.Included) != 5 || len(c.Digest) != 64 {
		t.Fatalf("coverage=%+v err=%v", c, e)
	}
	if _, e = db.Exec("UPDATE system_settings SET value='after' WHERE key='site-label'"); e != nil {
		t.Fatal(e)
	}
	if _, e = m.Rehearse(ctx, job.ID, "tester", "stale"); !errors.Is(e, ErrChecksum) {
		t.Fatal(e)
	}
	d, e := m.Rehearse(ctx, job.ID, "tester", c.Digest)
	if e != nil || d.Status != "passed" {
		t.Fatalf("drill=%+v err=%v", d, e)
	}
	c, e = m.Coverage(ctx, job.ID)
	if e != nil || c.Last == nil || c.Last.ID != d.ID || c.Last.DurationMS != d.DurationMS {
		t.Fatalf("receipt=%+v err=%v", c, e)
	}
	var actual string
	if e = db.QueryRow("SELECT value FROM system_settings WHERE key='site-label'").Scan(&actual); e != nil || actual != "after" {
		t.Fatal(actual, e)
	}
	b, e := os.ReadFile(job.FilePath)
	if e != nil {
		t.Fatal(e)
	}
	b[0] = '!'
	if e = os.WriteFile(job.FilePath, b, 0600); e != nil {
		t.Fatal(e)
	}
	tampered, e := m.Coverage(ctx, job.ID)
	if e != nil || tampered.Checksum != "mismatch" || tampered.Last != nil {
		t.Fatal(tampered, e)
	}
	if _, e = m.Rehearse(ctx, job.ID, "tester", c.Digest); !errors.Is(e, ErrChecksum) {
		t.Fatal(e)
	}
	if e = m.RestoreBackup(job.ID); !errors.Is(e, ErrChecksum) {
		t.Fatal(e)
	}
}

func TestRehearsalExplainsMissingSecretsAndLegacyDigest(t *testing.T) {
	m, db := setupBackupTest(t)
	defer db.Close()
	if _, e := db.Exec("INSERT INTO system_settings(key,value) VALUES('service_token','not-exported')"); e != nil {
		t.Fatal(e)
	}
	j, e := m.CreateBackup(BackupOptions{Type: "config"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec("DELETE FROM backup_files WHERE job_id=?", j.ID); e != nil {
		t.Fatal(e)
	}
	c, e := m.Coverage(t.Context(), j.ID)
	if e != nil || c.Checksum != "unknown" || !slices.Equal(c.Included, []string{"config"}) || !slices.Contains(c.Excluded, "credentials") || !slices.Contains(c.Excluded, "dns") {
		t.Fatal(c, e)
	}
	d, e := m.Rehearse(t.Context(), j.ID, "tester", c.Digest)
	if e != nil || d.Status != "failed" || !slices.Contains(d.Gaps, "settings") {
		t.Fatal(d, e)
	}
	m.runMu.Lock()
	defer m.runMu.Unlock()
	if _, e = m.Rehearse(t.Context(), j.ID, "tester", c.Digest); !errors.Is(e, ErrDrillBusy) {
		t.Fatal(e)
	}
}
