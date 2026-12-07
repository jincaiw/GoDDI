package handler

import (
	"net/http"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/clustercoord"
)

// CoordinatorStatusHandler reports the ADR-0005 coordinator's view of itself.
//
// It exists because the role is otherwise only observable from log lines, and a
// deployment property that can only be read out of log formatting is a property
// nobody can alert on. It reports exactly what the node believes: a follower
// saying "I am not the leader" is the honest answer, not an error.
func CoordinatorStatusHandler(coord *clustercoord.Coordinator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if coord == nil {
			response.OK(w, map[string]any{
				"enabled": false,
				"reason":  "the ADR-0005 coordinator is not enabled on this node",
			})
			return
		}
		state := coord.State()
		response.OK(w, map[string]any{
			"enabled": true,
			"role":    string(coord.Role()),
			"term":    state.Term,
			"epoch":   state.Epoch,
			"leader":  state.Leader,
			// lease_expired is what an alert would watch: a leader whose lease
			// has run out is about to stop authorizing.
			"lease_expired": coord.LeaseExpired(),
		})
	}
}
