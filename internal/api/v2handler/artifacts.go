package v2handler

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

// Artifact is the v2 Artifact object. The contract requires exactly these
// fields; a client-supplied filename never appears here or in a path.
type Artifact struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	SHA256    string  `json:"sha256"`
	SizeBytes string  `json:"sizeBytes"`
	CreatedAt string  `json:"createdAt"`
	ExpiresAt *string `json:"expiresAt"`
	State     string  `json:"state"`
}

// artifactKindLimit implements the POC bounds in SPEC §219. The OpenAPI
// ceiling is 1 GiB; the per-kind POC ceilings are deliberately smaller so the
// local candidate cannot be filled by one upload.
func artifactKindLimit(kind string) (int64, bool) {
	switch kind {
	case "zone_import", "ipam_import":
		return 32 << 20, true
	case "fence_evidence":
		return 16 << 20, true
	case "backup", "upgrade", "diagnostic":
		return 1 << 30, true
	}
	return 0, false
}

func artifactDB() (*sql.DB, bool) {
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		return nil, false
	}
	return handler.SystemServices.DB, true
}

func artifactRow(scan func(...any) error) (Artifact, error) {
	var a Artifact
	var size int64
	var expires sql.NullString
	if err := scan(&a.ID, &a.Kind, &a.SHA256, &size,
		&a.CreatedAt, &expires, &a.State); err != nil {
		return a, err
	}
	a.SizeBytes = strconv.FormatInt(size, 10)
	if expires.Valid {
		a.ExpiresAt = &expires.String
	}
	return a, nil
}

// CreateArtifact handles POST /api/v2/system/artifacts.
//
// It streams at most the kind's POC limit, hashes what it actually read, and
// seals only when the declared length and digest both match. Staging is the
// in-memory buffer: it is discarded on every refusal, so a rejected upload
// leaves neither a row nor a partial file. The bytes are stored beside their
// metadata under a server-generated UUID.
func CreateArtifact(w http.ResponseWriter, r *http.Request) {
	key, err := v2contract.IdempotencyKey(r)
	if err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	db, ok := artifactDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	scope := "post-system-artifacts"
	digest := requestDigest(r)
	if prior, err := findIdempotent(db, boundScope(r, scope), key, digest); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	} else if prior != nil {
		replayStoredMutation(w, prior)
		return
	}

	kind := strings.TrimSpace(r.Header.Get("X-Artifact-Kind"))
	limit, known := artifactKindLimit(kind)
	if !known {
		writeV2Error(w, http.StatusUnprocessableEntity, "X-Artifact-Kind is not a contract enum value")
		return
	}
	declared := strings.TrimSpace(r.Header.Get("X-Content-SHA256"))
	if len(declared) != 64 {
		writeV2Error(w, http.StatusBadRequest, "X-Content-SHA256 must be 64 lowercase hex digits")
		return
	}
	if _, err := hex.DecodeString(declared); err != nil || declared != strings.ToLower(declared) {
		writeV2Error(w, http.StatusBadRequest, "X-Content-SHA256 must be 64 lowercase hex digits")
		return
	}
	// net/http promotes Content-Length to Request.ContentLength and removes it
	// from the Header map, so the server must read the promoted field.
	length := r.ContentLength
	if length < 1 || length > limit || length > 1<<30 {
		writeV2Error(w, http.StatusRequestEntityTooLarge,
			"the declared size exceeds the limit for this artifact kind")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" &&
		!strings.HasPrefix(strings.ToLower(ct), "application/octet-stream") {
		writeV2Error(w, http.StatusUnsupportedMediaType, "an artifact is application/octet-stream")
		return
	}

	// LimitReader enforces the declared length too: a client that sends more
	// bytes than it declared cannot pad the body past the seal check.
	h := sha256.New()
	body, err := io.ReadAll(io.LimitReader(r.Body, length+1))
	if err != nil {
		writeV2Error(w, http.StatusBadRequest, "reading the artifact failed")
		return
	}
	if int64(len(body)) != length {
		writeV2Error(w, http.StatusBadRequest, "the body length does not match Content-Length")
		return
	}
	_, _ = h.Write(body)
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != declared {
		writeV2Error(w, http.StatusUnprocessableEntity, "the artifact digest does not match its content")
		return
	}

	owner := rbac.GetUserID(r.Context())
	if owner == "" {
		owner = rbac.GetUsername(r.Context())
	}
	if owner == "" {
		writeV2Error(w, http.StatusUnauthorized, "an artifact must be bound to an authenticated owner")
		return
	}
	id := uuid.New().String()
	now := time.Now().UTC().Format(time.RFC3339)
	// A POC artifact has no expiry: the reference-checking operations must
	// still verify owner and seal at execute time, which they do independently.
	_, err = db.Exec(`INSERT INTO system_artifacts
		(id, kind, sha256, size_bytes, content, owner_id, created_at, expires_at, state)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL, 'sealed')`,
		id, kind, actual, length, body, owner, now)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "sealing the artifact failed")
		return
	}
	a := Artifact{ID: id, Kind: kind, SHA256: actual, SizeBytes: strconv.FormatInt(length, 10),
		CreatedAt: now, ExpiresAt: nil, State: "sealed"}
	payload, err := json.Marshal(a)
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "encoding the artifact failed")
		return
	}
	if err := saveIdempotent(db, boundScope(r, scope), key, digest,
		http.StatusCreated, payload); err != nil {
		v2contract.WriteProblem(w, mustV2Problem(err))
		return
	}
	writeV2JSON(w, http.StatusCreated, a)
}

// artifactOwnerIsCaller enforces the owner binding from SPEC §219. An upload
// is not a shared file: another operator with the same generic read
// permission must not fetch its bytes or metadata.
func artifactOwnerIsCaller(r *http.Request, owner string) bool {
	subject := rbac.GetUserID(r.Context())
	if subject == "" {
		subject = rbac.GetUsername(r.Context())
	}
	return subject != "" && subject == owner
}

// GetArtifact handles GET /api/v2/system/artifacts/{id}.
func GetArtifact(w http.ResponseWriter, r *http.Request) {
	db, ok := artifactDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "artifact id must be a UUID")
		return
	}
	var owner string
	var a Artifact
	var size int64
	var expires sql.NullString
	err := db.QueryRow(`SELECT id, kind, sha256, size_bytes,
		created_at, expires_at, state, owner_id FROM system_artifacts WHERE id = ?`, id).
		Scan(&a.ID, &a.Kind, &a.SHA256, &size, &a.CreatedAt, &expires, &a.State, &owner)
	if err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "artifact not found")
		return
	}
	if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the artifact failed")
		return
	}
	if !artifactOwnerIsCaller(r, owner) {
		writeV2Error(w, http.StatusForbidden, "this artifact belongs to another principal")
		return
	}
	a.SizeBytes = strconv.FormatInt(size, 10)
	if expires.Valid {
		a.ExpiresAt = &expires.String
	}
	w.Header().Set("Cache-Control", "no-store")
	writeV2JSON(w, http.StatusOK, a)
}

// GetArtifactContent handles GET /api/v2/system/artifacts/{id}/content.
//
// The bytes are re-hashed on the way out: a row whose stored bytes no longer
// match its digest is refused rather than served as a verified artifact.
func GetArtifactContent(w http.ResponseWriter, r *http.Request) {
	db, ok := artifactDB()
	if !ok {
		writeV2Error(w, http.StatusServiceUnavailable, "system services are not initialized")
		return
	}
	id := strings.TrimSpace(chiParam(r, "id"))
	if _, err := uuid.Parse(id); err != nil {
		writeV2Error(w, http.StatusBadRequest, "artifact id must be a UUID")
		return
	}
	var content []byte
	var want string
	var state string
	var owner string
	if err := db.QueryRow(`SELECT sha256, content, state, owner_id FROM system_artifacts WHERE id = ?`,
		id).Scan(&want, &content, &state, &owner); err == sql.ErrNoRows {
		writeV2Error(w, http.StatusNotFound, "artifact not found")
		return
	} else if err != nil {
		writeV2Error(w, http.StatusInternalServerError, "reading the artifact failed")
		return
	}
	if !artifactOwnerIsCaller(r, owner) {
		writeV2Error(w, http.StatusForbidden, "this artifact belongs to another principal")
		return
	}
	if state != "sealed" {
		writeV2Error(w, http.StatusConflict, "the artifact is not sealed")
		return
	}
	sum := sha256.Sum256(content)
	if hex.EncodeToString(sum[:]) != want {
		writeV2Error(w, http.StatusConflict, "the stored artifact failed digest verification")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}
