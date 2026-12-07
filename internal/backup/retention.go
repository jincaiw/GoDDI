package backup

import (
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"time"
)

// PruneBackups keeps the newest `keep` completed backups and removes the rest.
//
// The console has always offered a "backup retention" setting and validated it
// on save, but nothing read it: backups accumulated until the disk filled. The
// same was true of the audit-log retention setting. A setting that is accepted,
// stored and displayed but never acted on is worse than an absent one, because
// the operator budgets capacity against it.
//
// Only files this manager produced (rows in backup_jobs with a file_path inside
// the backup directory) are considered, and a row is deleted only after its file
// is gone, so a failure part-way through cannot leave a job that claims a file
// it no longer has.
func (m *Manager) PruneBackups(keep int) (int, error) {
	if keep < 0 {
		return 0, fmt.Errorf("backup retention must not be negative (got %d)", keep)
	}
	rows, err := m.db.Query(`SELECT id, file_path FROM backup_jobs
		WHERE status = 'completed' AND file_path IS NOT NULL AND file_path <> ''
		ORDER BY completed_at DESC, created_at DESC`)
	if err != nil {
		return 0, fmt.Errorf("listing completed backups: %w", err)
	}
	type candidate struct{ id, path string }
	var all []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.path); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scanning backup row: %w", err)
		}
		all = append(all, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterating backup rows: %w", err)
	}
	rows.Close()

	if len(all) <= keep {
		return 0, nil
	}
	removed := 0
	for _, c := range all[keep:] {
		// safeBackupPath refuses anything outside the backup directory, so a
		// hand-edited row cannot make this delete an arbitrary file.
		path, perr := m.safeBackupPath(c.path)
		if perr != nil {
			slog.Warn("backup retention: skipping a row outside the backup directory", "id", c.id, "error", perr)
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			slog.Warn("backup retention: could not remove file", "id", c.id, "error", err)
			continue
		}
		if _, err := m.db.Exec(`DELETE FROM backup_jobs WHERE id = ?`, c.id); err != nil {
			return removed, fmt.Errorf("deleting pruned backup job %s: %w", c.id, err)
		}
		removed++
	}
	if removed > 0 {
		slog.Info("backup retention pruned old backups", "removed", removed, "kept", keep)
	}
	return removed, nil
}

// PruneAuditLogs deletes audit entries older than the given number of days.
//
// audit_logs is append-only by trigger, so the delete needs the maintenance
// marker the migration introduced. It is set for the duration of one
// transaction and cleared in the same transaction, which keeps the window where
// the guard is open to the statement this function issues.
func PruneAuditLogs(db *sql.DB, days int) (int, error) {
	if days <= 0 {
		return 0, fmt.Errorf("audit retention days must be positive (got %d)", days)
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)
	tx, err := db.Begin()
	if err != nil {
		return 0, fmt.Errorf("beginning audit prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT OR REPLACE INTO audit_maintenance (id, reason, opened_at) VALUES (1, ?, datetime('now'))`,
		fmt.Sprintf("retention: older than %d days", days)); err != nil {
		return 0, fmt.Errorf("opening the audit maintenance window: %w", err)
	}
	res, err := tx.Exec(`DELETE FROM audit_logs WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("pruning audit logs: %w", err)
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec(`DELETE FROM audit_maintenance WHERE id = 1`); err != nil {
		return 0, fmt.Errorf("closing the audit maintenance window: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing audit prune: %w", err)
	}
	return int(n), nil
}
