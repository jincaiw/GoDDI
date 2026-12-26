package v2handler

import (
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func TestControlReceipt(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "host.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	digest := strings.Repeat("b", 64)
	for _, mode := range []string{"wrong nonce", "wrong phase", "missing digest", "ok"} {
		go func() {
			conn, e := listener.Accept()
			if e != nil {
				return
			}
			defer conn.Close()
			var req struct{ Nonce, Phase string }
			if json.NewDecoder(conn).Decode(&req) != nil {
				return
			}
			reply := map[string]string{"nonce": req.Nonce, "phase": req.Phase, "digest": digest}
			switch mode {
			case "wrong nonce":
				reply["nonce"] = "stale"
			case "wrong phase":
				reply["phase"] = "prepared"
			case "missing digest":
				delete(reply, "digest")
			}
			_ = json.NewEncoder(conn).Encode(reply)
		}()
		c := control{path: "cluster/pair-execute"}
		got := c.exchange(t.Context(), map[string]string{}, "committed", sock)
		if (mode == "ok" && got != digest) || (mode != "ok" && got != "") {
			t.Errorf("mode %s returned %q", mode, got)
		}
	}
}
