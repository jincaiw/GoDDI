package backup

import (
	"encoding/json"
	"strings"
	"testing"
)

// T073: a backup must not carry secrets.
//
// SetSetting accepts any key an operator chooses, so a deployment can hold a token
// or a shared secret in system_settings even though the shipped defaults hold
// none. A backup is copied, moved and restored onto other machines, so a secret
// travelling inside one reaches an audience the operator never intended.
func TestAnExportedBackupWithholdsSecretSettings(t *testing.T) {
	_, db := setupBackupTest(t)
	defer db.Close()
	for _, row := range [][3]string{
		{"dns_default_ttl", "300", "ordinary setting"},
		{"replication_token", "s3cr3t-token-value", "peer shared token"},
		{"smtp_password", "hunter2", "mail relay password"},
		{"api_key_rotation", "ak_live_123", "provider key"},
		{"session_secret", "topsecret", "session signing secret"},
		{"backup_retention", "7", "ordinary setting"},
	} {
		if _, err := db.Exec(`INSERT INTO system_settings (key, value, description, updated_at)
			VALUES (?, ?, ?, datetime('now'))`, row[0], row[1], row[2]); err != nil {
			t.Fatalf("seed %s: %v", row[0], err)
		}
	}

	raw, err := ExportConfig(db.DB)
	if err != nil {
		t.Fatalf("ExportConfig: %v", err)
	}
	body := string(raw)
	for _, secret := range []string{
		"s3cr3t-token-value", "hunter2", "ak_live_123", "topsecret",
	} {
		if strings.Contains(body, secret) {
			t.Fatalf("the export carries the secret %q: %s", secret, body)
		}
	}

	var out struct {
		Settings []map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("export is not JSON: %v", err)
	}

	byKey := map[string]map[string]any{}
	for _, row := range out.Settings {
		byKey[row["key"].(string)] = row
	}
	// The secret keys are still listed, so a restore can say which settings
	// existed, and their values are the marker rather than an empty string.
	for _, key := range []string{
		"replication_token", "smtp_password", "api_key_rotation", "session_secret",
	} {
		row, ok := byKey[key]
		if !ok {
			t.Fatalf("the export dropped the setting %q entirely; a restore must know it existed", key)
		}
		if row["value"] != RedactedValue {
			t.Fatalf("%s value = %v, want %q", key, row["value"], RedactedValue)
		}
	}
	// Ordinary settings keep their values: redaction must not blind the backup.
	if byKey["dns_default_ttl"]["value"] != "300" {
		t.Fatalf("an ordinary setting lost its value: %v", byKey["dns_default_ttl"]["value"])
	}
	if byKey["backup_retention"]["value"] != "7" {
		t.Fatalf("an ordinary setting lost its value: %v", byKey["backup_retention"]["value"])
	}
}

// The marker must be distinguishable from an empty value: "this setting is empty"
// and "this setting has a value you are not shown" are different facts.
func TestARedactedValueIsNotEmpty(t *testing.T) {
	if RedactedValue == "" {
		t.Fatal("the redaction marker is empty, so a reader cannot tell it from an empty setting")
	}
	if isSecretSettingKey("dns_default_ttl") {
		t.Fatal("an ordinary key was classified as secret")
	}
	for _, key := range []string{
		"peer_token", "SMTP_PASSWORD", "x-api-key", "private_key_pem", "auth_credentials",
	} {
		if !isSecretSettingKey(key) {
			t.Fatalf("%q was not classified as secret", key)
		}
	}
}

func TestRestoreConfigPreservesDestinationSecrets(t *testing.T) {
	_, db := setupBackupTest(t)
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO system_settings (key,value,description,updated_at) VALUES
		('smtp_password','local','local mail',datetime('now')),
		('obsolete','old','',datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	data := json.RawMessage(`{"settings":[
		{"key":"smtp_password","value":"[redacted]"},
		{"key":"missing_token","value":"[redacted]"},
		{"key":"label","value":"[redacted]","description":"literal"}
	]}`)
	if err := restoreConfig(db.DB, data); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM system_settings WHERE
		(key='smtp_password' AND value='local' AND description='local mail')
		OR (key='label' AND value='[redacted]')`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("matching settings = %d, err = %v", count, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM system_settings WHERE key IN ('obsolete','missing_token')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unexpected settings = %d, err = %v", count, err)
	}
}
