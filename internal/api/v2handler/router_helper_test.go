package v2handler_test

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// chiRouter builds a minimal router so detail handlers see their URL params.
func chiRouter(routes map[string]http.HandlerFunc) http.Handler {
	r := chi.NewRouter()
	for pattern, h := range routes {
		r.Get(pattern, h)
	}
	return r
}
