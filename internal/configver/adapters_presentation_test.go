package configver_test

import (
	"encoding/json"
	"testing"

	"github.com/jincaiw/GoDDI/internal/configver"
)

// The adapter is the last gate before a display setting becomes global, so it
// must refuse exactly what the contract's read schema would reject.
func TestPresentationAdapterValidate(t *testing.T) {
	a := configver.NewPresentationAdapter()
	ok := []string{
		`{"locale":"zh-CN","timeZone":"Asia/Shanghai"}`,
		`{"locale":"en-US","timeZone":"UTC"}`,
		`{"locale":"zh-CN","timeZone":"America/Argentina/Buenos_Aires"}`,
	}
	for _, c := range ok {
		if err := a.Validate(json.RawMessage(c)); err != nil {
			t.Fatalf("%s rejected: %v", c, err)
		}
	}
	bad := []string{
		`{"locale":"fr-FR","timeZone":"UTC"}`,
		`{"locale":"zh-CN","timeZone":"Local"}`,
		`{"locale":"zh-CN","timeZone":"CST"}`,
		`{"locale":"zh-CN","timeZone":"+08:00"}`,
		`{"locale":"zh-CN","timeZone":""}`,
		`{"locale":"zh-CN","timeZone":"../../etc/passwd"}`,
		`{"locale":"zh-CN"}`,
	}
	for _, c := range bad {
		if err := a.Validate(json.RawMessage(c)); err == nil {
			t.Fatalf("%s was accepted but must be refused", c)
		}
	}
}

// The governed resource is the singleton: any other id names a row this type
// does not have, so a publish to it must be refused rather than applied to the
// global row by mistake.
func TestPresentationAdapterExistsOnlyForTheSingleton(t *testing.T) {
	a := configver.NewPresentationAdapter()
	if ok, err := a.Exists(nil, "global"); err != nil || ok {
		t.Fatalf("with no settings manager, Exists(global) = %v, %v; want false", ok, err)
	}
	if ok, err := a.Exists(nil, "some-other-id"); err != nil || ok {
		t.Fatalf("Exists(other) = %v, %v; want false", ok, err)
	}
}

func TestPresentationResourceTypeIsRegistered(t *testing.T) {
	if !configver.ResourcePresentation.Valid() {
		t.Fatal("presentation is not a valid resource type")
	}
	if got := configver.ResourcePresentation; got != "presentation" {
		t.Fatalf("resource type = %q, want presentation", got)
	}
}
