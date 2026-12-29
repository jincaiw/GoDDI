package capability

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestReadmeCapabilityClaimsMatchReleaseBoundary(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
	changes, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	// Keep both download links pinned to the most recent stable release.
	match := regexp.MustCompile(`(?m)^## (v[0-9]+\.[0-9]+\.[0-9]+)(?:[ \t]|$)`).FindSubmatch(changes)
	if len(match) != 2 {
		t.Fatal("no versioned release in CHANGELOG.md")
	}
	release := string(match[1])
	for _, name := range []string{"README.md", "README.zh-CN.md"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		text := string(data)
		for _, stale := range []string{"v0.1.2", "v0.1.3", "releases/download/v0.1.3"} {
			if strings.Contains(text, stale) {
				t.Errorf("%s still contains stale release claim %q", name, stale)
			}
		}
		for _, required := range []string{
			"**" + release + "**",
			"https://github.com/jincaiw/GoDDI/releases/download/" + release + "/goddi-" + release + "-linux-amd64",
			"DoT/DoH/DoQ",
			"DNSSEC",
			"501 Not Implemented",
			"external-validation-required",
		} {
			if !strings.Contains(text, required) {
				t.Errorf("%s is missing required capability boundary %q", name, required)
			}
		}
		if strings.Contains(text, "DoT/DoH/DoQ configuration") && strings.Contains(text, "reserved APIs") {
			t.Errorf("%s collapses implemented encrypted DNS listeners into the reserved API claim", name)
		}
	}
}
