package v2contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func draftRequest(id, etag, key string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/v2/dns/zones", strings.NewReader("{}"))
	if id != "" {
		r.Header.Set("X-Draft-Id", id)
	}
	if etag != "" {
		r.Header.Set("X-Draft-If-Match", etag)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	return r
}

const (
	goodID   = "11111111-2222-3333-4444-555555555555"
	goodETag = `"d:11111111-2222-3333-4444-555555555555:1"`
	goodKey  = "abcdefghijklmnop"
)

// A mutation without a draft is a mutation of the live configuration by a
// request that never went through review.
func TestADraftMutationWithoutADraftIsRefused(t *testing.T) {
	_, err := ParseDraftRef(draftRequest("", goodETag, goodKey))
	fe, ok := err.(*FieldError)
	if !ok {
		t.Fatalf("err = %v, want a FieldError", err)
	}
	if fe.Status != http.StatusBadRequest || fe.Type != TypeDraftRequired {
		t.Fatalf("problem = %+v", fe)
	}
}

// A missing CAS token is a precondition failure, not a bad request: the request
// is well formed but lacks the version the draft must be checked against.
func TestADraftMutationWithoutACASIsRefused(t *testing.T) {
	_, err := ParseDraftRef(draftRequest(goodID, "", goodKey))
	fe, ok := err.(*FieldError)
	if !ok {
		t.Fatalf("err = %v, want a FieldError", err)
	}
	if fe.Status != http.StatusPreconditionRequired || fe.Type != TypeCASRequired {
		t.Fatalf("problem = %+v", fe)
	}
}

// A token from another draft is a failed precondition: it names a version the
// caller did not read for this draft.
func TestATokenFromAnotherDraftIsRefused(t *testing.T) {
	other := `"d:99999999-2222-3333-4444-555555555555:1"`
	_, err := ParseDraftRef(draftRequest(goodID, other, goodKey))
	fe, ok := err.(*FieldError)
	if !ok {
		t.Fatalf("err = %v, want a FieldError", err)
	}
	if fe.Status != http.StatusPreconditionFailed || fe.Type != TypeCASFailed {
		t.Fatalf("problem = %+v", fe)
	}
}

func TestAValidDraftRefIsParsed(t *testing.T) {
	ref, err := ParseDraftRef(draftRequest(goodID, goodETag, goodKey))
	if err != nil {
		t.Fatalf("a valid ref was refused: %v", err)
	}
	if ref.ID != goodID || ref.Version != 1 || ref.ETag != goodETag {
		t.Fatalf("ref = %+v", ref)
	}
}

// Multi-digit versions must parse: a draft edited more than nine times is not
// an error.
func TestAMultiDigitVersionIsParsed(t *testing.T) {
	etag := `"d:11111111-2222-3333-4444-555555555555:123"`
	ref, err := ParseDraftRef(draftRequest(goodID, etag, goodKey))
	if err != nil {
		t.Fatal(err)
	}
	if ref.Version != 123 {
		t.Fatalf("version = %d, want 123", ref.Version)
	}
}

// A malformed id or token is refused rather than accepted and compared loosely.
func TestMalformedHeadersAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name, id, etag string
		status         int
	}{
		{"not-a-uuid", "not-a-uuid", goodETag, http.StatusBadRequest},
		{"bare-version", goodID, "1", http.StatusPreconditionRequired},
		{"unquoted", goodID, "d:11111111-2222-3333-4444-555555555555:1", http.StatusPreconditionRequired},
		{"zero-version", goodID, `"d:11111111-2222-3333-4444-555555555555:0"`, http.StatusPreconditionRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDraftRef(draftRequest(tc.id, tc.etag, goodKey))
			fe, ok := err.(*FieldError)
			if !ok {
				t.Fatalf("err = %v, want a FieldError", err)
			}
			if fe.Status != tc.status {
				t.Fatalf("status = %d, want %d", fe.Status, tc.status)
			}
		})
	}
}

// An idempotency key that is too short can collide by chance, so a retried
// request could become a second command.
func TestAnInvalidIdempotencyKeyIsRefused(t *testing.T) {
	for _, key := range []string{"", "short", strings.Repeat("a", 129), "has space!"} {
		_, err := IdempotencyKey(draftRequest(goodID, goodETag, key))
		if err == nil {
			t.Fatalf("key %q was accepted", key)
		}
	}
	got, err := IdempotencyKey(draftRequest(goodID, goodETag, goodKey))
	if err != nil || got != goodKey {
		t.Fatalf("a valid key was refused: %q %v", got, err)
	}
}

// The middleware writes a problem document on the wire, with the contract's
// content type, so a client can tell a CAS refusal from a bad request.
func TestTheMiddlewareWritesAnRFC9457Problem(t *testing.T) {
	called := false
	h := DraftMutation(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, draftRequest(goodID, "", goodKey))
	if called {
		t.Fatal("the handler ran on a request with no CAS")
	}
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content type = %q", ct)
	}
	var p Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("problem is not JSON: %v", err)
	}
	if p.Status != rec.Code {
		t.Fatalf("problem status = %d, want %d", p.Status, rec.Code)
	}
	// The contract requires code and requestId, and forbids extra properties.
	if p.Code == "" {
		t.Fatal("the problem carries no machine-readable code")
	}
	if p.Params["field_name"] != "X-Draft-If-Match" {
		t.Fatalf("problem params = %+v, want the failing field named", p.Params)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"field", "instance"} {
		if _, ok := raw[forbidden]; ok {
			t.Fatalf("the problem carries %q, which the contract forbids", forbidden)
		}
	}
	for _, required := range []string{"title", "status", "code", "requestId"} {
		if _, ok := raw[required]; !ok {
			t.Fatalf("the problem is missing the required %q", required)
		}
	}
}

// A well-formed request reaches the handler.
func TestAValidRequestReachesTheHandler(t *testing.T) {
	called := false
	h := DraftMutation(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, draftRequest(goodID, goodETag, goodKey))
	if !called || rec.Code != http.StatusNoContent {
		t.Fatalf("called=%v status=%d", called, rec.Code)
	}
}

// Every emitted problem must carry a code from the contract's closed catalogue
// (operation-rules.json). A local name such as CAS_REQUIRED cannot be branched
// on by a client, so WriteProblem normalises it to the status's declared code.
func TestProblemsCarryCatalogueCodesOnly(t *testing.T) {
	cases := []struct {
		status int
		in     string
		want   string
	}{
		{http.StatusBadRequest, "", "VALIDATION_FAILED"},
		{http.StatusBadRequest, "CAS_REQUIRED", "VALIDATION_FAILED"},
		{http.StatusUnauthorized, "", "UNAUTHENTICATED"},
		{http.StatusForbidden, "", "FORBIDDEN"},
		{http.StatusNotFound, "", "RESOURCE_NOT_FOUND"},
		{http.StatusConflict, "", "IDEMPOTENCY_CONFLICT"},
		{http.StatusPreconditionRequired, "CAS_REQUIRED", "PRECONDITION_REQUIRED"},
		{http.StatusPreconditionRequired, "", "PRECONDITION_REQUIRED"},
		{http.StatusPreconditionFailed, "CAS_FAILED", "CAS_MISMATCH"},
		{http.StatusPreconditionFailed, "", "CAS_MISMATCH"},
		{http.StatusUnprocessableEntity, "", "VALIDATION_FAILED"},
		{http.StatusServiceUnavailable, "", "AUTHORITY_UNAVAILABLE"},
		// A caller-supplied catalogue code is preserved.
		{http.StatusConflict, "IDEMPOTENCY_CONFLICT", "IDEMPOTENCY_CONFLICT"},
		{http.StatusBadRequest, "DRAFT_REQUIRED", "DRAFT_REQUIRED"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		WriteProblem(rec, Problem{Status: c.status, Code: c.in})
		var p Problem
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("status %d: %v", c.status, err)
		}
		if p.Code != c.want {
			t.Fatalf("status %d code %q = %q, want %q", c.status, c.in, p.Code, c.want)
		}
		if p.RequestID == "" && rec.Header().Get("X-Request-Id") != "" {
			t.Fatalf("requestId not filled")
		}
	}
}
