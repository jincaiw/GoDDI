package v2handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/api/handler"
)

// Host operations are opt-in. The host supervisor owns independent fence
// verification, epoch CAS, paired identities, isolated restore, package trust
// and notification destination policy. Never run an uploaded file here.
func (c control) host(ctx context.Context, params map[string]string, phase string) string {
	if os.Getenv("GODDI_HOST_CONTROL") != "enabled" {
		return ""
	}
	return c.exchange(ctx, params, phase, "/run/goddi-control/supervisor.sock")
}

func (c control) exchange(ctx context.Context, params map[string]string, phase, socket string) string {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return ""
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if conn.SetDeadline(time.Now().Add(10*time.Second)) != nil {
		return ""
	}
	nonce := uuid.NewString()
	req := map[string]any{"nonce": nonce, "subject": c.subject, "operation": c.path, "phase": phase, "key": c.key, "parameters": params}
	if json.NewEncoder(conn).Encode(req) != nil {
		return ""
	}
	var receipt struct{ Nonce, Phase, Digest string }
	if json.NewDecoder(io.LimitReader(conn, 8192)).Decode(&receipt) != nil || receipt.Nonce != nonce || receipt.Phase != phase || !controlHash.MatchString(receipt.Digest) {
		return ""
	}
	return receipt.Digest
}

func backupDigest(id string) string {
	if handler.SystemServices == nil {
		return ""
	}
	m := handler.SystemServices.BackupMgr
	if m == nil {
		return ""
	}
	job, err := m.GetBackup(id)
	if err != nil || job.Status != "completed" {
		return ""
	}
	reader, _, err := m.DownloadBackup(id)
	if err != nil {
		return ""
	}
	defer reader.Close()
	h := sha256.New()
	if _, err = io.Copy(h, reader); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (c control) maintenance(r *http.Request, host func(context.Context, map[string]string, string) string) (int, any) {
	p := c.params
	if c.path == "system/notification-test" {
		var rev int
		if c.db.QueryRow("SELECT revision FROM notification_routes WHERE id=? AND enabled=1", p["routeId"]).Scan(&rev) != nil {
			return 404, "enabled route unavailable"
		}
		p["revision"] = fmt.Sprint(rev)
		if host(r.Context(), p, "delivered") == "" {
			return 503, "delivery not confirmed by trusted notification service"
		}
		return c.job("other", "Test delivery confirmed by host service")
	}
	op, stage, _ := strings.Cut(c.path, "-")
	ha := op == "cluster/takeover" || op == "cluster/recovery"
	if stage == "prepare" {
		if op == "system/upgrade" && c.artifact(r, p["packageId"], "upgrade") != p["sha256"] {
			return 409, "sealed package digest mismatch"
		}
		if op == "system/restore" && backupDigest(p["backupId"]) != p["manifestHash"] {
			return 409, "backup digest mismatch"
		}
		id := uuid.NewString()
		expires := time.Now().UTC().Add(2 * time.Minute)
		p["challengeId"] = id
		p["expiresAt"] = expires.Format(time.RFC3339)
		digest := host(r.Context(), p, "prepared")
		blocked := digest == ""
		reasons := []string{}
		risk := "Host diagnosis requires independent fence verification and epoch CAS"
		data, _ := json.Marshal(p)
		if blocked {
			risk = "No trusted preparation receipt. Execution blocked."
			reasons = append(reasons, risk)
			digest = fmt.Sprintf("%x", sha256.Sum256(data))
		} else if _, err := c.db.Exec("INSERT INTO control_challenges(id,subject,operation,digest,parameters,expires) VALUES(?,?,?,?,?,?)", id, c.subject, op, digest, data, expires.Unix()); err != nil {
			return 503, "cannot store challenge"
		}
		if ha {
			return 200, map[string]any{"challengeId": id, "expiresAt": p["expiresAt"], "blocked": blocked, "diagnosisHash": digest, "risk": risk, "expectedEpoch": p["expectedEpoch"]}
		}
		return 200, map[string]any{"challengeId": id, "expiresAt": p["expiresAt"], "blocked": blocked, "digest": digest, "reasons": reasons}
	}
	var data []byte
	var digest string
	var prepared map[string]string
	err := c.db.QueryRow(`SELECT digest,parameters FROM control_challenges WHERE id=? AND subject=? AND operation=? AND consumed=0 AND expires>?`, p["challengeId"], c.subject, op, time.Now().Unix()).Scan(&digest, &data)
	if err != nil || json.Unmarshal(data, &prepared) != nil {
		return 409, "no live matching challenge"
	}
	for _, k := range []string{"expectedEpoch", "manifestHash", "sha256"} {
		if p[k] != prepared[k] {
			return 409, "preparation changed"
		}
	}
	if op != "cluster/pair" && p["confirmation"] != digest {
		return 409, "confirmation must match preparation digest"
	}
	if op == "system/upgrade" && c.artifact(r, prepared["packageId"], "upgrade") != p["sha256"] {
		return 409, "package changed"
	}
	if op == "system/restore" && backupDigest(prepared["backupId"]) != p["manifestHash"] {
		return 409, "backup changed"
	}
	if ha {
		if p["diagnosisHash"] != digest {
			return 409, "stale diagnosis"
		}
		var artifact, hash, node, kind string
		err = c.db.QueryRow("SELECT artifact,digest,node,kind FROM control_evidence WHERE id=? AND epoch=? AND status='pending'", p["fenceEvidenceId"], p["expectedEpoch"]).Scan(&artifact, &hash, &node, &kind)
		if err != nil || c.artifact(r, artifact, "fence_evidence") != hash {
			return 409, "live evidence required"
		}
		p["artifactRef"], p["nodeId"], p["kind"] = artifact, node, kind
		if host(r.Context(), p, "fence-verified") != hash {
			return 409, "independent fencing proof unavailable"
		}
	}
	if !c.authorized() {
		return 409, "writer authority lost"
	}
	res, err := c.db.Exec("UPDATE control_challenges SET consumed=1 WHERE id=? AND consumed=0 AND expires>?", p["challengeId"], time.Now().Unix())
	if err != nil {
		return 503, "challenge unavailable"
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return 409, "expired or consumed challenge"
	}
	if ha {
		res, err = c.db.Exec("UPDATE control_evidence SET status='verified' WHERE id=? AND status='pending'", p["fenceEvidenceId"])
		if err != nil {
			return 503, "evidence unavailable"
		}
		if n, e := res.RowsAffected(); e != nil || n != 1 {
			return 409, "evidence already used"
		}
	}
	p["preparedDigest"] = digest
	if host(r.Context(), p, "committed") != digest {
		return 503, "host commit unconfirmed; reconcile before retry"
	}
	_, kind, _ := strings.Cut(op, "/")
	return c.job(kind, "Host commit confirmed for challenge "+p["challengeId"])
}
