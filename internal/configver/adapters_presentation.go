package configver

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jincaiw/GoDDI/internal/tzcat"
)

// PresentationContent is the publishable form of the global display settings.
//
// It holds exactly the two fields the contract declares. Locale is an enum in
// the contract, and the time zone must be a canonical identifier from the
// embedded catalogue -- not "Local", not a POSIX string, and not a name the
// host happens to know.
type PresentationContent struct {
	Locale   string `json:"locale"`
	TimeZone string `json:"timeZone"`
}

// The stored setting keys. Locale reuses the existing server_language setting
// so the console and the v2 view cannot disagree about the active language.
const (
	settingKeyLanguage = "server_language"
	settingKeyTimeZone = "server_timezone"
)

// PresentationAdapter publishes the global display settings.
//
// The single governed resource is the singleton "global": display settings are
// not per-object, so a revision names the one row that holds them.
type PresentationAdapter struct{}

// NewPresentationAdapter returns an adapter writing through the settings
// manager, which is the same store the console reads.
func NewPresentationAdapter() *PresentationAdapter {
	return &PresentationAdapter{}
}

func (*PresentationAdapter) Type() ResourceType { return ResourcePresentation }

// Validate refuses at publish what the contract refuses at read.
//
// A value stored here is emitted verbatim by GET /system/presentation, so an
// out-of-enum locale or a non-canonical zone would make that response fail its
// own schema -- the worst place to be invalid, because the client is already
// reading settings.
func (*PresentationAdapter) Validate(content json.RawMessage) error {
	var c PresentationContent
	if err := json.Unmarshal(content, &c); err != nil {
		return fmt.Errorf("decode presentation content: %w", err)
	}
	switch c.Locale {
	case "zh-CN", "en-US":
	default:
		return fmt.Errorf("locale %q is not a contract enum value", c.Locale)
	}
	if strings.TrimSpace(c.TimeZone) == "" {
		return fmt.Errorf("timeZone is required")
	}
	if !tzcat.Contains(c.TimeZone) {
		return fmt.Errorf("timeZone %q is not a canonical identifier from the embedded catalogue",
			c.TimeZone)
	}
	return nil
}

// Exists reports whether the singleton row this type governs is present.
//
// The settings table always holds the row after migrations, so a missing row
// means the database is not the one this adapter was built for. Reporting that
// as "not found" refuses a publish that could never be applied.
func (a *PresentationAdapter) Exists(q Queryer, id string) (bool, error) {
	if id != "global" || q == nil {
		return false, nil
	}
	// Query through the caller's Queryer. Publish calls Exists while holding
	// the write transaction on the single SQLite connection; using the
	// settings manager here would open a second statement on that same
	// connection and block forever instead of failing.
	var one int
	err := q.QueryRow(`SELECT 1 FROM system_settings WHERE key = ?`, settingKeyLanguage).
		Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// Apply writes both settings inside the caller's transaction.
//
// It writes through the transaction rather than the manager so the release is
// atomic with the revision row: a manager call would open its own statement on
// the single SQLite connection while the transaction holds it, which blocks
// forever instead of failing.
func (*PresentationAdapter) Apply(tx *sql.Tx, _ string, content json.RawMessage) error {
	var c PresentationContent
	if err := json.Unmarshal(content, &c); err != nil {
		return fmt.Errorf("decode presentation content: %w", err)
	}
	for key, value := range map[string]string{
		settingKeyLanguage: c.Locale,
		settingKeyTimeZone: c.TimeZone,
	} {
		if _, err := tx.Exec(`
			INSERT INTO system_settings (key, value, description, updated_at)
			VALUES (?, ?, '', datetime('now'))
			ON CONFLICT(key) DO UPDATE SET value = excluded.value,
				updated_at = excluded.updated_at`, key, value); err != nil {
			return fmt.Errorf("write setting %s: %w", key, err)
		}
	}
	return nil
}

// Notify is a no-op: the settings manager reads the row on every GetSetting, so
// a committed write is already visible. Nothing caches the display settings.
func (*PresentationAdapter) Notify(string) error { return nil }
