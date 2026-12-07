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
	"strings"

	"github.com/google/uuid"
)

// Problems are RFC 9457 responses. A problem carries a stable type, the status,
// a short title and a path to the failing field so a client can act on it
// without parsing prose.
type Problem struct {
	Type     string `json:"type"`
	Title    string `json:"title"`
	Status   int    `json:"status"`
	Detail   string `json:"detail,omitempty"`
	Instance string `json:"instance,omitempty"`
	Field    string `json:"field,omitempty"`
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
func WriteProblem(w http.ResponseWriter, p Problem) {
	if p.Type == "" {
		p.Type = "about:blank"
	}
	if p.Title == "" {
		p.Title = http.StatusText(p.Status)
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
		return DraftRef{}, &FieldError{Type: TypeDraftRequired, Status: http.StatusBadRequest,
			Field: "X-Draft-Id", Detail: "a draft mutation must name the draft it edits"}
	}
	if _, err := uuid.Parse(id); err != nil {
		return DraftRef{}, &FieldError{Type: TypeInvalidDraft, Status: http.StatusBadRequest,
			Field: "X-Draft-Id", Detail: "draft id must be a UUID"}
	}
	if etag == "" {
		return DraftRef{}, &FieldError{Type: TypeCASRequired, Status: http.StatusPreconditionRequired,
			Field: "X-Draft-If-Match", Detail: "a draft mutation must carry its version"}
	}
	if !draftETagRe.MatchString(etag) {
		return DraftRef{}, &FieldError{Type: TypeCASRequired, Status: http.StatusPreconditionRequired,
			Field: "X-Draft-If-Match", Detail: "expected the draft ETag returned by the draft endpoint"}
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(etag, `"`), `"`)
	parts := strings.Split(inner, ":")
	if parts[1] != id {
		return DraftRef{}, &FieldError{Type: TypeCASFailed, Status: http.StatusPreconditionFailed,
			Field: "X-Draft-If-Match", Detail: "the token names a different draft"}
	}
	var version int64
	for _, ch := range parts[2] {
		if ch < '0' || ch > '9' {
			return DraftRef{}, &FieldError{Type: TypeCASRequired, Status: http.StatusPreconditionRequired,
				Field: "X-Draft-If-Match", Detail: "the draft version is not a decimal integer"}
		}
		version = version*10 + int64(ch-'0')
	}
	return DraftRef{ID: id, Version: version, ETag: etag}, nil
}

// FieldError is a problem tied to one request field.
type FieldError struct {
	Type   string
	Status int
	Field  string
	Detail string
}

func (e *FieldError) Error() string { return fmt.Sprintf("%s: %s", e.Field, e.Detail) }

// Problem converts the error into its wire form.
func (e *FieldError) Problem() Problem {
	return Problem{
		Type: e.Type, Status: e.Status, Title: http.StatusText(e.Status),
		Detail: e.Detail, Field: e.Field,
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
			Type: TypeInvalidKey, Status: http.StatusBadRequest,
			Field:  "Idempotency-Key",
			Detail: "must be 16-128 characters from A-Z a-z 0-9 . _ ~ -",
		}
	}
	return key, nil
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
