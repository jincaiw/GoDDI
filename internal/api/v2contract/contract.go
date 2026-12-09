// Package v2contract implements the request-side rules every /api/v2 mutation
// must satisfy before a handler is called.
//
// These are not conveniences. A mutation without a draft is a mutation of the
// live configuration by a request that never went through review; a mutation
// with a stale draft version silently rebases a change onto content the caller
// never saw; and an idempotency key that is absent or malformed turns a retried
// request into a second command. Rejecting them at the boundary means no
// handler can accidentally skip them.
package v2contract

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Problem is the contract's error object.
//
// The schema's additionalProperties is false and its required list is
// title, status, code and requestId, so this struct declares exactly the
// properties the contract allows. A field the schema does not name would make
// the error response fail its own schema -- which is the worst place to be
// invalid, because the client is already handling a failure.
//
// A field-level failure is reported through Params rather than through a
// top-level "field" property: Params is the contract's place for public safe
// interpolation, and its key pattern admits an identifier like field_name.
type Problem struct {
	Type      string            `json:"type,omitempty"`
	Title     string            `json:"title"`
	Status    int               `json:"status"`
	Detail    string            `json:"detail,omitempty"`
	Code      string            `json:"code"`
	RequestID string            `json:"requestId"`
	Params    map[string]string `json:"params,omitempty"`
}

// Common problem types. The type URI is stable and machine-readable; the title
// is for a human.
const (
	TypeDraftRequired = "about:blank#draft-required"
	TypeCASRequired   = "about:blank#cas-required"
	TypeCASFailed     = "about:blank#cas-failed"
	TypeInvalidKey    = "about:blank#invalid-idempotency-key"
	TypeInvalidDraft  = "about:blank#invalid-draft"
)

// WriteProblem writes one RFC 9457 response.

// contractErrorCode maps a status to the machine code declared for it in
// operation-rules.json. 500 has no declared code because the contract expects
// handlers to report a specific reason; INTERNAL_ERROR is kept as a last
// resort so the required field is never empty.
func contractErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "VALIDATION_FAILED"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "FORBIDDEN"
	case http.StatusNotFound:
		return "RESOURCE_NOT_FOUND"
	case http.StatusConflict:
		return "IDEMPOTENCY_CONFLICT"
	case http.StatusPreconditionFailed:
		return "CAS_MISMATCH"
	case http.StatusRequestEntityTooLarge:
		return "ARTIFACT_TOO_LARGE"
	case http.StatusUnsupportedMediaType:
		return "UNSUPPORTED_MEDIA_TYPE"
	case http.StatusUnprocessableEntity:
		return "VALIDATION_FAILED"
	case http.StatusPreconditionRequired:
		return "PRECONDITION_REQUIRED"
	case http.StatusTooManyRequests:
		return "RATE_LIMITED"
	case http.StatusServiceUnavailable:
		return "AUTHORITY_UNAVAILABLE"
	default:
		return "INTERNAL_ERROR"
	}
}

// knownErrorCode reports whether a code is one the contract declares. A code
// outside this set cannot be translated by a client and is replaced by the
// status's declared code.
func knownErrorCode(code string) bool {
	switch code {
	case "DRAFT_REQUIRED", "UNAUTHENTICATED", "FORBIDDEN", "RESOURCE_NOT_FOUND",
		"IDEMPOTENCY_CONFLICT", "SECRET_ALREADY_ISSUED", "BASE_REVISION_CHANGED",
		"VALIDATION_EXPIRED", "FENCE_UNPROVEN", "CHALLENGE_CONSUMED",
		"CAS_MISMATCH", "ARTIFACT_TOO_LARGE", "UNSUPPORTED_MEDIA_TYPE",
		"VALIDATION_FAILED", "PRECONDITION_REQUIRED", "RATE_LIMITED",
		"AUTHORITY_UNAVAILABLE":
		return true
	}
	return false
}

func WriteProblem(w http.ResponseWriter, p Problem) {
	if p.Type == "" {
		p.Type = "about:blank"
	}
	if p.Title == "" {
		p.Title = http.StatusText(p.Status)
	}
	// code and requestId are required. A caller that did not supply a code
	// gets the contract's fixed code for that status, not the HTTP status text:
	// operation-rules.json declares a closed catalogue (RESOURCE_NOT_FOUND,
	// AUTHORITY_UNAVAILABLE, ...) and a client cannot branch on a code that is
	// not in it. Explicit codes from callers are preserved.
	// The contract fixes a closed set of error codes (operation-rules.json).
	// A caller that supplies a code outside that set -- a local name like
	// CAS_REQUIRED -- would make a client unable to branch on it, so it is
	// normalised to the catalogue code for the status. Codes already in the
	// catalogue are preserved.
	if p.Code == "" || !knownErrorCode(p.Code) {
		p.Code = contractErrorCode(p.Status)
	}
	if p.RequestID == "" {
		p.RequestID = w.Header().Get("X-Request-Id")
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}

var (
	draftETagRe = regexp.MustCompile(`^"d:[0-9a-fA-F-]{36}:[1-9][0-9]{0,18}"$`)
	keyRe       = regexp.MustCompile(`^[A-Za-z0-9._~-]{16,128}$`)
)

// DraftRef is the parsed pair of headers a draft mutation carries.
type DraftRef struct {
	ID      string
	Version int64
	ETag    string
}

// ParseDraftRef validates X-Draft-Id and X-Draft-If-Match together.
//
// The token names both the draft and the version, so a token cannot be replayed
// against a different draft. The two headers are checked as one: accepting an
// id without its version would be a mutation with no CAS at all.
func ParseDraftRef(r *http.Request) (DraftRef, error) {
	id := strings.TrimSpace(r.Header.Get("X-Draft-Id"))
	etag := strings.TrimSpace(r.Header.Get("X-Draft-If-Match"))
	if id == "" {
		return DraftRef{}, &FieldError{Type: TypeDraftRequired, Code: "DRAFT_REQUIRED", Status: http.StatusBadRequest,
			Field: "X-Draft-Id", Detail: "a draft mutation must name the draft it edits"}
	}
	if _, err := uuid.Parse(id); err != nil {
		return DraftRef{}, &FieldError{Type: TypeInvalidDraft, Code: "INVALID_DRAFT", Status: http.StatusBadRequest,
			Field: "X-Draft-Id", Detail: "draft id must be a UUID"}
	}
	if etag == "" {
		return DraftRef{}, &FieldError{Type: TypeCASRequired, Code: "CAS_REQUIRED", Status: http.StatusPreconditionRequired,
			Field: "X-Draft-If-Match", Detail: "a draft mutation must carry its version"}
	}
	if !draftETagRe.MatchString(etag) {
		return DraftRef{}, &FieldError{Type: TypeCASRequired, Code: "CAS_REQUIRED", Status: http.StatusPreconditionRequired,
			Field: "X-Draft-If-Match", Detail: "expected the draft ETag returned by the draft endpoint"}
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(etag, `"`), `"`)
	parts := strings.Split(inner, ":")
	if parts[1] != id {
		return DraftRef{}, &FieldError{Type: TypeCASFailed, Code: "CAS_FAILED", Status: http.StatusPreconditionFailed,
			Field: "X-Draft-If-Match", Detail: "the token names a different draft"}
	}
	version, err := parseRevision(parts[2], "X-Draft-If-Match")
	if err != nil {
		return DraftRef{}, err
	}
	return DraftRef{ID: id, Version: version, ETag: etag}, nil
}

// parseRevision refuses an int64 overflow instead of silently wrapping it.
// R6-054: a value such as 9223372036854775808 must be a 422, never a
// truncated revision that could authorise the wrong write.
func parseRevision(raw, field string) (int64, error) {
	version, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, &FieldError{
			Type: "about:blank", Code: "VALIDATION_FAILED",
			Status: http.StatusUnprocessableEntity, Field: field,
			Detail: "the revision exceeds the supported int64 range",
		}
	}
	return version, nil
}

// FieldError is a problem tied to one request field.
type FieldError struct {
	Type   string
	Status int
	Field  string
	Detail string
	// Code is the machine-readable reason, which the contract requires.
	Code string
}

func (e *FieldError) Error() string { return fmt.Sprintf("%s: %s", e.Field, e.Detail) }

// Problem converts the error into its wire form. The failing field travels in
// Params, which is where the contract puts public interpolation.
func (e *FieldError) Problem() Problem {
	return Problem{
		Type: e.Type, Status: e.Status, Title: http.StatusText(e.Status),
		Detail: e.Detail, Code: e.Code,
		Params: map[string]string{"field_name": e.Field},
	}
}

// IdempotencyKey validates the key a mutation carries.
//
// A key that is too short can collide by chance; one with arbitrary characters
// cannot be safely logged or compared. The bounds are in the contract, so a
// request outside them is refused before it reaches a handler.
func IdempotencyKey(r *http.Request) (string, error) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if !keyRe.MatchString(key) {
		return "", &FieldError{
			Type: TypeInvalidKey, Code: "INVALID_IDEMPOTENCY_KEY", Status: http.StatusBadRequest,
			Field:  "Idempotency-Key",
			Detail: "must be 16-128 characters from A-Z a-z 0-9 . _ ~ -",
		}
	}
	return key, nil
}

// resourceETagRe matches the resource strong-ETag form the contract requires
// for non-draft mutations. Weak or wildcard validators are not accepted: a "*"
// would let a write skip the concurrency check entirely.
var resourceETagRe = regexp.MustCompile(`^"r:[1-9][0-9]{0,18}"$`)

// ParseResourceIfMatch validates the If-Match header of a non-draft mutation.
//
// The value names the exact revision the caller read. A missing header on a
// mutation that changes an existing resource is refused with 428: the contract
// treats a concurrency precondition as required, not optional. A malformed or
// stale value is a separate failure the handler reports once it compares the
// named revision with the current one.
func ParseResourceIfMatch(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		return 0, &FieldError{
			Type: TypeCASRequired, Code: "PRECONDITION_REQUIRED",
			Status: http.StatusPreconditionRequired, Field: "If-Match",
			Detail: "a resource mutation must carry the revision it read",
		}
	}
	if !resourceETagRe.MatchString(raw) {
		return 0, &FieldError{
			Type: TypeCASRequired, Code: "PRECONDITION_REQUIRED",
			Status: http.StatusPreconditionRequired, Field: "If-Match",
			Detail: `expected the strong ETag form "r:<revision>"`,
		}
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(raw, `"`), `"`)
	v, err := parseRevision(strings.TrimPrefix(inner, "r:"), "If-Match")
	if err != nil {
		return 0, err
	}
	return v, nil
}

// CASMismatch reports a stale resource precondition as a 412.
func CASMismatch() *FieldError {
	return &FieldError{
		Type: TypeCASFailed, Code: "CAS_MISMATCH",
		Status: http.StatusPreconditionFailed, Field: "If-Match",
		Detail: "the resource changed since it was read; re-read its ETag",
	}
}

// DraftCAS is the middleware form of the draft check alone.
//
// A DELETE that the contract routes through the draft carries X-Draft-Id and
// X-Draft-If-Match, but §211 says DELETE takes no POST idempotency key: the
// resource state and the CAS define the outcome, and there is no command to
// replay. Requiring a key here would demand a header the contract does not.
func DraftCAS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := ParseDraftRef(r); err != nil {
			WriteProblem(w, mustProblem(err))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// DraftMutation is the middleware form of the two checks. It runs before the
// handler so no handler can forget them.
func DraftMutation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := ParseDraftRef(r); err != nil {
			WriteProblem(w, mustProblem(err))
			return
		}
		if _, err := IdempotencyKey(r); err != nil {
			WriteProblem(w, mustProblem(err))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func mustProblem(err error) Problem {
	var fe *FieldError
	if errors.As(err, &fe) {
		return fe.Problem()
	}
	return Problem{Type: "about:blank", Status: http.StatusInternalServerError,
		Title: http.StatusText(http.StatusInternalServerError), Detail: err.Error()}
}
