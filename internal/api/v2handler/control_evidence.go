package v2handler

import (
	"crypto/sha256"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/api/handler"
)

func (c control) artifact(r *http.Request, id, kind string) string {
	var hash, owner string
	var b []byte
	err := c.db.QueryRow(`SELECT sha256,owner_id,content FROM system_artifacts WHERE id=? AND kind=? AND state='sealed'
 AND (expires_at IS NULL OR datetime(expires_at)>CURRENT_TIMESTAMP) AND size_bytes=length(content)`, id, kind).Scan(&hash, &owner, &b)
	if err != nil || !artifactOwnerIsCaller(r, owner) || fmt.Sprintf("%x", sha256.Sum256(b)) != hash {
		return ""
	}
	return hash
}

func (c control) submitEvidence(r *http.Request) (int, any) {
	p := c.params
	switch p["kind"] {
	case "verified_fence_receipt", "authenticated_bmc", "verified_network_isolation", "verified_physical_isolation":
	default:
		return 400, "unknown evidence kind"
	}
	hash := c.artifact(r, p["artifactRef"], "fence_evidence")
	if hash == "" {
		return 404, "sealed evidence unavailable"
	}
	id := uuid.NewString()
	res, err := c.db.Exec(`INSERT INTO control_evidence(id,artifact,node,epoch,kind,digest)
 SELECT ?,?,id,?,?,? FROM cluster_nodes WHERE id=? ON CONFLICT DO NOTHING`, id, p["artifactRef"], p["expectedEpoch"], p["kind"], hash, p["nodeId"])
	if err != nil {
		return 503, "cannot store evidence"
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return 409, "unknown node or artifact already submitted"
	}
	return 201, map[string]string{"id": id, "expectedEpoch": p["expectedEpoch"], "nodeId": p["nodeId"], "kind": p["kind"], "digest": hash, "status": "pending"}
}

func GetClusterFenceEvidence(w http.ResponseWriter, r *http.Request) {
	if handler.SystemServices == nil || handler.SystemServices.DB == nil {
		writeV2Error(w, 503, "storage unavailable")
		return
	}
	id := chiParam(r, "id")
	var epoch, node, kind, hash, status string
	err := handler.SystemServices.DB.QueryRow("SELECT epoch,node,kind,digest,status FROM control_evidence WHERE id=?", id).Scan(&epoch, &node, &kind, &hash, &status)
	if err != nil {
		writeV2Error(w, 404, "evidence unavailable")
		return
	}
	writeV2JSON(w, 200, map[string]string{"id": id, "expectedEpoch": epoch, "nodeId": node, "kind": kind, "digest": hash, "status": status})
}
