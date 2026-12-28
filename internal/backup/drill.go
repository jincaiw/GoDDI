package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	goddiassets "github.com/jincaiw/GoDDI"
	"github.com/pressly/goose/v3"
)

var ErrChecksum = errors.New("backup checksum mismatch")
var ErrDrillBusy = errors.New("another backup or rehearsal is running")

type Drill struct {
	ID         string    `json:"id"`
	Started    time.Time `json:"started"`
	DurationMS int64     `json:"duration_ms"`
	Status     string    `json:"status"`
	Gaps       []string  `json:"gaps"`
}
type Coverage struct {
	Version  string         `json:"version"`
	Type     string         `json:"type"`
	Digest   string         `json:"digest"`
	Checksum string         `json:"checksum"`
	Included []string       `json:"included"`
	Excluded []string       `json:"excluded"`
	Counts   map[string]int `json:"counts"`
	Last     *Drill         `json:"last,omitempty"`
}

func fileDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func (m *Manager) recordFile(id, path, name string, size int64, digest string) error {
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("UPDATE backup_jobs SET file_path=?,size_bytes=? WHERE id=?", path, size, id); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO backup_files(id,job_id,file_name,file_path,size_bytes,checksum) VALUES (?,?,?,?,?,?)", uuid.NewString(), id, name, path, size, digest); err != nil {
		return err
	}
	return tx.Commit()
}

// Read one file descriptor inside the backup directory. Older files have no
// prior checksum. A freshly calculated digest cannot authenticate them.
func (m *Manager) readBackup(job *BackupJob) (*BackupFile, *Coverage, error) {
	if job.Status != "completed" {
		return nil, nil, ErrNotFound
	}
	path, err := m.safeBackupPath(job.FilePath)
	if err != nil {
		return nil, nil, err
	}
	f, err := m.openRegular(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	var prior string
	err = m.db.QueryRow("SELECT COALESCE(checksum,'') FROM backup_files WHERE job_id=? ORDER BY created_at DESC LIMIT 1", job.ID).Scan(&prior)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}
	report := &Coverage{Type: job.Type, Checksum: "unknown", Counts: map[string]int{}, Included: []string{}, Excluded: []string{}}
	if prior != "" && job.SizeBytes != info.Size() {
		report.Checksum = "mismatch"
		return nil, report, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil {
		return nil, nil, err
	}
	report.Digest = fileDigest(data)
	if prior != "" {
		if prior != report.Digest {
			report.Checksum = "mismatch"
			return nil, report, nil
		}
		report.Checksum = "verified"
	}
	var file BackupFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, nil, fmt.Errorf("parse backup: %w", err)
	}
	if file.Metadata.ID != job.ID || file.Metadata.Type != job.Type {
		return nil, nil, ErrChecksum
	}
	report.Version = file.Metadata.Version
	return &file, report, nil
}

var sections = []string{"dns", "dhcp", "ipam", "security", "config"}
var exportedTables = map[string]string{
	"zones": "dns_zones", "zone_permissions": "dns_zone_permissions", "records": "dns_records",
	"forwarders": "dns_forwarders", "conditional_forwarders": "dns_conditional_forwarders",
	"scopes": "dhcp_scopes", "options": "dhcp_options", "reservations": "dhcp_reservations", "identities": "dhcp_reservation_identity", "leases": "dhcp_leases",
	"spaces": "ipam_spaces", "subnets": "ipam_subnets", "addresses": "ipam_addresses", "observations": "ipam_address_observations",
	"block_lists": "dns_block_lists", "block_rules": "dns_block_rules", "allow_rules": "dns_allow_rules", "client_policies": "dns_client_policies", "settings": "system_settings",
}

func (m *Manager) inspect(id string) (*BackupFile, *Coverage, error) {
	job, err := m.GetBackup(id)
	if err != nil {
		return nil, nil, err
	}
	file, c, err := m.readBackup(job)
	if err != nil || file == nil {
		return nil, c, err
	}
	for n, raw := range []json.RawMessage{file.Data.DNS, file.Data.DHCP, file.Data.IPAM, file.Data.Security, file.Data.Config} {
		section := sections[n]
		if len(raw) == 0 || string(raw) == "null" {
			c.Excluded = append(c.Excluded, section)
			continue
		}
		var tables map[string][]json.RawMessage
		if err := json.Unmarshal(raw, &tables); err != nil {
			return nil, nil, err
		}
		c.Included = append(c.Included, section)
		for name, rows := range tables {
			if _, ok := exportedTables[name]; ok {
				c.Counts[name] = len(rows)
			}
		}
	}
	c.Excluded = append(c.Excluded, "credentials", "audit", "runtime", "host", "site_inventory", "v6_pools", "history", "views")
	if _, ok := c.Counts["identities"]; !ok && len(file.Data.DHCP) > 0 {
		c.Excluded = append(c.Excluded, "client_ids")
	}
	return file, c, nil
}

func (m *Manager) Coverage(ctx context.Context, id string) (*Coverage, error) {
	if !m.runMu.TryLock() {
		return nil, ErrDrillBusy
	}
	defer m.runMu.Unlock()
	_, report, err := m.inspect(id)
	if err != nil {
		return nil, err
	}
	var d Drill
	var started int64
	var gaps string
	err = m.db.QueryRowContext(ctx, `SELECT id,started,duration_ms,status,gaps FROM backup_drills WHERE job_id=? AND digest=?
    ORDER BY started DESC,rowid DESC LIMIT 1`, id, report.Digest).Scan(&d.ID, &started, &d.DurationMS, &d.Status, &gaps)
	if errors.Is(err, sql.ErrNoRows) {
		return report, nil
	}
	if err != nil {
		return nil, err
	}
	d.Started = time.UnixMilli(started).UTC()
	if err := json.Unmarshal([]byte(gaps), &d.Gaps); err != nil {
		return nil, err
	}
	report.Last = &d
	return report, nil
}

// Rehearse uses an isolated SQLite connection, the shipped schema and the
// same restore functions as live restore. No listener, hook or background
// worker is attached to the throwaway store.
func (m *Manager) Rehearse(ctx context.Context, id, actor, digest string) (*Drill, error) {
	if !m.runMu.TryLock() {
		return nil, ErrDrillBusy
	}
	defer m.runMu.Unlock()
	file, report, err := m.inspect(id)
	if err != nil {
		return nil, err
	}
	if file == nil || digest == "" || report.Digest != digest {
		return nil, ErrChecksum
	}
	d := &Drill{ID: uuid.NewString(), Started: time.Now().UTC(), Status: "passed", Gaps: []string{}}
	d.Gaps = rehearse(ctx, file, report)
	sort.Strings(d.Gaps)
	d.DurationMS = time.Since(d.Started).Milliseconds()
	if len(d.Gaps) > 0 {
		d.Status = "failed"
	}
	enc, err := json.Marshal(d.Gaps)
	if err != nil {
		return nil, err
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO backup_drills(id,job_id,digest,actor,started,duration_ms,status,gaps)
   VALUES(?,?,?,?,?,?,?,?)`, d.ID, id, digest, actor, d.Started.UnixMilli(), d.DurationMS, d.Status, string(enc))
	if err != nil {
		return nil, err
	}
	return d, nil
}

func rehearse(ctx context.Context, file *BackupFile, coverage *Coverage) []string {
	if len(coverage.Included) == 0 {
		return []string{"empty"}
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return []string{"schema"}
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return []string{"schema"}
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, goddiassets.Migrations(), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return []string{"schema"}
	}
	if _, err := provider.Up(ctx); err != nil {
		return []string{"schema"}
	}
	target := NewManager(db, "", file.Metadata.Version)
	gaps := []string{}
	if err := target.restoreFile(*file); err != nil {
		gaps = append(gaps, "restore")
	}
	var valid int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&valid); err != nil || valid != 0 {
		gaps = append(gaps, "references")
	}
	for key, expected := range coverage.Counts {
		var actual int
		table, ok := exportedTables[key]
		if !ok {
			continue
		}
		// Only constant table names from the allowlist enter this SQL.
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&actual); err != nil || actual != expected {
			gaps = append(gaps, key)
		}
	}
	return gaps
}

func (m *Manager) openRegular(path string) (*os.File, error) {
	dir, err := filepath.Abs(filepath.Join(m.dataDir, "backups"))
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrChecksum
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}

	after, err := f.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(info, after) {
		_ = f.Close()
		return nil, ErrChecksum
	}
	return f, nil
}
