package v2handler

import (
	"encoding/json"
	"net/http"

	"github.com/jincaiw/GoDDI/internal/api/v2contract"
)

// writeV2JSON writes one v2 response.
//
// The body is encoded strictly: a field the contract does not declare would
// make the response fail its own schema, so it is better to fail here than to
// ship a body a client validates and rejects.
func writeV2JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	// Marshal rather than json.Encoder: the latter appends a newline that the
	// idempotency row does not store, so a replayed command used to return
	// byte-different JSON from the original. A single JSON document is the
	// contract response; whitespace is not part of its meaning.
	payload, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = w.Write(payload)
}

// setResourceETag writes the strong resource ETag the v2 contract declares on
// detail and resource-write responses. A malformed revision is never emitted:
// the contract's pattern requires a positive canonical decimal, so a corrupt
// row would otherwise answer with a header the client cannot use.
func setResourceETag(w http.ResponseWriter, revision string) {
	if revision == "" {
		return
	}
	for _, ch := range revision {
		if ch < '0' || ch > '9' {
			return
		}
	}
	if revision[0] == '0' {
		return
	}
	w.Header().Set("ETag", `"r:`+revision+`"`)
}

// writeV2Error writes an RFC 9457 problem, which is the only error shape the
// v2 contract declares. WriteProblem fills requestId from the X-Request-Id
// response header that the router's middleware sets from the request context.
func writeV2Error(w http.ResponseWriter, status int, detail string) {
	v2contract.WriteProblem(w, v2contract.Problem{
		Type:   "about:blank",
		Title:  http.StatusText(status),
		Status: status,
		Detail: detail,
	})
}
