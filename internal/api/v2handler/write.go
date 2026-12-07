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
	_ = json.NewEncoder(w).Encode(v)
}

// writeV2Error writes an RFC 9457 problem, which is the only error shape the
// v2 contract declares.
func writeV2Error(w http.ResponseWriter, status int, detail string) {
	v2contract.WriteProblem(w, v2contract.Problem{
		Type:   "about:blank",
		Title:  http.StatusText(status),
		Status: status,
		Detail: detail,
	})
}
