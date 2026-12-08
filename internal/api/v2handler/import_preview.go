package v2handler

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// Preview is the v2 Preview object. The contract requires exactly these
// fields; in particular errors and warnings are arrays, never a stored string.
type Preview struct {
	PreviewID    string   `json:"previewId"`
	Digest       string   `json:"digest"`
	Errors       []string `json:"errors"`
	Warnings     []string `json:"warnings"`
	Valid        bool     `json:"valid"`
	DraftID      string   `json:"draftId"`
	DraftVersion string   `json:"draftVersion"`
	ExpiresAt    string   `json:"expiresAt"`
}

func previewDigest(kind, draftID, version, actor string, input []byte) string {
	h := sha256.New()
	for _, part := range []string{kind, draftID, version, actor} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	_, _ = h.Write(input)
	return hex.EncodeToString(h.Sum(nil))
}

// previewInput resolves the one allowed source: inline text or a sealed
// artifact. A path or URL is never accepted as an import source (SPEC §71).
func previewInput(r *http.Request, db *sql.DB, artifactID, inline string) ([]byte, string, error) {
	if artifactID == "" {
		return []byte(inline), "inline", nil
	}
	id, err := uuid.Parse(artifactID)
	if err != nil {
		return nil, "", fmt.Errorf("artifactId must be a UUID")
	}
	var content []byte
	var digest, state, owner string
	var expires sql.NullString
	if err := db.QueryRow(`SELECT content, sha256, state, owner_id, expires_at
		FROM system_artifacts WHERE id = ?`, id.String()).
		Scan(&content, &digest, &state, &owner, &expires); err != nil {
		return nil, "", fmt.Errorf("artifact not found")
	}
	if !artifactOwnerIsCaller(r, owner) {
		return nil, "", fmt.Errorf("this artifact belongs to another principal")
	}
	if state != "sealed" {
		return nil, "", fmt.Errorf("artifact is not sealed")
	}
	if expires.Valid {
		when, err := time.Parse(time.RFC3339, expires.String)
		if err != nil || !time.Now().Before(when) {
			return nil, "", fmt.Errorf("the artifact has expired")
		}
	}
	sum := sha256.Sum256(content)
	if hex.EncodeToString(sum[:]) != digest {
		return nil, "", fmt.Errorf("artifact digest verification failed")
	}
	return content, digest, nil
}

// parseZoneText is deliberately conservative: it recognises the records this
// build can actually import and reports every line it cannot. A preview that
// says valid must not promise an import the product cannot carry out.
func parseZoneText(text string) ([]string, []string) {
	errors := []string{}
	warnings := []string{}
	seenOrigin := false
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.SplitN(raw, ";", 2)[0])
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			errors = append(errors, fmt.Sprintf("line %d: too few fields", i+1))
			continue
		}
		name, ttl := fields[0], fields[1]
		typeIdx := 2
		if len(fields) > 2 && strings.EqualFold(fields[2], "IN") {
			typeIdx = 3
		}
		if len(fields) <= typeIdx {
			errors = append(errors, fmt.Sprintf("line %d: too few fields", i+1))
			continue
		}
		typ := strings.ToUpper(fields[typeIdx])
		n, err := strconv.Atoi(ttl)
		if err != nil || n < 0 {
			errors = append(errors, fmt.Sprintf("line %d: invalid TTL %q", i+1, ttl))
			continue
		}
		switch typ {
		case "A", "AAAA", "CNAME", "MX", "TXT", "NS", "SOA":
		default:
			errors = append(errors, fmt.Sprintf("line %d: unsupported rrtype %q", i+1, typ))
			continue
		}
		if typ == "A" {
			idx := typeIdx + 1
			if len(fields) <= idx || net.ParseIP(fields[idx]) == nil {
				errors = append(errors, fmt.Sprintf("line %d: invalid A address", i+1))
			}
		}
		if strings.EqualFold(name, "@") {
			seenOrigin = true
		}
	}
	if !seenOrigin {
		warnings = append(warnings, "no @ record was found; the zone apex may be empty")
	}
	return errors, warnings
}

func parseIPAMCSV(text string) ([]string, []string) {
	errors := []string{}
	warnings := []string{}
	count := 0
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) == 0 || net.ParseIP(strings.TrimSpace(fields[0])) == nil {
			errors = append(errors, fmt.Sprintf("line %d: first column is not an IP address", i+1))
			continue
		}
		count++
	}
	if count == 0 {
		warnings = append(warnings, "the import contains no addresses")
	}
	return errors, warnings
}

// createPreview implements the shared draft-CAS, idempotent preview flow.
func createPreview(w http.ResponseWriter, r *http.Request, kind string,
	parse func(string) ([]string, []string)) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	ds := draftService()
	if ds == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration services are not available")
		return
	}
	db := ds.DB()
	ref, err := v2contract.ParseDraftRef(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	scope := "post-" + kind + "-preview"
	digest := requestDigest(r, ref.ID, ref.ETag)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}

	d, err := ds.Get(ref.ID)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if d.ETag() != ref.ETag {
		v2contract.WriteProblem(w, mustV2Problem(v2contract.CASMismatch()))
		return
	}

	var body struct {
		ZoneText   string `json:"zoneText"`
		CSVText    string `json:"csvText"`
		ArtifactID string `json:"artifactId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	inline := body.ZoneText
	if kind == "zone_import" {
		inline = body.ZoneText
	} else {
		inline = body.CSVText
	}
	input, artifactDigest, err := previewInput(r, db, body.ArtifactID, inline)
	if err != nil {
		writeV2Error(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	actor := rbac.GetUserID(r.Context())
	if actor == "" {
		actor = rbac.GetUsername(r.Context())
	}
	errors, warnings := parse(string(input))
	p := Preview{
		PreviewID: uuid.New().String(),
		Digest: previewDigest(kind, d.ID, strconv.FormatInt(d.Version, 10),
			actor, append([]byte(artifactDigest+":"), input...)),
		Errors: errors, Warnings: warnings, Valid: len(errors) == 0,
		DraftID: d.ID, DraftVersion: strconv.FormatInt(d.Version, 10),
		ExpiresAt: time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
	}
	errBytes, _ := json.Marshal(p.Errors)
	warnBytes, _ := json.Marshal(p.Warnings)
	_, err = db.Exec(`INSERT INTO import_previews
		(preview_id, kind, draft_id, draft_version, content_hash, input_hash,
		 actor, errors, warnings, valid, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.PreviewID, kind, d.ID, d.Version, d.ContentHash, p.Digest, actor,
		string(errBytes), string(warnBytes), boolInt(p.Valid), p.ExpiresAt)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the preview failed")
		return
	}
	payload, err := json.Marshal(p)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the preview failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest,
		http.StatusOK, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("X-Draft-ETag", d.ETag())
	writeV2JSON(w, http.StatusOK, p)
}

// PreviewDNSZones handles POST /api/v2/dns/zones/import-preview.
func PreviewDNSZones(w http.ResponseWriter, r *http.Request) {
	createPreview(w, r, "zone_import", parseZoneText)
}

// PreviewIPAM handles POST /api/v2/ipam/import-preview.
func PreviewIPAM(w http.ResponseWriter, r *http.Request) {
	createPreview(w, r, "ipam_import", parseIPAMCSV)
}

// applyImport appends parsed rows to the named draft's change set. The active
// plane is never touched by an import: it produces draft changes that must go
// through the ordinary validate/publish gates.
func applyImport(w http.ResponseWriter, r *http.Request, kind string,
	parse func(string) ([]string, []string), parserVersion string) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	ds := draftService()
	if ds == nil {
		writeV2Error(w, http.StatusServiceUnavailable, "configuration services are not available")
		return
	}
	db := ds.DB()
	ref, err := v2contract.ParseDraftRef(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	scope := "post-" + kind + "-import"
	digest := requestDigest(r, ref.ID, ref.ETag)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}
	d, err := ds.Get(ref.ID)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "draft not found")
		return
	}
	if d.ETag() != ref.ETag {
		v2contract.WriteProblem(w, mustV2Problem(v2contract.CASMismatch()))
		return
	}
	var body struct {
		ZoneText   string `json:"zoneText"`
		CSVText    string `json:"csvText"`
		ArtifactID string `json:"artifactId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeV2Error(w, http.StatusBadRequest, "a JSON body is required")
		return
	}
	inline := body.CSVText
	if kind == "zone_import" {
		inline = body.ZoneText
	}
	input, artifactDigest, err := previewInput(r, db, body.ArtifactID, inline)
	if err != nil {
		writeV2Error(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	errors, _ := parse(string(input))
	if len(errors) != 0 {
		writeV2Error(w, http.StatusUnprocessableEntity,
			"the import could not be parsed: "+strings.Join(errors, "; "))
		return
	}
	actor := rbac.GetUserID(r.Context())
	if actor == "" {
		actor = rbac.GetUsername(r.Context())
	}
	cutDigest := previewDigest(kind, d.ID, strconv.FormatInt(d.Version, 10),
		actor, append([]byte(artifactDigest+":"), input...))
	// A matching preview must exist and still be current. The import cannot be
	// based on a verdict produced from a different cut or actor.
	var storedDigest string
	err = db.QueryRow(`SELECT input_hash FROM import_previews
		WHERE kind = ? AND draft_id = ? AND draft_version = ? AND actor = ?
		ORDER BY created_at DESC LIMIT 1`,
		kind, d.ID, d.Version, actor).Scan(&storedDigest)
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusConflict,
			"a valid preview for this exact draft cut is required before import")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the preview failed")
		return
	}
	if storedDigest != cutDigest {
		writeV2Error(w, http.StatusConflict, "the preview does not match this import")
		return
	}

	var items []map[string]any
	if len(d.Content) > 0 {
		if err := json.Unmarshal(d.Content, &items); err != nil {
			writeV2Error(w, http.StatusInternalServerError, "the draft is not a change set")
			return
		}
	}
	for _, line := range strings.Split(string(input), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		items = append(items, map[string]any{
			"id": uuid.New().String(), "kind": kind, "source": line,
			"actor": actor, "parser": parserVersion, "digest": cutDigest,
		})
	}
	merged, err := json.Marshal(items)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the change set failed")
		return
	}
	updated, err := ds.Update(d.ID, d.Version, merged, actor)
	if err != nil {
		writeV2Error(w, http.StatusConflict, "the draft changed since the preview")
		return
	}
	// The draft change is durable, but no node has acknowledged it. The
	// contract therefore returns a 202 Job with commitState unknown rather
	// than claiming the data plane has applied the import.
	now := time.Now().UTC().Format(time.RFC3339)
	job := Job{
		ID: uuid.New().String(), Status: "reconciling", RequestID: key,
		CreatedAt: now, UpdatedAt: now, CommitState: "unknown", Result: nil, Problem: nil,
	}
	if err := saveJob(db, &job, ""); err != nil {
		writeV2Error(w, http.StatusInternalServerError, "recording the import job failed")
		return
	}
	payload, err := json.Marshal(job)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the import result failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest,
		http.StatusAccepted, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	w.Header().Set("X-Draft-ETag", updated.ETag())
	w.Header().Set("Location", "/api/v2/jobs/"+job.ID)
	writeV2JSON(w, http.StatusAccepted, job)
}

// ImportDNSZones handles POST /api/v2/dns/zones/import.
func ImportDNSZones(w http.ResponseWriter, r *http.Request) {
	applyImport(w, r, "zone_import", parseZoneText, "zone-text-v1")
}

// ImportIPAM handles POST /api/v2/ipam/import.
func ImportIPAM(w http.ResponseWriter, r *http.Request) {
	applyImport(w, r, "ipam_import", parseIPAMCSV, "ipam-csv-v1")
}
