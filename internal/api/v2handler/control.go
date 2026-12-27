package v2handler

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jincaiw/GoDDI/internal/api/handler"
	"github.com/jincaiw/GoDDI/internal/api/v2contract"
	"github.com/jincaiw/GoDDI/internal/clustercoord"
	"github.com/jincaiw/GoDDI/internal/rbac"
)

type control struct {
	db                 *sql.DB
	subject, key, path string
	params             map[string]string
	clustered          bool
	coord              *clustercoord.Coordinator
}

var controlHash = regexp.MustCompile("^[0-9a-f]{64}$")
var controlEpoch = regexp.MustCompile("^(0|[1-9][0-9]{0,18})$")

func controlFields(reader io.Reader, fields string) (map[string]string, bool) {
	d := json.NewDecoder(reader)
	if t, e := d.Token(); e != nil || t != json.Delim('{') {
		return nil, false
	}
	p := map[string]string{}
	for d.More() {
		k, e := d.Token()
		name, ok := k.(string)
		var v string
		if e != nil || !ok || p[name] != "" || d.Decode(&v) != nil || strings.TrimSpace(v) == "" || utf8.RuneCountInString(v) > 4096 {
			return nil, false
		}
		switch {
		case strings.HasSuffix(name, "Id") || name == "artifactRef":
			id, e := uuid.Parse(v)
			if e != nil || id.String() != v {
				return nil, false
			}
		case name == "expectedEpoch":
			if !controlEpoch.MatchString(v) {
				return nil, false
			}
		case name == "manifestHash" || name == "sha256" || name == "diagnosisHash":
			if !controlHash.MatchString(v) {
				return nil, false
			}
		}
		p[name] = v
	}
	if _, e := d.Token(); e != nil || d.Decode(new(any)) != io.EOF {
		return nil, false
	}
	required := strings.Fields(fields)
	for _, name := range required {
		if p[name] == "" {
			return nil, false
		}
	}
	return p, len(p) == len(required)
}

func ControlOperation(path, fields string, clustered bool, coord *clustercoord.Coordinator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := v2contract.IdempotencyKey(r)
		if err != nil {
			v2contract.WriteProblem(w, mustV2Problem(err))
			return
		}
		p, ok := controlFields(http.MaxBytesReader(w, r.Body, 128<<10), fields)
		if !ok {
			writeV2Error(w, 400, "invalid operation parameters")
			return
		}
		if handler.SystemServices == nil || handler.SystemServices.DB == nil {
			writeV2Error(w, 503, "control storage unavailable")
			return
		}
		db := handler.SystemServices.DB
		subject := boundScope(r, fmt.Sprintf("%x", sha256.Sum256([]byte(rbac.GetSessionID(r.Context())))))
		c := control{db, subject, key, path, p, clustered, coord}
		if !c.authorized() {
			writeV2Error(w, 409, "writer authority or epoch unavailable")
			return
		}
		body, _ := json.Marshal(p)
		digest := requestDigestWithBody(r, body)
		scope := subject + ":" + path
		// Reserve before external effects. An interrupted request remains unresolved
		// until reconciled, never automatically repeated after a crash.
		res, err := db.Exec("INSERT INTO control_operations(scope,request_key,digest) VALUES(?,?,?) ON CONFLICT DO NOTHING", scope, key, digest)
		if err != nil {
			writeV2Error(w, 503, "reservation failed")
			return
		}
		n, err := res.RowsAffected()
		if err != nil {
			writeV2Error(w, 503, "reservation unavailable")
			return
		}
		var status int
		var payload []byte
		if n == 0 {
			err = db.QueryRow("SELECT status,response FROM control_operations WHERE scope=? AND request_key=? AND digest=?", scope, key, digest).Scan(&status, &payload)
			if err != nil || status == 0 {
				writeV2Error(w, 409, "request conflict or operation still unresolved")
				return
			}
		} else {
			var value any
			status, value = c.run(r)
			payload, err = json.Marshal(value)
			if err == nil {
				_, err = db.Exec("UPDATE control_operations SET status=?,response=? WHERE scope=? AND request_key=?", status, payload, scope, key)
			}
			if err != nil {
				writeV2Error(w, 503, "operation outcome requires reconciliation")
				return
			}
		}
		if status >= 400 {
			var msg string
			_ = json.Unmarshal(payload, &msg)
			writeV2Error(w, status, msg)
			return
		}
		if status == 202 {
			var j Job
			_ = json.Unmarshal(payload, &j)
			w.Header().Set("Location", "/api/v2/jobs/"+j.ID)
		}
		writeV2JSON(w, status, json.RawMessage(payload))
	}
}

func (c control) authorized() bool {
	if !c.clustered {
		return true
	}
	if c.coord == nil {
		return false
	}
	epoch := c.coord.Epoch()
	expected := c.params["expectedEpoch"]
	return (expected == "" || expected == fmt.Sprint(epoch)) && c.coord.AuthorizePublish(epoch) == nil
}

func (c control) job(kind, summary string) (int, any) {
	now := time.Now().UTC().Format(time.RFC3339)
	j := Job{ID: uuid.NewString(), RequestID: c.key, Status: "succeeded", CreatedAt: now, UpdatedAt: now, CommitState: "committed", Result: map[string]any{"kind": kind, "summary": summary, "resourceId": nil, "revision": nil, "artifactId": nil}}
	if saveJob(c.db, &j, "") != nil {
		return 503, "job storage failed; reconcile before retry"
	}
	return 202, j
}

func (c control) run(r *http.Request) (int, any) {
	p := c.params
	switch c.path {
	case "license/install":
		result, status, msg := handler.InstallLicenseDocument(strings.NewReader(p["signedLicense"]))
		if status != 200 {
			return status, msg
		}
		return c.job("other", fmt.Sprintf("License stored (%v). Restart required to apply.", result["status"]))
	case "ipam/discovery":
		prefix, e := netip.ParsePrefix(p["cidr"])
		if e != nil || prefix.Masked().String() != p["cidr"] {
			return 400, "canonical subnet required"
		}
		var total, observed int
		err := c.db.QueryRow(`SELECT count(a.id),count(o.observed_at) FROM ipam_subnets s
 LEFT JOIN ipam_addresses a ON a.subnet_id=s.id LEFT JOIN ipam_address_observations o ON o.address_id=a.id
 WHERE s.space_id=? AND s.cidr=? GROUP BY s.id`, p["spaceId"], p["cidr"]).Scan(&total, &observed)
		if err == sql.ErrNoRows {
			return 404, "subnet not found in space"
		}
		if err != nil {
			return 503, "inventory unavailable"
		}
		return c.job("discovery", fmt.Sprintf("Passive inventory for %s: %d addresses, %d timestamped observations. No active probes.", prefix, total, observed))
	case "cluster/fence-evidence":
		return c.submitEvidence(r)
	default:
		return c.maintenance(r, c.host)
	}
}
