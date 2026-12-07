// Development-only offline licence issuer for the V3.8 local lab.
// It deliberately uses a fresh throwaway Ed25519 key and never writes a
// production key or a real customer licence into the repository.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jincaiw/GoDDI/internal/license"
)

func main() {
	dir := flag.String("dir", ".", "output directory")
	expired := flag.Bool("expired", true, "issue an already expired licence")
	flag.Parse()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	now := time.Now().UTC()
	issued := now.AddDate(-2, 0, 0)
	expires := now.AddDate(-1, 0, 0)
	if !*expired {
		issued = now.Add(-time.Hour)
		expires = now.AddDate(1, 0, 0)
	}
	doc, err := license.Sign(priv, license.Claims{
		LicenseID: "v38-lab-dev-expired",
		Customer:  "V38 Local Lab (throwaway)",
		Product:   license.Product,
		Edition:   "enterprise",
		IssuedAt:  issued.Format(time.RFC3339),
		ExpiresAt: expires.Format(time.RFC3339),
		GraceDays: 0,
		Nodes:     2,
	})
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(*dir+"/license.json", doc, 0o600); err != nil {
		panic(err)
	}
	if err := os.WriteFile(*dir+"/public-key.txt", []byte(base64.StdEncoding.EncodeToString(pub)+"\n"), 0o600); err != nil {
		panic(err)
	}
	fmt.Printf("issued=%s expires=%s product=%s\n", issued.Format(time.RFC3339), expires.Format(time.RFC3339), license.Product)
}
