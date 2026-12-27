package handler

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jincaiw/GoDDI/internal/api/response"
	"github.com/jincaiw/GoDDI/internal/license"
)

// licenseMaxDocumentBytes bounds the uploaded licence.
//
// A licence is a few hundred bytes of JSON. The limit exists so a caller cannot
// use the install endpoint as an unbounded write into the server's filesystem.
const licenseMaxDocumentBytes = 64 << 10

// LicenseService holds what the licence endpoints need.
type LicenseService struct {
	// File is where an installed licence is written.
	File string
	// PublicKey is the vendor key the document must verify against, or nil when
	// licence enforcement is not configured.
	PublicKey []byte
}

// InitLicenseService installs the licence endpoints' dependencies.
func InitLicenseService(svc *LicenseService) { licenseSvc = svc }

var licenseSvc *LicenseService

// GetLicenseStatus handles GET /api/v1/system/license.
//
// It is deliberately readable while the licence is expired: an operator has to
// be able to see what is wrong before they can fix it, and this endpoint is on
// the gate's exemption list for that reason.
func GetLicenseStatus(w http.ResponseWriter, r *http.Request) {
	svc := licenseSvc
	if svc == nil || len(svc.PublicKey) == 0 {
		response.OK(w, map[string]any{
			"enforcement":  "disabled",
			"status":       string(license.StatusUnlicensed),
			"allow_writes": true,
			"reason":       "licence enforcement is not configured on this deployment",
		})
		return
	}
	verifier, err := license.NewVerifier(svc.PublicKey)
	if err != nil {
		// The key was validated at startup; reaching here means the process was
		// given a bad key after the fact. Report it as invalid rather than
		// pretending there is no licence.
		response.OK(w, map[string]any{
			"enforcement":  "enabled",
			"status":       string(license.StatusInvalid),
			"allow_writes": false,
			"reason":       "the configured licence public key is not usable",
		})
		return
	}

	document, err := os.ReadFile(svc.File)
	if err != nil {
		if os.IsNotExist(err) {
			decision := license.Enforce(license.StatusUnlicensed)
			response.OK(w, map[string]any{
				"enforcement":  "enabled",
				"status":       string(decision.Status),
				"allow_writes": decision.AllowWrites,
				"reason":       decision.Reason,
			})
			return
		}
		slog.Error("license: reading the installed licence", "error", err)
		response.InternalError(w, "the installed licence could not be read")
		return
	}

	claims, err := verifier.Verify(document)
	if err != nil {
		decision := license.Enforce(license.StatusInvalid)
		response.OK(w, map[string]any{
			"enforcement":  "enabled",
			"status":       string(decision.Status),
			"allow_writes": decision.AllowWrites,
			"reason":       decision.Reason,
		})
		return
	}
	status := verifier.Evaluate(claims)
	decision := license.Enforce(status)
	response.OK(w, map[string]any{
		"enforcement":     "enabled",
		"status":          string(decision.Status),
		"allow_writes":    decision.AllowWrites,
		"reason":          decision.Reason,
		"license_id":      claims.LicenseID,
		"customer":        claims.Customer,
		"product":         claims.Product,
		"edition":         claims.Edition,
		"issued_at":       claims.IssuedAt,
		"expires_at":      claims.ExpiresAt,
		"grace_days":      claims.GraceDays,
		"nodes":           claims.Nodes,
		"remaining_hours": int(verifier.Remaining(claims).Hours()),
	})
}

// InstallLicense handles POST /api/v1/system/license/install.
//
// The document is verified before it is written. Writing first and verifying
// after would let an unauthenticated upload replace a working licence with a
// broken one, turning a routine renewal into an outage that needs shell access
// to undo. It is also on the gate's exemption list, so an expired installation
// can be renewed through the API rather than by editing files by hand.
func InstallLicense(w http.ResponseWriter, r *http.Request) {
	result, code, message := InstallLicenseDocument(r.Body)
	switch code {
	case 400:
		response.BadRequest(w, message)
	case 500:
		response.InternalError(w, message)
	default:
		response.OK(w, result)
	}
}

var licenseWriteMu sync.Mutex

// InstallLicenseDocument verifies and publishes a signed document for both API versions.
func InstallLicenseDocument(reader io.Reader) (map[string]any, int, string) {
	svc := licenseSvc
	if svc == nil || len(svc.PublicKey) == 0 {
		return nil, 400, "licence enforcement is not configured on this deployment"
	}
	body, err := io.ReadAll(io.LimitReader(reader, licenseMaxDocumentBytes+1))
	if err != nil {
		return nil, 400, "the licence document could not be read"
	}
	if len(body) > licenseMaxDocumentBytes {
		return nil, 400, "the licence document is too large"
	}
	if len(body) == 0 {
		return nil, 400, "the licence document is empty"
	}

	verifier, err := license.NewVerifier(svc.PublicKey)
	if err != nil {
		return nil, 500, "the configured licence public key is not usable"
	}
	claims, err := verifier.Verify(body)
	if err != nil {
		// A rejected document must say why in operator terms, and must not be
		// written anywhere.
		message := "the licence document could not be verified"
		switch {
		case errors.Is(err, license.ErrBadSignature):
			message = "the licence signature does not verify against this deployment's public key"
		case errors.Is(err, license.ErrWrongProduct):
			message = "the licence is for a different product"
		case errors.Is(err, license.ErrMalformed):
			message = "the licence document is malformed"
		}
		return nil, 400, message
	}

	// A bind-mounted single file cannot be replaced by rename: the mount point is
	// the inode, so renaming over it fails with EBUSY ("device or resource
	// busy"). That is the normal deployment shape for a licence, so the write has
	// to handle both cases rather than assume a plain file in a plain directory.
	//
	// The atomic-rename path is used when it works, because a crash mid-write
	// must not leave a truncated licence where a working one used to be. When the
	// target is a mount point the rename cannot work, and the fallback writes in
	// place after truncating: the document was already verified, so the only risk
	// is a truncated file if the process dies mid-write, and the operator can
	// re-install.
	licenseWriteMu.Lock()
	defer licenseWriteMu.Unlock()
	dir := filepath.Dir(svc.File)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Error("license: preparing the licence directory", "error", err)
		return nil, 500, "the licence could not be stored"
	}
	tmp, err := os.CreateTemp(dir, ".license-*.tmp")
	if err != nil {
		// The install endpoint writes through an atomic rename, so it needs a
		// writable directory, not just a writable file. A read-only mount is a
		// deployment mistake and the message says which one, because "could not
		// be stored" on its own sends an operator looking at the wrong thing.
		slog.Error("license: creating a temporary licence file", "error", err, "dir", dir)
		if errors.Is(err, os.ErrPermission) {
			return nil, 500, "the licence directory is not writable by the server; mount it writable to allow renewal through the API"
		}
		return nil, 500, "the licence could not be stored"
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		slog.Error("license: writing the licence", "error", err)
		return nil, 500, "the licence could not be stored"
	}
	if err := tmp.Close(); err != nil {
		slog.Error("license: closing the licence file", "error", err)
		return nil, 500, "the licence could not be stored"
	}
	if err := os.Rename(tmpName, svc.File); err != nil {
		if !errors.Is(err, os.ErrInvalid) && !isBusy(err) {
			slog.Error("license: publishing the licence", "error", err)
			return nil, 500, "the licence could not be stored"
		}
		// The target is a mount point. Write through it instead.
		if err := writeInPlace(svc.File, body); err != nil {
			slog.Error("license: writing the licence in place", "error", err)
			return nil, 500, "the licence could not be stored"
		}
	}

	slog.Info("license: installed", "license_id", claims.LicenseID, "customer", claims.Customer, "expires_at", claims.ExpiresAt)
	status := verifier.Evaluate(claims)
	decision := license.Enforce(status)
	return map[string]any{
		"status":       string(decision.Status),
		"allow_writes": decision.AllowWrites,
		"license_id":   claims.LicenseID,
		"customer":     claims.Customer,
		"expires_at":   claims.ExpiresAt,
		// The gate decision was computed at startup, so the operator has to be
		// told a restart is what applies it. Saying "installed" without that
		// would read as "already in effect".
		"restart_required": true,
	}, 200, ""
}

// isBusy reports whether err is EBUSY, which is what renaming over a bind mount
// returns. It is matched by string because the errno is platform specific and
// this package builds on more than one.
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "device or resource busy") || strings.Contains(msg, "operation not permitted")
}

// writeInPlace truncates and rewrites the target.
//
// It is the fallback for a bind-mounted licence file. The caller has already
// verified the document, so the failure window is a truncated file only if the
// process dies between truncate and write; the operator re-installs.
func writeInPlace(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
